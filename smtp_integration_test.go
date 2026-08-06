package mailkit

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"math/big"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// testSMTPServer 是协议集成测试使用的最小 SMTP 服务端。
type testSMTPServer struct {
	listener    net.Listener
	messages    chan string
	tlsConfig   *tls.Config
	startTLS    bool
	closeOnce   sync.Once
	wait        sync.WaitGroup
	connections atomic.Int32
}

// newTestSMTPServer 在随机本机端口启动测试 SMTP 服务。
func newTestSMTPServer(t *testing.T) *testSMTPServer {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen SMTP server: %v", err)
	}
	return startTestSMTPServer(listener, nil, false)
}

// newTestSMTPTLSServer 在随机本机端口启动隐式 TLS SMTP 服务。
func newTestSMTPTLSServer(t *testing.T) *testSMTPServer {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen TLS SMTP server: %v", err)
	}
	certificate := newTestTLSCertificate(t)
	tlsListener := tls.NewListener(listener, &tls.Config{
		Certificates: []tls.Certificate{certificate},
		MinVersion:   tls.VersionTLS12,
	})
	return startTestSMTPServer(tlsListener, nil, false)
}

// newTestSMTPSTARTTLSServer 在随机本机端口启动 STARTTLS SMTP 服务。
func newTestSMTPSTARTTLSServer(t *testing.T) *testSMTPServer {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen STARTTLS SMTP server: %v", err)
	}
	certificate := newTestTLSCertificate(t)
	return startTestSMTPServer(listener, &tls.Config{
		Certificates: []tls.Certificate{certificate},
		MinVersion:   tls.VersionTLS12,
	}, true)
}

// startTestSMTPServer 使用给定网络端点和 TLS 能力启动测试 SMTP 服务。
func startTestSMTPServer(listener net.Listener, tlsConfig *tls.Config, startTLS bool) *testSMTPServer {
	server := &testSMTPServer{
		listener:  listener,
		messages:  make(chan string, 8),
		tlsConfig: tlsConfig,
		startTLS:  startTLS,
	}
	server.wait.Add(1)
	go server.serve()
	return server
}

// newTestTLSCertificate 创建仅用于本机协议测试的短期自签名证书。
func newTestTLSCertificate(t *testing.T) tls.Certificate {
	t.Helper()
	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate TLS private key: %v", err)
	}
	now := time.Now()
	template := x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    now.Add(-time.Minute),
		NotAfter:     now.Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	certificateDER, err := x509.CreateCertificate(rand.Reader, &template, &template, &privateKey.PublicKey, privateKey)
	if err != nil {
		t.Fatalf("create TLS certificate: %v", err)
	}
	return tls.Certificate{Certificate: [][]byte{certificateDER}, PrivateKey: privateKey}
}

// serve 接受并处理测试 SMTP 连接。
func (s *testSMTPServer) serve() {
	defer s.wait.Done()
	for {
		connection, err := s.listener.Accept()
		if err != nil {
			return
		}
		s.connections.Add(1)
		s.wait.Add(1)
		go func() {
			defer s.wait.Done()
			s.handle(connection)
		}()
	}
}

