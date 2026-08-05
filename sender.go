package mailkit

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	stdmail "net/mail"
	"net/textproto"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	mail "github.com/wneessen/go-mail"
	mailSMTP "github.com/wneessen/go-mail/smtp"
)

const (
	defaultSMTPTimeout        = 15 * time.Second
	defaultSMTPConnections    = 2
	defaultConnectionLifetime = 10 * time.Minute
)

// RetryPolicy 控制 SMTP 临时错误的重试行为。
//
// MaxAttempts 包含首次发送。默认值为 1，避免在服务端已经接收邮件但客户端
// 未收到响应的模糊场景中自动产生重复邮件。
type RetryPolicy struct {
	MaxAttempts int           // MaxAttempts 是包含首次发送的最大尝试次数。
	Backoff     time.Duration // Backoff 是两次发送尝试之间的固定等待时间。
}

// SenderConfig 描述 SMTP Sender 的运行配置。
type SenderConfig struct {
	Endpoint              Endpoint        // Endpoint 是 SMTP 服务地址。
	Auth                  Auth            // Auth 是 SMTP 认证信息。
	TLSConfig             *tls.Config     // TLSConfig 是可选的自定义 TLS 配置。
	DialContext           DialContextFunc // DialContext 是可选的自定义网络拨号函数。
	Timeout               time.Duration   // Timeout 是 SMTP 建连和命令超时。
	MaxConnections        int             // MaxConnections 是并发 SMTP 连接上限。
	ConnectionMaxLifetime time.Duration   // ConnectionMaxLifetime 是连接最大复用时间。
	Retry                 RetryPolicy     // Retry 控制临时错误重试。
	AllowInsecureAuth     bool            // AllowInsecureAuth 允许在明文链路发送认证信息。
}

// normalized 返回补齐默认值后的 Sender 配置。
func (c SenderConfig) normalized() SenderConfig {
	result := c
	if result.Timeout == 0 {
		result.Timeout = defaultSMTPTimeout
	}
	if result.MaxConnections == 0 {
		result.MaxConnections = defaultSMTPConnections
	}
	if result.ConnectionMaxLifetime == 0 {
		result.ConnectionMaxLifetime = defaultConnectionLifetime
	}
	if result.Retry.MaxAttempts == 0 {
		result.Retry.MaxAttempts = 1
	}
	if result.TLSConfig != nil {
		result.TLSConfig = result.TLSConfig.Clone()
	}
	return result
}

// Validate 检查 SMTP Sender 配置是否完整。
func (c SenderConfig) Validate() error {
	if err := c.Endpoint.Validate(); err != nil {
		return err
	}
	if err := c.Auth.validate(); err != nil {
		return err
	}
	if c.Timeout < 0 || c.MaxConnections < 0 || c.ConnectionMaxLifetime < 0 {
		return fmt.Errorf("%w: sender limits cannot be negative", ErrInvalidConfig)
	}
	if c.Retry.MaxAttempts < 0 || c.Retry.Backoff < 0 {
		return fmt.Errorf("%w: retry policy cannot be negative", ErrInvalidConfig)
	}
	if c.Endpoint.TLSMode == TLSModePlain && !c.AllowInsecureAuth {
		return fmt.Errorf("%w: plaintext SMTP authentication requires AllowInsecureAuth", ErrInvalidConfig)
	}
	return nil
}

// SenderStats 是 Sender 的线程安全运行快照。
type SenderStats struct {
	Sent           uint64 // Sent 是发送成功数量。
	Failed         uint64 // Failed 是最终发送失败数量。
	Retried        uint64 // Retried 是额外重试次数。
	InFlight       int64  // InFlight 是当前正在发送的数量。
	MaxConnections int    // MaxConnections 是配置的最大并发连接数。
	Closed         bool   // Closed 表示 Sender 是否已经关闭。
}

