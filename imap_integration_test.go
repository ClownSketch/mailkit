package mailkit

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/emersion/go-imap"
	"github.com/emersion/go-imap/backend/memory"
	"github.com/emersion/go-imap/server"
	"github.com/emersion/go-sasl"
)

// testXOAUTH2Server 验证并接收协议测试中的 XOAUTH2 首次载荷。
type testXOAUTH2Server struct {
	connection server.Conn
	backend    *memory.Backend
}

// Next 校验 Access Token，并为测试连接建立已认证用户上下文。
func (s *testXOAUTH2Server) Next(response []byte) ([]byte, bool, error) {
	if string(response) != "user=username\x01auth=Bearer access-token\x01\x01" {
		return nil, false, errors.New("invalid XOAUTH2 payload")
	}
	user, err := s.backend.Login(s.connection.Info(), "username", "password")
	if err != nil {
		return nil, false, err
	}
	s.connection.Context().State = imap.AuthenticatedState
	s.connection.Context().User = user
	return nil, true, nil
}

var _ sasl.Server = (*testXOAUTH2Server)(nil)

// startTestIMAPServer 在随机本机端口启动指定 TLS 模式的 IMAP 服务。
func startTestIMAPServer(t *testing.T, mode TLSMode) (Endpoint, *tls.Config) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen IMAP server: %v", err)
	}
	host, portText, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatalf("split IMAP address: %v", err)
	}
	port, err := net.LookupPort("tcp", portText)
	if err != nil {
		t.Fatalf("parse IMAP port: %v", err)
	}
	imapServer := server.New(memory.New())
	var clientTLSConfig *tls.Config
	if mode == TLSModePlain {
		imapServer.AllowInsecureAuth = true
	} else {
		certificate := newTestTLSCertificate(t)
		serverTLSConfig := &tls.Config{
			Certificates: []tls.Certificate{certificate},
			MinVersion:   tls.VersionTLS12,
		}
		imapServer.TLSConfig = serverTLSConfig
		clientTLSConfig = &tls.Config{
			InsecureSkipVerify: true, // 测试服务使用运行时生成的自签名证书。
			MinVersion:         tls.VersionTLS12,
		}
		if mode == TLSModeImplicit {
			listener = tls.NewListener(listener, serverTLSConfig)
		}
	}
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- imapServer.Serve(listener)
	}()
	t.Cleanup(func() {
		_ = imapServer.Close()
		<-serveDone
	})
	return Endpoint{Host: host, Port: port, TLSMode: mode}, clientTLSConfig
}

// TestMailboxIMAPIntegration 验证真实 IMAP 协议连接、认证、查询和 MIME 解析。
func TestMailboxIMAPIntegration(t *testing.T) {
	endpoint, _ := startTestIMAPServer(t, TLSModePlain)
	var dialCount atomic.Int32
	mailbox, err := OpenMailbox(context.Background(), MailboxConfig{
		AccountID: "integration-imap",
		Endpoint:  endpoint,
		Auth:      PasswordAuth("username", "password"),
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			dialCount.Add(1)
			return (&net.Dialer{}).DialContext(ctx, network, address)
		},
		Mailbox:           "INBOX",
		ConnectTimeout:    200 * time.Millisecond,
		CommandTimeout:    time.Second,
		AllowInsecureAuth: true,
	})
	if err != nil {
		t.Fatalf("open mailbox: %v", err)
	}
	// 等待超过建连超时，验证临时连接 deadline 已清除且不会污染后续命令。
	time.Sleep(250 * time.Millisecond)
	closeCtx, closeCancel := context.WithTimeout(context.Background(), time.Second)
	defer closeCancel()
	defer func() {
		if closeErr := mailbox.Close(closeCtx); closeErr != nil {
			t.Errorf("close mailbox: %v", closeErr)
		}
	}()
	result, err := mailbox.Search(context.Background(), SearchQuery{
		Mailbox: "INBOX",
		Fetch: FetchOptions{
			IncludeBody:        true,
			IncludeAttachments: true,
		},
	})
	if err != nil {
		t.Fatalf("search mailbox: %v", err)
	}
	if result.UIDValidity != 1 || len(result.Messages) != 1 {
		t.Fatalf("unexpected IMAP result: %+v", result)
	}
	message := result.Messages[0]
	if message.AccountID != "integration-imap" || message.UID != 6 {
		t.Fatalf("unexpected message identity: %+v", message)
	}
	if message.Subject != "A little message, just for you" || message.Text != "Hi there :)" {
		t.Fatalf("unexpected parsed message: %+v", message)
	}
	emptyResult, err := mailbox.Search(context.Background(), SearchQuery{Mailbox: "INBOX", AfterUID: 6})
	if err != nil {
		t.Fatalf("search after UID: %v", err)
	}
	if len(emptyResult.Messages) != 0 {
		t.Fatalf("messages after UID 6 = %d, want 0", len(emptyResult.Messages))
	}
	maxResult, err := mailbox.Search(context.Background(), SearchQuery{Mailbox: "INBOX", AfterUID: ^uint32(0)})
	if err != nil {
		t.Fatalf("search after max UID: %v", err)
	}
	if len(maxResult.Messages) != 0 {
		t.Fatalf("messages after max UID = %d, want 0", len(maxResult.Messages))
	}
	implementation, ok := mailbox.(*imapMailbox)
	if !ok {
		t.Fatalf("mailbox implementation = %T, want *imapMailbox", mailbox)
	}
	if err := implementation.wait(context.Background(), "INBOX", false, time.Millisecond, time.Second); err != nil {
		t.Fatalf("poll mailbox: %v", err)
	}
	idleCtx, idleCancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer idleCancel()
	if err := implementation.wait(idleCtx, "INBOX", true, time.Millisecond, time.Second); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("idle cancellation error = %v, want deadline exceeded", err)
	}
	reconnectedResult, err := mailbox.Search(context.Background(), SearchQuery{Mailbox: "INBOX", AfterUID: 6})
	if err != nil {
		t.Fatalf("search after IDLE cancellation: %v", err)
	}
	if reconnectedResult.UIDValidity != 1 {
		t.Fatalf("UIDValidity after reconnect = %d, want 1", reconnectedResult.UIDValidity)
	}
	if dialCount.Load() < 2 {
		t.Fatalf("IMAP custom dial count = %d, want at least 2 after reconnect", dialCount.Load())
	}
}

