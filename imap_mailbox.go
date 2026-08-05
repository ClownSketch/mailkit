package mailkit

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/textproto"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/emersion/go-imap"
	imapClient "github.com/emersion/go-imap/client"
)

// imapMailbox 串行管理一个可重连的 IMAP 会话。
type imapMailbox struct {
	mu              sync.Mutex
	config          MailboxConfig
	client          *imapClient.Client
	closed          bool
	selectedMailbox string
	uidValidity     uint32
	latestUID       uint32
	closing         atomic.Bool
	closeOnce       sync.Once
	closeDone       chan struct{}
	closeErr        error
}

// imapContextDialer 把公共 DialContextFunc 适配为 go-imap 拨号器。
type imapContextDialer struct {
	ctx        context.Context
	dial       DialContextFunc
	connection net.Conn
}

// Dial 建立原始连接，并为 IMAP greeting 和 TLS 握手设置建连截止时间。
func (d *imapContextDialer) Dial(network, address string) (net.Conn, error) {
	connection, err := d.dial(d.ctx, network, address)
	if err != nil {
		return nil, err
	}
	if deadline, ok := d.ctx.Deadline(); ok {
		if err := connection.SetDeadline(deadline); err != nil {
			_ = connection.Close()
			return nil, err
		}
	}
	d.connection = connection
	return connection, nil
}

// clearDeadline 清除建连阶段的截止时间，避免影响后续 IMAP 命令和 IDLE。
func (d *imapContextDialer) clearDeadline() error {
	if d.connection == nil {
		return nil
	}
	return d.connection.SetDeadline(time.Time{})
}

// OpenMailbox 创建并认证一个单邮箱 IMAP 客户端。
// @param ctx context.Context 上下文
// @param config MailboxConfig 单邮箱配置
// @return Mailbox 单邮箱客户端
// @return error 打开失败信息
func OpenMailbox(ctx context.Context, config MailboxConfig) (Mailbox, error) {
	normalized := config.normalized()
	if err := normalized.Validate(); err != nil {
		return nil, wrapError("open mailbox", ErrorKindConfig, false, err)
	}
	mailbox := &imapMailbox{config: normalized, closeDone: make(chan struct{})}
	if err := mailbox.connect(ctx); err != nil {
		return nil, err
	}
	return mailbox, nil
}

// Search 查询邮件，并按 UID 升序返回结果。
func (m *imapMailbox) Search(ctx context.Context, query SearchQuery) (SearchResult, error) {
	if err := query.Validate(); err != nil {
		return SearchResult{}, wrapError("search mailbox", ErrorKindConfig, false, err)
	}
	if m.closing.Load() {
		return SearchResult{}, ErrClosed
	}
	query = query.normalized()
	query.Fetch = query.Fetch.normalized()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.closing.Load() {
		return SearchResult{}, ErrClosed
	}
	if err := m.ensureConnected(ctx); err != nil {
		return SearchResult{}, err
	}
	client := m.client
	stopCancel := context.AfterFunc(ctx, func() {
		_ = client.Terminate()
	})
	defer stopCancel()
	uidValidity, err := m.selectMailbox(client, query.Mailbox)
	if err != nil {
		m.dropConnection()
		return SearchResult{}, m.operationError(ctx, "select mailbox", err)
	}
	if query.AfterUID == ^uint32(0) {
		return SearchResult{Mailbox: query.Mailbox, UIDValidity: uidValidity, Messages: []ReceivedMessage{}}, nil
	}
	uids, err := client.UidSearch(buildIMAPSearchCriteria(query))
	if err != nil {
		m.dropConnection()
		return SearchResult{}, m.operationError(ctx, "search mailbox", err)
	}
	sort.Slice(uids, func(left, right int) bool { return uids[left] < uids[right] })
	if query.Limit > 0 && len(uids) > query.Limit {
		uids = uids[:query.Limit]
	}
	if len(uids) == 0 {
		return SearchResult{Mailbox: query.Mailbox, UIDValidity: uidValidity, Messages: []ReceivedMessage{}}, nil
	}
	messages, err := m.fetchMetadata(client, query.Mailbox, uidValidity, uids)
	if err != nil {
		m.dropConnection()
		return SearchResult{}, m.operationError(ctx, "fetch message metadata", err)
	}
	if query.Fetch.IncludeBody {
		if err := m.fetchBodies(client, messages, query.Fetch); err != nil {
			m.dropConnection()
			return SearchResult{}, m.operationError(ctx, "fetch message bodies", err)
		}
	}
	sort.Slice(messages, func(left, right int) bool { return messages[left].UID < messages[right].UID })
	return SearchResult{Mailbox: query.Mailbox, UIDValidity: uidValidity, Messages: messages}, nil
}