// handle 处理测试所需的 SMTP 命令。
func (s *testSMTPServer) handle(connection net.Conn) {
	defer func() {
		_ = connection.Close()
	}()
	reader := bufio.NewReader(connection)
	writer := bufio.NewWriter(connection)
	tlsActive := false
	writeSMTPLine(writer, "220 localhost ESMTP ready")
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		command := strings.TrimSpace(line)
		upperCommand := strings.ToUpper(command)
		switch {
		case strings.HasPrefix(upperCommand, "EHLO "):
			_, _ = writer.WriteString("250-localhost\r\n")
			if s.startTLS && !tlsActive {
				_, _ = writer.WriteString("250-STARTTLS\r\n")
			} else {
				_, _ = writer.WriteString("250-AUTH PLAIN\r\n")
			}
			_, _ = writer.WriteString("250 8BITMIME\r\n")
			_ = writer.Flush()
		case upperCommand == "STARTTLS" && s.startTLS && !tlsActive:
			writeSMTPLine(writer, "220 2.0.0 ready to start TLS")
			tlsConnection := tls.Server(connection, s.tlsConfig.Clone())
			if err := tlsConnection.Handshake(); err != nil {
				return
			}
			connection = tlsConnection
			reader = bufio.NewReader(connection)
			writer = bufio.NewWriter(connection)
			tlsActive = true
		case strings.HasPrefix(upperCommand, "HELO "):
			writeSMTPLine(writer, "250 localhost")
		case strings.HasPrefix(upperCommand, "AUTH PLAIN"):
			writeSMTPLine(writer, "235 2.7.0 authentication successful")
		case strings.HasPrefix(upperCommand, "MAIL FROM:"):
			writeSMTPLine(writer, "250 2.1.0 sender accepted")
		case strings.HasPrefix(upperCommand, "RCPT TO:"):
			writeSMTPLine(writer, "250 2.1.5 recipient accepted")
		case upperCommand == "DATA":
			writeSMTPLine(writer, "354 end data with <CR><LF>.<CR><LF>")
			var raw strings.Builder
			for {
				dataLine, readErr := reader.ReadString('\n')
				if readErr != nil {
					return
				}
				if dataLine == ".\r\n" {
					break
				}
				if strings.HasPrefix(dataLine, "..") {
					dataLine = dataLine[1:]
				}
				raw.WriteString(dataLine)
			}
			s.messages <- raw.String()
			writeSMTPLine(writer, "250 2.0.0 queued")
		case upperCommand == "NOOP" || upperCommand == "RSET":
			writeSMTPLine(writer, "250 2.0.0 ok")
		case upperCommand == "QUIT":
			writeSMTPLine(writer, "221 2.0.0 bye")
			return
		default:
			writeSMTPLine(writer, "500 5.5.1 unsupported command")
		}
	}
}

// Close 停止测试 SMTP 服务并等待连接退出。
func (s *testSMTPServer) Close() {
	s.closeOnce.Do(func() {
		_ = s.listener.Close()
	})
	s.wait.Wait()
}

// writeSMTPLine 写入并刷新一行 SMTP 响应。
func writeSMTPLine(writer *bufio.Writer, value string) {
	_, _ = writer.WriteString(value + "\r\n")
	_ = writer.Flush()
}

// TestSenderSMTPIntegration 验证真实 SMTP 认证、MIME 发送和连接复用。
func TestSenderSMTPIntegration(t *testing.T) {
	server := newTestSMTPServer(t)
	t.Cleanup(server.Close)
	host, portText, err := net.SplitHostPort(server.listener.Addr().String())
	if err != nil {
		t.Fatalf("split SMTP address: %v", err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatalf("parse SMTP port: %v", err)
	}
	var dialCount atomic.Int32
	sender, err := NewSender(SenderConfig{
		Endpoint: Endpoint{Host: host, Port: port, TLSMode: TLSModePlain},
		Auth:     PasswordAuth("sender@example.com", "password"),
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			dialCount.Add(1)
			return (&net.Dialer{}).DialContext(ctx, network, address)
		},
		Timeout:           time.Second,
		MaxConnections:    1,
		AllowInsecureAuth: true,
	})
	if err != nil {
		t.Fatalf("new sender: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = sender.Close(ctx)
	})
	message := OutgoingMessage{
		From:    Address{Name: "Sender", Email: "sender@example.com"},
		To:      []Address{{Email: "receiver@example.com"}},
		BCC:     []Address{{Email: "audit@example.com"}},
		Subject: "MailKit integration",
		Text:    "plain body",
		HTML:    "<p>html body</p>",
	}
	for index := 0; index < 2; index++ {
		if err := sender.Send(context.Background(), message); err != nil {
			t.Fatalf("send message %d: %v", index, err)
		}
	}
	closeCtx, closeCancel := context.WithTimeout(context.Background(), time.Second)
	defer closeCancel()
	if err := sender.Close(closeCtx); err != nil {
		t.Fatalf("close sender: %v", err)
	}
	if server.connections.Load() != 1 {
		t.Fatalf("SMTP connection count = %d, want 1", server.connections.Load())
	}
	if dialCount.Load() != 1 {
		t.Fatalf("SMTP custom dial count = %d, want 1", dialCount.Load())
	}
	for index := 0; index < 2; index++ {
		select {
		case raw := <-server.messages:
			if !strings.Contains(raw, "Subject: MailKit integration") || !strings.Contains(raw, "plain body") {
				t.Fatalf("unexpected SMTP message %d: %s", index, raw)
			}
			if strings.Contains(strings.ToLower(raw), "bcc:") {
				t.Fatalf("BCC header leaked into SMTP data: %s", raw)
			}
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for SMTP message")
		}
	}
	if err := sender.Send(context.Background(), message); !errors.Is(err, ErrClosed) {
		t.Fatalf("send after close error = %v, want ErrClosed", err)
	}
}