// TestMailboxIMAPTLSModes 验证 STARTTLS 和隐式 TLS 的真实认证与查询链路。
func TestMailboxIMAPTLSModes(t *testing.T) {
	for _, mode := range []TLSMode{TLSModeSTARTTLS, TLSModeImplicit} {
		t.Run(string(mode), func(t *testing.T) {
			endpoint, tlsConfig := startTestIMAPServer(t, mode)
			mailbox, err := OpenMailbox(context.Background(), MailboxConfig{
				AccountID:      "integration-" + string(mode),
				Endpoint:       endpoint,
				Auth:           PasswordAuth("username", "password"),
				TLSConfig:      tlsConfig,
				ConnectTimeout: time.Second,
				CommandTimeout: time.Second,
			})
			if err != nil {
				t.Fatalf("open %s mailbox: %v", mode, err)
			}
			result, err := mailbox.Search(context.Background(), SearchQuery{Mailbox: "INBOX"})
			if err != nil {
				t.Fatalf("search %s mailbox: %v", mode, err)
			}
			if result.UIDValidity != 1 || len(result.Messages) != 1 {
				t.Fatalf("unexpected %s result: %+v", mode, result)
			}
			if err := mailbox.Close(context.Background()); err != nil {
				t.Fatalf("close %s mailbox: %v", mode, err)
			}
		})
	}
}