// scanUIDs 查询满足条件的 UID，并返回扫描时的邮箱身份和最新 UID。
func (m *imapMailbox) scanUIDs(ctx context.Context, query SearchQuery) (mailboxUIDScan, error) {
	if err := query.Validate(); err != nil {
		return mailboxUIDScan{}, wrapError("scan mailbox UIDs", ErrorKindConfig, false, err)
	}
	if m.closing.Load() {
		return mailboxUIDScan{}, ErrClosed
	}
	query = query.normalized()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.closing.Load() {
		return mailboxUIDScan{}, ErrClosed
	}
	if err := m.ensureConnected(ctx); err != nil {
		return mailboxUIDScan{}, err
	}
	client := m.client
	stopCancel := context.AfterFunc(ctx, func() {
		_ = client.Terminate()
	})
	defer stopCancel()
	var uidValidity uint32
	if query.AfterUID == ^uint32(0) {
		// 首次定位最新 UID 时强制刷新邮箱状态，避免使用已经过期的 UIDNext。
		status, err := client.Select(query.Mailbox, true)
		if err != nil {
			m.dropConnection()
			return mailboxUIDScan{}, m.operationError(ctx, "select mailbox for UID scan", err)
		}
		m.updateSelectedMailbox(query.Mailbox, status)
		uidValidity = status.UidValidity
	} else {
		selectedUIDValidity, selectErr := m.selectMailbox(client, query.Mailbox)
		if selectErr != nil {
			m.dropConnection()
			return mailboxUIDScan{}, m.operationError(ctx, "select mailbox for UID scan", selectErr)
		}
		uidValidity = selectedUIDValidity
	}
	result := mailboxUIDScan{
		Mailbox:     query.Mailbox,
		UIDValidity: uidValidity,
		LatestUID:   m.latestUID,
		UIDs:        []uint32{},
	}
	if query.AfterUID == ^uint32(0) {
		return result, nil
	}
	uids, err := client.UidSearch(buildIMAPSearchCriteria(query))
	if err != nil {
		m.dropConnection()
		return mailboxUIDScan{}, m.operationError(ctx, "scan mailbox UIDs", err)
	}
	sort.Slice(uids, func(left, right int) bool { return uids[left] < uids[right] })
	result.UIDs = uids
	return result, nil
}

// fetchUIDs 按精确 UID 批量读取邮件，避免每批重复执行全量搜索。
func (m *imapMailbox) fetchUIDs(
	ctx context.Context,
	query SearchQuery,
	uids []uint32,
) (SearchResult, error) {
	if err := query.Validate(); err != nil {
		return SearchResult{}, wrapError("fetch mailbox UIDs", ErrorKindConfig, false, err)
	}
	if m.closing.Load() {
		return SearchResult{}, ErrClosed
	}
	query = query.normalized()
	query.Fetch = query.Fetch.normalized()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.closing.Load() {
		return SearchResult{}, ErrClosed
	}
	if err := m.ensureConnected(ctx); err != nil {
		return SearchResult{}, err
	}
	client := m.client
	stopCancel := context.AfterFunc(ctx, func() {
		_ = client.Terminate()
	})
	defer stopCancel()
	uidValidity, err := m.selectMailbox(client, query.Mailbox)
	if err != nil {
		m.dropConnection()
		return SearchResult{}, m.operationError(ctx, "select mailbox for UID fetch", err)
	}
	if len(uids) == 0 {
		return SearchResult{Mailbox: query.Mailbox, UIDValidity: uidValidity, Messages: []ReceivedMessage{}}, nil
	}
	messages, err := m.fetchMetadata(client, query.Mailbox, uidValidity, uids)
	if err != nil {
		m.dropConnection()
		return SearchResult{}, m.operationError(ctx, "fetch message metadata", err)
	}
	if query.Fetch.IncludeBody {
		if err := m.fetchBodies(client, messages, query.Fetch); err != nil {
			m.dropConnection()
			return SearchResult{}, m.operationError(ctx, "fetch message bodies", err)
		}
	}
	sort.Slice(messages, func(left, right int) bool { return messages[left].UID < messages[right].UID })
	return SearchResult{Mailbox: query.Mailbox, UIDValidity: uidValidity, Messages: messages}, nil
}