// SendResult 描述批量发送中单封邮件的执行结果。
type SendResult struct {
	Index     int    // Index 是邮件在输入切片中的位置。
	MessageID string // MessageID 是调用方提供的邮件标识。
	Attempts  int    // Attempts 是实际发送尝试次数。
	Err       error  // Err 是最终错误，成功时为空。
}

// BatchResult 保存批量发送的有序结果和汇总数量。
type BatchResult struct {
	Results   []SendResult // Results 与输入邮件顺序一致。
	Succeeded int          // Succeeded 是成功数量。
	Failed    int          // Failed 是失败数量。
}

// Sender 提供并发受控、连接复用的 SMTP 发送能力。
type Sender interface {
	// Send 发送一封邮件。
	Send(ctx context.Context, message OutgoingMessage) error
	// SendBatch 并发发送多封邮件，并按输入顺序返回结果。
	SendBatch(ctx context.Context, messages []OutgoingMessage) BatchResult
	// Stats 返回当前运行状态快照。
	Stats() SenderStats
	// Close 停止接收新任务，并等待进行中的发送完成。
	Close(ctx context.Context) error
}

// smtpDialer 创建一个可以复用的 SMTP 连接。
type smtpDialer interface {
	Dial(ctx context.Context) (smtpConnection, error)
}

// smtpConnection 发送底层 MIME 邮件。
type smtpConnection interface {
	Send(ctx context.Context, message *mail.Msg) error
	Close() error
}

// smtpWorker 串行复用一个 SMTP 连接。
type smtpWorker struct {
	dialer      smtpDialer
	connection  smtpConnection
	connectedAt time.Time
	maxLifetime time.Duration
}

// smtpSender 是 Sender 的默认实现。
type smtpSender struct {
	config      SenderConfig
	workers     []*smtpWorker
	available   chan *smtpWorker
	done        chan struct{}
	closeDone   chan struct{}
	closeOnce   sync.Once
	lifecycleMu sync.Mutex
	wait        sync.WaitGroup
	closed      bool
	closeErr    error
	sent        atomic.Uint64
	failed      atomic.Uint64
	retried     atomic.Uint64
	inFlight    atomic.Int64
}

// NewSender 创建 SMTP Sender。
// @param config SenderConfig SMTP 运行配置
// @return Sender SMTP Sender
// @return error 创建失败信息
func NewSender(config SenderConfig) (Sender, error) {
	normalized := config.normalized()
	if err := normalized.Validate(); err != nil {
		return nil, wrapError("create sender", ErrorKindConfig, false, err)
	}
	return newSender(normalized, &goMailDialer{config: normalized}), nil
}

// newSender 使用指定底层拨号器创建 Sender，便于协议测试替换网络层。
func newSender(config SenderConfig, dialer smtpDialer) *smtpSender {
	sender := &smtpSender{
		config:    config,
		workers:   make([]*smtpWorker, 0, config.MaxConnections),
		available: make(chan *smtpWorker, config.MaxConnections),
		done:      make(chan struct{}),
		closeDone: make(chan struct{}),
	}
	for index := 0; index < config.MaxConnections; index++ {
		worker := &smtpWorker{dialer: dialer, maxLifetime: config.ConnectionMaxLifetime}
		sender.workers = append(sender.workers, worker)
		sender.available <- worker
	}
	return sender
}

// Send 发送一封邮件。
func (s *smtpSender) Send(ctx context.Context, message OutgoingMessage) error {
	_, err := s.send(ctx, message)
	return err
}