// TestHubIMAPIntegration 验证默认 Mailbox 工厂、Hub、处理器和游标的完整链路。
func TestHubIMAPIntegration(t *testing.T) {
	endpoint, _ := startTestIMAPServer(t, TLSModePlain)
	store := NewMemoryCursorStore()
	processed := make(chan ReceivedMessage, 1)
	hub, err := NewHub(HubConfig{
		Handler: MessageHandlerFunc(func(_ context.Context, message ReceivedMessage) ProcessResult {
			processed <- message
			return CommitMessage()
		}),
		CursorStore: store,
	})
	if err != nil {
		t.Fatalf("new hub: %v", err)
	}
	config := AccountConfig{
		ID:                "integration-hub",
		Endpoint:          endpoint,
		Auth:              PasswordAuth("username", "password"),
		Mailbox:           "INBOX",
		ReplayHistory:     true,
		ConnectTimeout:    time.Second,
		CommandTimeout:    time.Second,
		PollInterval:      time.Second,
		AllowInsecureAuth: true,
	}
	if err := hub.Register(config); err != nil {
		t.Fatalf("register hub account: %v", err)
	}
	if err := hub.Online(context.Background(), config.ID); err != nil {
		t.Fatalf("online hub account: %v", err)
	}
	select {
	case message := <-processed:
		if message.UID != 6 || message.Subject != "A little message, just for you" {
			t.Fatalf("unexpected processed message: %+v", message)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for Hub message")
	}
	waitForCondition(t, func() bool {
		cursor, found, loadErr := store.Load(context.Background(), CursorKey{AccountID: config.ID, Mailbox: "INBOX"})
		return loadErr == nil && found && cursor.LastUID == 6
	})
	cursor, found, err := store.Load(context.Background(), CursorKey{AccountID: config.ID, Mailbox: "INBOX"})
	if err != nil || !found || cursor.UIDValidity != 1 || cursor.LastUID != 6 {
		t.Fatalf("unexpected Hub cursor: %+v, found=%v, err=%v", cursor, found, err)
	}
	closeCtx, closeCancel := context.WithTimeout(context.Background(), time.Second)
	defer closeCancel()
	if err := hub.Close(closeCtx); err != nil {
		t.Fatalf("close hub: %v", err)
	}
}

// TestMailboxIMAPXOAUTH2Integration 验证 TokenSource 和 IMAP XOAUTH2 完整认证链路。
func TestMailboxIMAPXOAUTH2Integration(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen XOAUTH2 IMAP server: %v", err)
	}
	host, portText, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatalf("split XOAUTH2 IMAP address: %v", err)
	}
	port, err := net.LookupPort("tcp", portText)
	if err != nil {
		t.Fatalf("parse XOAUTH2 IMAP port: %v", err)
	}
	memoryBackend := memory.New()
	imapServer := server.New(memoryBackend)
	imapServer.AllowInsecureAuth = true
	imapServer.EnableAuth("XOAUTH2", func(connection server.Conn) sasl.Server {
		return &testXOAUTH2Server{connection: connection, backend: memoryBackend}
	})
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- imapServer.Serve(listener)
	}()
	t.Cleanup(func() {
		_ = imapServer.Close()
		<-serveDone
	})
	mailbox, err := OpenMailbox(context.Background(), MailboxConfig{
		AccountID: "integration-xoauth2",
		Endpoint:  Endpoint{Host: host, Port: port, TLSMode: TLSModePlain},
		Auth: OAuth2Auth("username", TokenSourceFunc(func(context.Context) (string, error) {
			return "access-token", nil
		})),
		ConnectTimeout:    time.Second,
		CommandTimeout:    time.Second,
		AllowInsecureAuth: true,
	})
	if err != nil {
		t.Fatalf("open XOAUTH2 mailbox: %v", err)
	}
	result, err := mailbox.Search(context.Background(), SearchQuery{Mailbox: "INBOX"})
	if err != nil {
		t.Fatalf("search XOAUTH2 mailbox: %v", err)
	}
	if len(result.Messages) != 1 || result.Messages[0].UID != 6 {
		t.Fatalf("unexpected XOAUTH2 result: %+v", result)
	}
	if err := mailbox.Close(context.Background()); err != nil {
		t.Fatalf("close XOAUTH2 mailbox: %v", err)
	}
}

// TestIMAPAuthenticationErrorClassification 验证认证断线可重试且凭证拒绝保持永久错误。
func TestIMAPAuthenticationErrorClassification(t *testing.T) {
	tests := []struct {
		name      string
		err       error
		kind      ErrorKind
		temporary bool
	}{
		{name: "eof", err: io.EOF, kind: ErrorKindConnection, temporary: true},
		{name: "unexpected eof", err: io.ErrUnexpectedEOF, kind: ErrorKindConnection, temporary: true},
		{name: "closed connection", err: net.ErrClosed, kind: ErrorKindConnection, temporary: true},
		{name: "credential rejected", err: errors.New("bad username or password"), kind: ErrorKindAuthentication},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := classifyIMAPAuthenticationError("authenticate mailbox", test.err)
			var mailErr *Error
			if !errors.As(err, &mailErr) {
				t.Fatalf("error type = %T, want *Error", err)
			}
			if mailErr.Kind != test.kind || mailErr.Temporary != test.temporary {
				t.Fatalf("classified error = %+v, want kind=%s temporary=%v", mailErr, test.kind, test.temporary)
			}
		})
	}
}

// TestMailboxCloseTimeoutResumes 验证关闭超时后可继续等待同一清理流程。
func TestMailboxCloseTimeoutResumes(t *testing.T) {
	mailbox := &imapMailbox{
		config:    MailboxConfig{CommandTimeout: time.Second},
		closeDone: make(chan struct{}),
	}
	mailbox.mu.Lock()
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer closeCancel()
	if err := mailbox.Close(closeCtx); !errors.Is(err, context.DeadlineExceeded) {
		mailbox.mu.Unlock()
		t.Fatalf("first close error = %v, want deadline exceeded", err)
	}
	mailbox.mu.Unlock()
	if err := mailbox.Close(context.Background()); err != nil {
		t.Fatalf("resume mailbox close: %v", err)
	}
	if _, err := mailbox.Search(context.Background(), SearchQuery{}); !errors.Is(err, ErrClosed) {
		t.Fatalf("search after close error = %v, want ErrClosed", err)
	}
}