// Close 关闭 IMAP 会话，并阻止后续查询。
func (m *imapMailbox) Close(ctx context.Context) error {
	m.closeOnce.Do(func() {
		m.closing.Store(true)
		go m.closeConnection()
	})
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-m.closeDone:
		return m.closeErr
	}
}

// closeConnection 等待当前操作结束并完成唯一一次 IMAP 会话关闭。
func (m *imapMailbox) closeConnection() {
	m.mu.Lock()
	defer m.mu.Unlock()
	defer close(m.closeDone)
	m.closed = true
	if m.client == nil {
		return
	}
	client := m.client
	m.client = nil
	closeCtx, cancel := context.WithTimeout(context.Background(), m.config.CommandTimeout)
	defer cancel()
	stopCancel := context.AfterFunc(closeCtx, func() {
		_ = client.Terminate()
	})
	defer stopCancel()
	if err := client.Logout(); err != nil && !errors.Is(err, imapClient.ErrAlreadyLoggedOut) {
		_ = client.Terminate()
		m.closeErr = m.operationError(closeCtx, "close mailbox", err)
	}
}

// ensureConnected 保证当前邮箱存在可用 IMAP 会话。
func (m *imapMailbox) ensureConnected(ctx context.Context) error {
	if m.client != nil && m.client.State() != imap.LogoutState {
		return nil
	}
	return m.connect(ctx)
}

// connect 建立 IMAP 连接并执行认证。
func (m *imapMailbox) connect(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	address := net.JoinHostPort(m.config.Endpoint.Host, fmt.Sprintf("%d", m.config.Endpoint.Port))
	dialCtx, dialCancel := context.WithTimeout(ctx, m.config.ConnectTimeout)
	defer dialCancel()
	var (
		dialer        imapClient.Dialer = &net.Dialer{Timeout: m.config.ConnectTimeout}
		contextDialer *imapContextDialer
	)
	if m.config.DialContext != nil {
		contextDialer = &imapContextDialer{ctx: dialCtx, dial: m.config.DialContext}
		dialer = contextDialer
	}
	tlsConfig := tlsConfigForEndpoint(m.config.Endpoint, m.config.TLSConfig)
	var (
		client *imapClient.Client
		err    error
	)
	switch m.config.Endpoint.TLSMode {
	case TLSModePlain:
		client, err = imapClient.DialWithDialer(dialer, address)
	case TLSModeSTARTTLS:
		client, err = imapClient.DialWithDialer(dialer, address)
		if err == nil {
			err = client.StartTLS(tlsConfig.Clone())
		}
	case TLSModeImplicit:
		client, err = imapClient.DialWithDialerTLS(dialer, address, tlsConfig.Clone())
	}
	if err == nil && contextDialer != nil {
		err = contextDialer.clearDeadline()
	}
	if err != nil {
		if client != nil {
			_ = client.Terminate()
		}
		return m.operationError(ctx, "connect mailbox", err)
	}
	client.Timeout = m.config.CommandTimeout
	stopCancel := context.AfterFunc(ctx, func() {
		_ = client.Terminate()
	})
	defer stopCancel()
	switch m.config.Auth.mode {
	case AuthModePassword:
		err = client.Login(m.config.Auth.username, m.config.Auth.password)
	case AuthModeXOAUTH2:
		token, tokenErr := m.config.Auth.token(ctx)
		if tokenErr != nil {
			_ = client.Terminate()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return wrapError(
				"load IMAP OAuth2 token",
				ErrorKindAuthentication,
				temporaryDependencyError(tokenErr),
				tokenErr,
			)
		}
		err = client.Authenticate(&xoauth2SASLClient{username: m.config.Auth.username, token: token})
	}
	if err != nil {
		_ = client.Terminate()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return classifyIMAPAuthenticationError("authenticate mailbox", err)
	}
	m.client = client
	m.selectedMailbox = ""
	m.uidValidity = 0
	m.latestUID = 0
	return nil
}