// SendBatch 并发发送多封邮件，并按输入顺序保存执行结果。
func (s *smtpSender) SendBatch(ctx context.Context, messages []OutgoingMessage) BatchResult {
	result := BatchResult{Results: make([]SendResult, len(messages))}
	if len(messages) == 0 {
		return result
	}
	workerCount := min(len(messages), s.config.MaxConnections)
	jobs := make(chan int)
	var wait sync.WaitGroup
	wait.Add(workerCount)
	for index := 0; index < workerCount; index++ {
		go func() {
			defer wait.Done()
			for messageIndex := range jobs {
				attempts, err := s.send(ctx, messages[messageIndex])
				result.Results[messageIndex] = SendResult{
					Index:     messageIndex,
					MessageID: messages[messageIndex].MessageID,
					Attempts:  attempts,
					Err:       err,
				}
			}
		}()
	}
	for index := range messages {
		select {
		case jobs <- index:
		case <-ctx.Done():
			for remaining := index; remaining < len(messages); remaining++ {
				result.Results[remaining] = SendResult{
					Index:     remaining,
					MessageID: messages[remaining].MessageID,
					Err:       ctx.Err(),
				}
			}
			close(jobs)
			wait.Wait()
			return summarizeBatch(result)
		case <-s.done:
			for remaining := index; remaining < len(messages); remaining++ {
				result.Results[remaining] = SendResult{
					Index:     remaining,
					MessageID: messages[remaining].MessageID,
					Err:       ErrClosed,
				}
			}
			close(jobs)
			wait.Wait()
			return summarizeBatch(result)
		}
	}
	close(jobs)
	wait.Wait()
	return summarizeBatch(result)
}

// Stats 返回当前运行状态快照。
func (s *smtpSender) Stats() SenderStats {
	s.lifecycleMu.Lock()
	closed := s.closed
	s.lifecycleMu.Unlock()
	return SenderStats{
		Sent:           s.sent.Load(),
		Failed:         s.failed.Load(),
		Retried:        s.retried.Load(),
		InFlight:       s.inFlight.Load(),
		MaxConnections: len(s.workers),
		Closed:         closed,
	}
}

// Close 停止接收新任务，并在调用方上下文内等待发送完成。
func (s *smtpSender) Close(ctx context.Context) error {
	s.closeOnce.Do(func() {
		s.lifecycleMu.Lock()
		s.closed = true
		close(s.done)
		s.lifecycleMu.Unlock()
		go func() {
			s.wait.Wait()
			var closeErr error
			for _, worker := range s.workers {
				closeErr = errors.Join(closeErr, worker.close())
			}
			s.lifecycleMu.Lock()
			s.closeErr = closeErr
			s.lifecycleMu.Unlock()
			close(s.closeDone)
		}()
	})
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.closeDone:
	}
	s.lifecycleMu.Lock()
	closeErr := s.closeErr
	s.lifecycleMu.Unlock()
	return closeErr
}

// send 执行验证、重试和统计更新。
func (s *smtpSender) send(ctx context.Context, message OutgoingMessage) (int, error) {
	if err := message.Validate(); err != nil {
		s.failed.Add(1)
		return 0, wrapError("validate message", ErrorKindMessage, false, err)
	}
	if err := s.beginSend(); err != nil {
		return 0, err
	}
	defer s.endSend()
	var (
		attempts int
		lastErr  error
	)
	for attempt := 1; attempt <= s.config.Retry.MaxAttempts; attempt++ {
		attempts = attempt
		mimeMessage, closeMessage, err := buildSMTPMessage(message)
		if err != nil {
			s.failed.Add(1)
			return attempt, wrapError("build message", ErrorKindMessage, false, err)
		}
		worker, err := s.acquireWorker(ctx)
		if err == nil {
			err = worker.send(ctx, mimeMessage)
			s.releaseWorker(worker)
		}
		err = errors.Join(err, closeMessage())
		if err == nil {
			s.sent.Add(1)
			return attempt, nil
		}
		lastErr = classifySMTPError("send message", err)
		if attempt == s.config.Retry.MaxAttempts || !IsTemporary(lastErr) {
			break
		}
		s.retried.Add(1)
		if err := waitRetry(ctx, s.config.Retry.Backoff); err != nil {
			lastErr = err
			break
		}
	}
	s.failed.Add(1)
	return attempts, lastErr
}