// TestSenderImplicitTLSCustomDialIntegration 验证自定义拨号器上的隐式 TLS 和 SMTP 认证。
func TestSenderImplicitTLSCustomDialIntegration(t *testing.T) {
	server := newTestSMTPTLSServer(t)
	t.Cleanup(server.Close)
	host, portText, err := net.SplitHostPort(server.listener.Addr().String())
	if err != nil {
		t.Fatalf("split TLS SMTP address: %v", err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatalf("parse TLS SMTP port: %v", err)
	}
	var dialCount atomic.Int32
	sender, err := NewSender(SenderConfig{
		Endpoint: Endpoint{Host: host, Port: port, TLSMode: TLSModeImplicit},
		Auth:     PasswordAuth("sender@example.com", "password"),
		TLSConfig: &tls.Config{
			InsecureSkipVerify: true, // 测试服务使用运行时生成的自签名证书。
			MinVersion:         tls.VersionTLS12,
		},
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			dialCount.Add(1)
			return (&net.Dialer{}).DialContext(ctx, network, address)
		},
		Timeout:        time.Second,
		MaxConnections: 1,
	})
	if err != nil {
		t.Fatalf("new TLS sender: %v", err)
	}
	message := OutgoingMessage{
		From:    Address{Email: "sender@example.com"},
		To:      []Address{{Email: "receiver@example.com"}},
		Subject: "MailKit TLS integration",
		Text:    "encrypted body",
	}
	if err := sender.Send(context.Background(), message); err != nil {
		t.Fatalf("send TLS message: %v", err)
	}
	closeCtx, closeCancel := context.WithTimeout(context.Background(), time.Second)
	defer closeCancel()
	if err := sender.Close(closeCtx); err != nil {
		t.Fatalf("close TLS sender: %v", err)
	}
	if dialCount.Load() != 1 {
		t.Fatalf("TLS SMTP custom dial count = %d, want 1", dialCount.Load())
	}
	select {
	case raw := <-server.messages:
		if !strings.Contains(raw, "Subject: MailKit TLS integration") {
			t.Fatalf("unexpected TLS SMTP message: %s", raw)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for TLS SMTP message")
	}
}

// TestSenderSTARTTLSIntegration 验证 SMTP STARTTLS 升级、认证和发送链路。
func TestSenderSTARTTLSIntegration(t *testing.T) {
	server := newTestSMTPSTARTTLSServer(t)
	t.Cleanup(server.Close)
	host, portText, err := net.SplitHostPort(server.listener.Addr().String())
	if err != nil {
		t.Fatalf("split STARTTLS SMTP address: %v", err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatalf("parse STARTTLS SMTP port: %v", err)
	}
	sender, err := NewSender(SenderConfig{
		Endpoint: Endpoint{Host: host, Port: port, TLSMode: TLSModeSTARTTLS},
		Auth:     PasswordAuth("sender@example.com", "password"),
		TLSConfig: &tls.Config{
			InsecureSkipVerify: true, // 测试服务使用运行时生成的自签名证书。
			MinVersion:         tls.VersionTLS12,
		},
		Timeout:        time.Second,
		MaxConnections: 1,
	})
	if err != nil {
		t.Fatalf("new STARTTLS sender: %v", err)
	}
	message := OutgoingMessage{
		From:    Address{Email: "sender@example.com"},
		To:      []Address{{Email: "receiver@example.com"}},
		Subject: "MailKit STARTTLS integration",
		Text:    "encrypted body",
	}
	if err := sender.Send(context.Background(), message); err != nil {
		t.Fatalf("send STARTTLS message: %v", err)
	}
	closeCtx, closeCancel := context.WithTimeout(context.Background(), time.Second)
	defer closeCancel()
	if err := sender.Close(closeCtx); err != nil {
		t.Fatalf("close STARTTLS sender: %v", err)
	}
	select {
	case raw := <-server.messages:
		if !strings.Contains(raw, "Subject: MailKit STARTTLS integration") {
			t.Fatalf("unexpected STARTTLS SMTP message: %s", raw)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for STARTTLS SMTP message")
	}
}