// selectMailbox 只在目录变化或会话重建后重新执行 SELECT。
func (m *imapMailbox) selectMailbox(client *imapClient.Client, mailbox string) (uint32, error) {
	if client.State() == imap.SelectedState && m.selectedMailbox == mailbox && m.uidValidity > 0 {
		return m.uidValidity, nil
	}
	status, err := client.Select(mailbox, true)
	if err != nil {
		return 0, err
	}
	m.updateSelectedMailbox(mailbox, status)
	return status.UidValidity, nil
}

// updateSelectedMailbox 保存最近一次 SELECT 返回的邮箱身份和 UID 边界。
func (m *imapMailbox) updateSelectedMailbox(mailbox string, status *imap.MailboxStatus) {
	m.selectedMailbox = mailbox
	m.uidValidity = status.UidValidity
	m.latestUID = 0
	if status.UidNext > 0 {
		m.latestUID = status.UidNext - 1
	}
}

// fetchMetadata 获取邮件元数据，不读取正文和附件。
func (m *imapMailbox) fetchMetadata(
	client *imapClient.Client,
	mailbox string,
	uidValidity uint32,
	uids []uint32,
) ([]ReceivedMessage, error) {
	sequence := new(imap.SeqSet)
	sequence.AddNum(uids...)
	items := []imap.FetchItem{
		imap.FetchUid,
		imap.FetchEnvelope,
		imap.FetchFlags,
		imap.FetchInternalDate,
		imap.FetchRFC822Size,
	}
	channel := make(chan *imap.Message, len(uids))
	result := make(chan error, 1)
	go func() {
		result <- client.UidFetch(sequence, items, channel)
	}()
	messages := make([]ReceivedMessage, 0, len(uids))
	for source := range channel {
		if source == nil {
			continue
		}
		target := ReceivedMessage{
			AccountID:   m.config.AccountID,
			Mailbox:     mailbox,
			UIDValidity: uidValidity,
			UID:         source.Uid,
			ReceivedAt:  source.InternalDate,
			Flags:       append([]string(nil), source.Flags...),
			Size:        source.Size,
		}
		copyIMAPEnvelope(&target, source.Envelope)
		messages = append(messages, target)
	}
	if err := <-result; err != nil {
		return nil, err
	}
	return messages, nil
}

// fetchBodies 只读取未超过大小限制的邮件正文。
func (m *imapMailbox) fetchBodies(
	client *imapClient.Client,
	messages []ReceivedMessage,
	options FetchOptions,
) error {
	messageByUID := make(map[uint32]*ReceivedMessage, len(messages))
	sequence := new(imap.SeqSet)
	for index := range messages {
		message := &messages[index]
		messageByUID[message.UID] = message
		if int64(message.Size) > options.MaxMessageBytes {
			message.ParseError = fmt.Errorf(
				"%w: UID %d exceeds %d bytes",
				ErrMessageTooLarge,
				message.UID,
				options.MaxMessageBytes,
			)
			continue
		}
		sequence.AddNum(message.UID)
	}
	if len(sequence.Set) == 0 {
		return nil
	}
	section := &imap.BodySectionName{Peek: true}
	items := []imap.FetchItem{imap.FetchUid, section.FetchItem()}
	channel := make(chan *imap.Message, len(messageByUID))
	result := make(chan error, 1)
	go func() {
		result <- client.UidFetch(sequence, items, channel)
	}()
	for source := range channel {
		if source == nil {
			continue
		}
		target := messageByUID[source.Uid]
		if target == nil {
			continue
		}
		body := source.GetBody(section)
		if body == nil {
			target.ParseError = errors.New("mailkit: IMAP server returned an empty message body")
			continue
		}
		parseMIMEMessage(target, body, options)
	}
	return <-result
}

// dropConnection 丢弃发生协议错误的 IMAP 会话，下次查询会重新连接。
func (m *imapMailbox) dropConnection() {
	if m.client != nil {
		_ = m.client.Terminate()
		m.client = nil
		m.selectedMailbox = ""
		m.uidValidity = 0
		m.latestUID = 0
	}
}