// beginSend 注册一个进行中的发送任务，并阻止关闭后的新任务进入。
func (s *smtpSender) beginSend() error {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	if s.closed {
		return ErrClosed
	}
	s.wait.Add(1)
	s.inFlight.Add(1)
	return nil
}

// endSend 注销已经完成的发送任务。
func (s *smtpSender) endSend() {
	s.inFlight.Add(-1)
	s.wait.Done()
}

// acquireWorker 等待一个空闲 SMTP 连接槽位。
func (s *smtpSender) acquireWorker(ctx context.Context) (*smtpWorker, error) {
	select {
	case worker := <-s.available:
		return worker, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.done:
		return nil, ErrClosed
	}
}

// releaseWorker 归还 SMTP 连接槽位。
func (s *smtpSender) releaseWorker(worker *smtpWorker) {
	s.available <- worker
}

// send 使用当前连接发送邮件，连接不可用时重新建立。
func (w *smtpWorker) send(ctx context.Context, message *mail.Msg) error {
	if w.connection != nil && w.maxLifetime > 0 && time.Since(w.connectedAt) >= w.maxLifetime {
		_ = w.close()
	}
	if w.connection == nil {
		connection, err := w.dialer.Dial(ctx)
		if err != nil {
			return err
		}
		w.connection = connection
		w.connectedAt = time.Now()
	}
	if err := w.connection.Send(ctx, message); err != nil {
		_ = w.close()
		return err
	}
	return nil
}

// close 关闭 Worker 当前持有的 SMTP 连接。
func (w *smtpWorker) close() error {
	if w.connection == nil {
		return nil
	}
	err := w.connection.Close()
	w.connection = nil
	w.connectedAt = time.Time{}
	return err
}

// goMailDialer 使用 go-mail 创建默认 SMTP 连接。
type goMailDialer struct {
	config SenderConfig
}

// Dial 创建并认证一个 SMTP 连接。
func (d *goMailDialer) Dial(ctx context.Context) (smtpConnection, error) {
	client, err := d.newClient(ctx)
	if err != nil {
		return nil, err
	}
	connection, err := client.DialToSMTPClientWithContext(ctx)
	if err != nil {
		return nil, err
	}
	return &goMailConnection{client: client, connection: connection, timeout: d.config.Timeout}, nil
}

// newClient 构建带当前认证凭证的 go-mail 客户端。
func (d *goMailDialer) newClient(ctx context.Context) (*mail.Client, error) {
	options := []mail.Option{
		mail.WithPort(d.config.Endpoint.Port),
		mail.WithTimeout(d.config.Timeout),
		mail.WithUsername(d.config.Auth.username),
	}
	switch d.config.Endpoint.TLSMode {
	case TLSModePlain:
		options = append(options, mail.WithTLSPolicy(mail.NoTLS))
	case TLSModeSTARTTLS:
		options = append(options, mail.WithTLSPolicy(mail.TLSMandatory))
	case TLSModeImplicit:
		options = append(options, mail.WithSSL())
	}
	tlsConfig := tlsConfigForEndpoint(d.config.Endpoint, d.config.TLSConfig)
	options = append(options, mail.WithTLSConfig(tlsConfig.Clone()))
	if d.config.DialContext != nil {
		dialContext := d.config.DialContext
		if d.config.Endpoint.TLSMode == TLSModeImplicit {
			options = append(options, mail.WithDialContextFunc(func(
				ctx context.Context,
				network string,
				address string,
			) (net.Conn, error) {
				connection, err := dialContext(ctx, network, address)
				if err != nil {
					return nil, err
				}
				tlsConnection := tls.Client(connection, tlsConfig.Clone())
				if err := tlsConnection.HandshakeContext(ctx); err != nil {
					_ = connection.Close()
					return nil, err
				}
				return tlsConnection, nil
			}))
		} else {
			options = append(options, mail.WithDialContextFunc(mail.DialContextFunc(dialContext)))
		}
	}
	switch d.config.Auth.mode {
	case AuthModePassword:
		authType := mail.SMTPAuthAutoDiscover
		if d.config.Endpoint.TLSMode == TLSModePlain && d.config.AllowInsecureAuth {
			authType = mail.SMTPAuthPlainNoEnc
		} else if d.config.Endpoint.TLSMode == TLSModeImplicit && d.config.DialContext != nil {
			// go-mail 无法自动识别自定义拨号器返回的 TLS 状态，显式使用安全 PLAIN 认证。
			authType = mail.SMTPAuthPlain
		}
		options = append(options,
			mail.WithPassword(d.config.Auth.password),
			mail.WithSMTPAuth(authType),
		)
	case AuthModeXOAUTH2:
		token, err := d.config.Auth.token(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, wrapError(
				"load SMTP OAuth2 token",
				ErrorKindAuthentication,
				temporaryDependencyError(err),
				err,
			)
		}
		options = append(options,
			mail.WithPassword(token),
			mail.WithSMTPAuth(mail.SMTPAuthXOAUTH2),
		)
	}
	client, err := mail.NewClient(d.config.Endpoint.Host, options...)
	if err != nil {
		return nil, err
	}
	return client, nil
}

