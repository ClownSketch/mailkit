package mailkit

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mail "github.com/wneessen/go-mail"
)

// fakeSMTPDialer 为 Sender 测试创建可控的 SMTP 连接。
type fakeSMTPDialer struct {
	connection *fakeSMTPConnection
	dials      atomic.Int64
}

// Dial 返回测试连接并记录建连次数。
func (d *fakeSMTPDialer) Dial(context.Context) (smtpConnection, error) {
	d.dials.Add(1)
	return d.connection, nil
}

// fakeSMTPConnection 模拟 SMTP 发送、并发和临时错误。
type fakeSMTPConnection struct {
	mu         sync.Mutex
	errors     []error
	delay      time.Duration
	active     atomic.Int64
	maxActive  atomic.Int64
	sendCount  atomic.Int64
	closeCount atomic.Int64
}

// Send 按配置返回错误并统计并发数量。
func (c *fakeSMTPConnection) Send(ctx context.Context, _ *mail.Msg) error {
	active := c.active.Add(1)
	for {
		current := c.maxActive.Load()
		if active <= current || c.maxActive.CompareAndSwap(current, active) {
			break
		}
	}
	defer c.active.Add(-1)
	c.sendCount.Add(1)
	if c.delay > 0 {
		timer := time.NewTimer(c.delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.errors) == 0 {
		return nil
	}
	err := c.errors[0]
	c.errors = c.errors[1:]
	return err
}

// Close 记录关闭次数。
func (c *fakeSMTPConnection) Close() error {
	c.closeCount.Add(1)
	return nil
}

// TestSenderReusesConnection 验证多封邮件复用同一个 SMTP 连接。
func TestSenderReusesConnection(t *testing.T) {
	connection := &fakeSMTPConnection{}
	dialer := &fakeSMTPDialer{connection: connection}
	sender := newSender(testSenderConfig(1), dialer)
	defer func() { _ = sender.Close(context.Background()) }()
	for index := 0; index < 3; index++ {
		if err := sender.Send(context.Background(), testMessage()); err != nil {
			t.Fatalf("send message: %v", err)
		}
	}
	if dialer.dials.Load() != 1 {
		t.Fatalf("expected one SMTP connection, got %d", dialer.dials.Load())
	}
}

// TestSenderRetriesTemporaryError 验证只对临时错误执行配置的重试。
func TestSenderRetriesTemporaryError(t *testing.T) {
	temporary := &Error{Op: "test", Kind: ErrorKindConnection, Temporary: true, Err: errors.New("temporary")}
	connection := &fakeSMTPConnection{errors: []error{temporary}}
	dialer := &fakeSMTPDialer{connection: connection}
	config := testSenderConfig(1)
	config.Retry = RetryPolicy{MaxAttempts: 2, Backoff: time.Millisecond}
	sender := newSender(config, dialer)
	defer func() { _ = sender.Close(context.Background()) }()
	if err := sender.Send(context.Background(), testMessage()); err != nil {
		t.Fatalf("retry message: %v", err)
	}
	if connection.sendCount.Load() != 2 {
		t.Fatalf("expected two attempts, got %d", connection.sendCount.Load())
	}
	if sender.Stats().Retried != 1 {
		t.Fatalf("expected one retry, got %+v", sender.Stats())
	}
}

// TestSenderReopensAttachmentForRetry 验证每次重试都会重新打开附件内容。
func TestSenderReopensAttachmentForRetry(t *testing.T) {
	temporary := &Error{Op: "test", Kind: ErrorKindConnection, Temporary: true, Err: errors.New("temporary")}
	connection := &fakeSMTPConnection{errors: []error{temporary}}
	dialer := &fakeSMTPDialer{connection: connection}
	config := testSenderConfig(1)
	config.Retry = RetryPolicy{MaxAttempts: 2, Backoff: time.Millisecond}
	sender := newSender(config, dialer)
	defer func() { _ = sender.Close(context.Background()) }()
	var opens atomic.Int32
	message := testMessage()
	message.Attachments = []Attachment{{
		Filename: "receipt.txt",
		Source: func() (io.ReadCloser, error) {
			opens.Add(1)
			return io.NopCloser(bytes.NewBufferString("receipt")), nil
		},
	}}
	if err := sender.Send(context.Background(), message); err != nil {
		t.Fatalf("send with attachment retry: %v", err)
	}
	if opens.Load() != 2 {
		t.Fatalf("attachment open count = %d, want 2", opens.Load())
	}
}

// TestSenderBatchPreservesOrder 验证批量结果顺序和并发上限。
func TestSenderBatchPreservesOrder(t *testing.T) {
	connection := &fakeSMTPConnection{delay: 5 * time.Millisecond}
	dialer := &fakeSMTPDialer{connection: connection}
	sender := newSender(testSenderConfig(3), dialer)
	defer func() { _ = sender.Close(context.Background()) }()
	messages := make([]OutgoingMessage, 20)
	for index := range messages {
		messages[index] = testMessage()
		messages[index].MessageID = string(rune('a' + index))
	}
	result := sender.SendBatch(context.Background(), messages)
	if result.Succeeded != len(messages) || result.Failed != 0 {
		t.Fatalf("unexpected batch summary: %+v", result)
	}
	for index, item := range result.Results {
		if item.Index != index || item.MessageID != messages[index].MessageID {
			t.Fatalf("result order changed at %d: %+v", index, item)
		}
	}
	if connection.maxActive.Load() > 3 {
		t.Fatalf("connection limit exceeded: %d", connection.maxActive.Load())
	}
}

// TestSenderCloseCanResumeAfterTimeout 验证首次关闭超时后可以继续等待同一关闭流程。
func TestSenderCloseCanResumeAfterTimeout(t *testing.T) {
	connection := &fakeSMTPConnection{delay: 30 * time.Millisecond}
	dialer := &fakeSMTPDialer{connection: connection}
	sender := newSender(testSenderConfig(1), dialer)
	sendDone := make(chan error, 1)
	go func() {
		sendDone <- sender.Send(context.Background(), testMessage())
	}()
	for sender.Stats().InFlight == 0 {
		time.Sleep(time.Millisecond)
	}
	timeoutCtx, timeoutCancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer timeoutCancel()
	if err := sender.Close(timeoutCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("first close error = %v, want deadline exceeded", err)
	}
	if err := <-sendDone; err != nil {
		t.Fatalf("send message: %v", err)
	}
	closeCtx, closeCancel := context.WithTimeout(context.Background(), time.Second)
	defer closeCancel()
	if err := sender.Close(closeCtx); err != nil {
		t.Fatalf("second close: %v", err)
	}
	if connection.closeCount.Load() != 1 {
		t.Fatalf("connection close count = %d, want 1", connection.closeCount.Load())
	}
}

// testSenderConfig 返回测试 Sender 配置。
func testSenderConfig(maxConnections int) SenderConfig {
	return SenderConfig{
		Endpoint:              Endpoint{Host: "smtp.example.com", Port: 465, TLSMode: TLSModeImplicit},
		Auth:                  PasswordAuth("sender@example.com", "password"),
		Timeout:               time.Second,
		MaxConnections:        maxConnections,
		ConnectionMaxLifetime: time.Minute,
		Retry:                 RetryPolicy{MaxAttempts: 1},
	}
}

// testMessage 返回一封满足发送约束的测试邮件。
func testMessage() OutgoingMessage {
	return OutgoingMessage{
		From:    Address{Email: "sender@example.com"},
		To:      []Address{{Email: "receiver@example.com"}},
		Subject: "mailkit test",
		Text:    "hello",
	}
}