// operationError 优先返回调用方上下文错误，再分类 IMAP 错误。
func (m *imapMailbox) operationError(ctx context.Context, op string, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return classifyIMAPError(op, err)
}

// buildIMAPSearchCriteria 将公共查询转换为 IMAP 查询条件。
func buildIMAPSearchCriteria(query SearchQuery) *imap.SearchCriteria {
	criteria := imap.NewSearchCriteria()
	if query.AfterUID > 0 && query.AfterUID < ^uint32(0) {
		criteria.Uid = new(imap.SeqSet)
		criteria.Uid.AddRange(query.AfterUID+1, 0)
	}
	criteria.Since = query.Since
	criteria.Before = query.Before
	if query.From != "" {
		criteria.Header.Set("From", query.From)
	}
	if query.To != "" {
		criteria.Header.Set("To", query.To)
	}
	if query.Subject != "" {
		criteria.Header.Set("Subject", query.Subject)
	}
	if query.Text != "" {
		criteria.Text = []string{query.Text}
	}
	for key, value := range query.Headers {
		criteria.Header.Set(textproto.CanonicalMIMEHeaderKey(key), value)
	}
	criteria.WithFlags = append([]string(nil), query.WithFlags...)
	criteria.WithoutFlags = append([]string(nil), query.WithoutFlags...)
	return criteria
}

// copyIMAPEnvelope 把 go-imap 邮件信封转换为公共邮件模型。
func copyIMAPEnvelope(target *ReceivedMessage, envelope *imap.Envelope) {
	if envelope == nil {
		return
	}
	target.MessageID = strings.Trim(envelope.MessageId, "<>")
	target.InReplyTo = strings.Trim(envelope.InReplyTo, "<>")
	target.Subject = envelope.Subject
	target.Date = envelope.Date
	target.From = copyIMAPAddresses(envelope.From)
	target.To = copyIMAPAddresses(envelope.To)
	target.CC = copyIMAPAddresses(envelope.Cc)
	target.ReplyTo = copyIMAPAddresses(envelope.ReplyTo)
}

// copyIMAPAddresses 把 go-imap 地址转换为公共地址模型。
func copyIMAPAddresses(source []*imap.Address) []Address {
	result := make([]Address, 0, len(source))
	for _, address := range source {
		if address == nil {
			continue
		}
		result = append(result, Address{Name: address.PersonalName, Email: address.Address()})
	}
	return result
}

// classifyIMAPError 将底层 IMAP 错误转换为稳定的 MailKit 错误。
func classifyIMAPError(op string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var netErr net.Error
	if errors.As(err, &netErr) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) {
		return wrapError(op, ErrorKindConnection, true, err)
	}
	return wrapError(op, ErrorKindProtocol, false, err)
}

// classifyIMAPAuthenticationError 区分永久凭证拒绝和认证阶段的临时断线。
func classifyIMAPAuthenticationError(op string, err error) error {
	classified := classifyIMAPError(op, err)
	var mailErr *Error
	if errors.As(classified, &mailErr) && mailErr.Kind == ErrorKindConnection {
		return classified
	}
	if errors.Is(classified, context.Canceled) || errors.Is(classified, context.DeadlineExceeded) {
		return classified
	}
	return wrapError(op, ErrorKindAuthentication, false, err)
}

// xoauth2SASLClient 实现 Gmail 和 Microsoft IMAP 使用的 SASL XOAUTH2。
type xoauth2SASLClient struct {
	username string
	token    string
	started  bool
}

// Start 返回 XOAUTH2 首次认证载荷。
func (c *xoauth2SASLClient) Start() (string, []byte, error) {
	if c.started {
		return "", nil, errors.New("mailkit: XOAUTH2 authentication already started")
	}
	c.started = true
	payload := fmt.Sprintf("user=%s\x01auth=Bearer %s\x01\x01", c.username, c.token)
	return "XOAUTH2", []byte(payload), nil
}

// Next 在服务端返回错误挑战时发送空响应结束认证。
func (c *xoauth2SASLClient) Next([]byte) ([]byte, error) {
	return []byte{}, nil
}