// goMailConnection 包装 go-mail 的可复用 SMTP 连接。
type goMailConnection struct {
	client     *mail.Client
	connection *mailSMTP.Client
	timeout    time.Duration
}

// Send 发送邮件，并在上下文取消时关闭底层连接以中断网络操作。
func (c *goMailConnection) Send(ctx context.Context, message *mail.Msg) error {
	timeout := c.timeout
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return context.DeadlineExceeded
		}
		if timeout == 0 || remaining < timeout {
			timeout = remaining
		}
	}
	if timeout > 0 {
		if err := c.connection.UpdateDeadline(timeout); err != nil {
			return err
		}
	}
	result := make(chan error, 1)
	go func() {
		result <- c.client.SendWithSMTPClient(c.connection, message)
	}()
	select {
	case err := <-result:
		return err
	case <-ctx.Done():
		_ = c.connection.Close()
		<-result
		return ctx.Err()
	}
}

// Close 关闭底层 SMTP 连接。
func (c *goMailConnection) Close() error {
	if c.connection == nil {
		return nil
	}
	return c.connection.Close()
}

// buildSMTPMessage 将 MailKit 邮件模型转换为 go-mail MIME 邮件。
func buildSMTPMessage(source OutgoingMessage) (*mail.Msg, func() error, error) {
	message := mail.NewMsg()
	if source.From.Name == "" {
		if err := message.From(source.From.Email); err != nil {
			return nil, nil, err
		}
	} else if err := message.FromFormat(source.From.Name, source.From.Email); err != nil {
		return nil, nil, err
	}
	if err := setSMTPRecipients(message, source); err != nil {
		return nil, nil, err
	}
	message.Subject(source.Subject)
	if source.MessageID != "" {
		message.SetMessageIDWithValue(strings.Trim(source.MessageID, "<>"))
	}
	for key, values := range source.Headers {
		canonicalKey := textproto.CanonicalMIMEHeaderKey(strings.TrimSpace(key))
		message.SetGenHeader(mail.Header(canonicalKey), append([]string(nil), values...)...)
	}
	if source.Text != "" {
		message.SetBodyString(mail.TypeTextPlain, source.Text)
		if source.HTML != "" {
			message.AddAlternativeString(mail.TypeTextHTML, source.HTML)
		}
	} else {
		message.SetBodyString(mail.TypeTextHTML, source.HTML)
	}
	closers := make([]io.Closer, 0, len(source.Attachments))
	closeAttachments := func() error {
		var closeErr error
		for _, closer := range closers {
			closeErr = errors.Join(closeErr, closer.Close())
		}
		return closeErr
	}
	for _, attachment := range source.Attachments {
		reader, err := attachment.Source()
		if err != nil {
			_ = closeAttachments()
			return nil, nil, fmt.Errorf("open attachment %q: %w", attachment.Filename, err)
		}
		if reader == nil {
			_ = closeAttachments()
			return nil, nil, fmt.Errorf("open attachment %q: source returned a nil reader", attachment.Filename)
		}
		options := make([]mail.FileOption, 0, 2)
		if attachment.ContentType != "" {
			options = append(options, mail.WithFileContentType(mail.ContentType(attachment.ContentType)))
		}
		if attachment.ContentID != "" {
			options = append(options, mail.WithFileContentID(attachment.ContentID))
		}
		if seeker, ok := reader.(io.ReadSeeker); ok {
			if attachment.Inline {
				message.EmbedReadSeeker(attachment.Filename, seeker, options...)
			} else {
				message.AttachReadSeeker(attachment.Filename, seeker, options...)
			}
			closers = append(closers, reader)
		} else {
			if attachment.Inline {
				err = message.EmbedReader(attachment.Filename, reader, options...)
			} else {
				err = message.AttachReader(attachment.Filename, reader, options...)
			}
			closeErr := reader.Close()
			if err != nil || closeErr != nil {
				_ = closeAttachments()
				return nil, nil, errors.Join(err, closeErr)
			}
		}
	}
	return message, closeAttachments, nil
}

