package mailkit

import (
	"context"
	"errors"
	"time"

	imapClient "github.com/emersion/go-imap/client"
)

const (
	defaultPollInterval = 30 * time.Second
	defaultIdleRefresh  = 25 * time.Minute
)

// wait 等待邮箱更新；服务端不支持 IDLE 时由 go-imap 自动回退到轮询。
func (m *imapMailbox) wait(
	ctx context.Context,
	mailbox string,
	preferIdle bool,
	pollInterval time.Duration,
	idleRefresh time.Duration,
) error {
	if m.closing.Load() {
		return ErrClosed
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.closing.Load() {
		return ErrClosed
	}
	if err := m.ensureConnected(ctx); err != nil {
		return err
	}
	client := m.client
	if _, err := m.selectMailbox(client, mailbox); err != nil {
		m.dropConnection()
		return m.operationError(ctx, "select mailbox for monitor", err)
	}
	if pollInterval <= 0 {
		pollInterval = defaultPollInterval
	}
	if !preferIdle {
		timer := time.NewTimer(pollInterval)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
		if err := client.Noop(); err != nil {
			m.dropConnection()
			return m.operationError(ctx, "poll mailbox", err)
		}
		return nil
	}
	if idleRefresh <= 0 {
		idleRefresh = defaultIdleRefresh
	}
	updates := make(chan imapClient.Update, 16)
	client.Updates = updates
	stopIdle := make(chan struct{})
	idleDone := make(chan error, 1)
	go func() {
		idleDone <- client.Idle(stopIdle, &imapClient.IdleOptions{
			LogoutTimeout: idleRefresh,
			PollInterval:  pollInterval,
		})
	}()
	stopCancel := context.AfterFunc(ctx, func() {
		_ = client.Terminate()
	})
	defer stopCancel()
	var idleErr error
	select {
	case <-ctx.Done():
		close(stopIdle)
		<-idleDone
		idleErr = ctx.Err()
	case <-updates:
		close(stopIdle)
		idleErr = <-idleDone
	case idleErr = <-idleDone:
		close(stopIdle)
	}
	client.Updates = nil
	if idleErr != nil && !errors.Is(idleErr, context.Canceled) {
		m.dropConnection()
		return m.operationError(ctx, "wait mailbox update", idleErr)
	}
	return idleErr
}