// setSMTPRecipients 写入收件人、抄送人、密送人和回复地址。
func setSMTPRecipients(message *mail.Msg, source OutgoingMessage) error {
	if err := message.To(addressStrings(source.To)...); err != nil {
		return err
	}
	if len(source.CC) > 0 {
		if err := message.Cc(addressStrings(source.CC)...); err != nil {
			return err
		}
	}
	if len(source.BCC) > 0 {
		if err := message.Bcc(addressStrings(source.BCC)...); err != nil {
			return err
		}
	}
	if len(source.ReplyTo) > 0 {
		addresses := make([]*stdmail.Address, len(source.ReplyTo))
		for index, address := range source.ReplyTo {
			addresses[index] = &stdmail.Address{Name: address.Name, Address: address.Email}
		}
		message.ReplyToMailAddress(addresses...)
	}
	return nil
}

// addressStrings 将地址模型转换为邮件头字符串。
func addressStrings(addresses []Address) []string {
	result := make([]string, len(addresses))
	for index, address := range addresses {
		result[index] = address.String()
	}
	return result
}

// classifySMTPError 将底层 SMTP 错误转换为稳定的 MailKit 错误。
func classifySMTPError(op string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if IsTemporary(err) {
		return err
	}
	var sendErr *mail.SendError
	if errors.As(err, &sendErr) {
		return wrapError(op, ErrorKindProtocol, sendErr.IsTemp(), err)
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return wrapError(op, ErrorKindConnection, true, err)
	}
	if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
		return wrapError(op, ErrorKindConnection, true, err)
	}
	return wrapError(op, ErrorKindProtocol, false, err)
}

// waitRetry 等待下一次重试，并响应上下文取消。
func waitRetry(ctx context.Context, backoff time.Duration) error {
	if backoff <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(backoff)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// summarizeBatch 统计批量发送结果。
func summarizeBatch(result BatchResult) BatchResult {
	for _, item := range result.Results {
		if item.Err == nil {
			result.Succeeded++
		} else {
			result.Failed++
		}
	}
	return result
}

var reservedSMTPHeaders = map[string]bool{
	"Bcc":          true,
	"Cc":           true,
	"Content-Type": true,
	"Date":         true,
	"From":         true,
	"Message-Id":   true,
	"MIME-Version": true,
	"Reply-To":     true,
	"Subject":      true,
	"To":           true,
}
