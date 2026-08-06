package mailkit

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeMailboxFactory 记录 Hub 打开的邮箱会话，并允许测试替换连接结果。
type fakeMailboxFactory struct {
	mu       sync.Mutex
	openFunc func(config MailboxConfig) (monitoredMailbox, error)
	opens    int
	configs  []MailboxConfig
}

// Open 创建测试邮箱会话。
func (f *fakeMailboxFactory) Open(_ context.Context, config MailboxConfig) (monitoredMailbox, error) {
	f.mu.Lock()
	f.opens++
	f.configs = append(f.configs, config)
	openFunc := f.openFunc
	f.mu.Unlock()
	return openFunc(config)
}

// snapshot 返回当前打开次数和连接配置。
func (f *fakeMailboxFactory) snapshot() (int, []MailboxConfig) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.opens, append([]MailboxConfig(nil), f.configs...)
}

// fakeMonitoredMailbox 提供可控的 IMAP 查询和等待行为。
type fakeMonitoredMailbox struct {
	mu          sync.Mutex
	uidValidity uint32
	messages    []ReceivedMessage
	wake        chan struct{}
	closed      atomic.Int32
	searches    atomic.Int32
	waits       atomic.Int32
}

// newFakeMonitoredMailbox 创建测试邮箱。
func newFakeMonitoredMailbox(uidValidity uint32, messages ...ReceivedMessage) *fakeMonitoredMailbox {
	return &fakeMonitoredMailbox{
		uidValidity: uidValidity,
		messages:    append([]ReceivedMessage(nil), messages...),
		wake:        make(chan struct{}, 1),
	}
}

// Search 按公共查询条件返回 UID 升序消息。
func (m *fakeMonitoredMailbox) Search(_ context.Context, query SearchQuery) (SearchResult, error) {
	m.searches.Add(1)
	m.mu.Lock()
	defer m.mu.Unlock()
	result := SearchResult{
		Mailbox:     query.Mailbox,
		UIDValidity: m.uidValidity,
		Messages:    make([]ReceivedMessage, 0, len(m.messages)),
	}
	for _, message := range m.messages {
		if message.UID <= query.AfterUID {
			continue
		}
		result.Messages = append(result.Messages, message)
		if query.Limit > 0 && len(result.Messages) >= query.Limit {
			break
		}
	}
	return result, nil
}

// scanUIDs 返回满足游标条件的测试 UID 列表。
func (m *fakeMonitoredMailbox) scanUIDs(_ context.Context, query SearchQuery) (mailboxUIDScan, error) {
	m.searches.Add(1)
	m.mu.Lock()
	defer m.mu.Unlock()
	result := mailboxUIDScan{
		Mailbox:     query.Mailbox,
		UIDValidity: m.uidValidity,
		UIDs:        make([]uint32, 0, len(m.messages)),
	}
	for _, message := range m.messages {
		result.LatestUID = max(result.LatestUID, message.UID)
		if query.AfterUID == ^uint32(0) || message.UID <= query.AfterUID {
			continue
		}
		result.UIDs = append(result.UIDs, message.UID)
	}
	return result, nil
}

// fetchUIDs 返回测试请求中精确指定的邮件。
func (m *fakeMonitoredMailbox) fetchUIDs(
	_ context.Context,
	query SearchQuery,
	uids []uint32,
) (SearchResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	wanted := make(map[uint32]struct{}, len(uids))
	for _, uid := range uids {
		wanted[uid] = struct{}{}
	}
	result := SearchResult{
		Mailbox:     query.Mailbox,
		UIDValidity: m.uidValidity,
		Messages:    make([]ReceivedMessage, 0, len(uids)),
	}
	for _, message := range m.messages {
		if _, ok := wanted[message.UID]; ok {
			result.Messages = append(result.Messages, message)
		}
	}
	return result, nil
}

// wait 等待测试唤醒信号或上下文取消。
func (m *fakeMonitoredMailbox) wait(
	ctx context.Context,
	_ string,
	_ bool,
	_ time.Duration,
	_ time.Duration,
) error {
	m.waits.Add(1)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-m.wake:
		return nil
	}
}

// Close 标记测试邮箱已经关闭。
func (m *fakeMonitoredMailbox) Close(_ context.Context) error {
	m.closed.Add(1)
	return nil
}

// testAccountConfig 创建有效且延迟较短的测试账号配置。
func testAccountConfig(accountID string) AccountConfig {
	return AccountConfig{
		ID:             accountID,
		Endpoint:       Endpoint{Host: "imap.example.test", Port: 993, TLSMode: TLSModeImplicit},
		Auth:           PasswordAuth("mail@example.test", "secret"),
		Mailbox:        "INBOX",
		BatchSize:      10,
		ReplayHistory:  true,
		RetryDelay:     time.Millisecond,
		ConnectTimeout: time.Second,
		CommandTimeout: time.Second,
		Reconnect: ReconnectPolicy{
			InitialDelay:   time.Millisecond,
			MaxDelay:       5 * time.Millisecond,
			Multiplier:     2,
			JitterFraction: 0,
		},
	}
}

// waitForCondition 等待异步 Hub 达到断言状态。
func waitForCondition(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("condition was not satisfied before timeout")
}

// TestHubProcessesMessagesInUIDOrder 验证提交、重试和跳过的游标语义。
func TestHubProcessesMessagesInUIDOrder(t *testing.T) {
	mailbox := newFakeMonitoredMailbox(7,
		ReceivedMessage{UID: 1, MessageID: "first"},
		ReceivedMessage{UID: 2, MessageID: "retry"},
		ReceivedMessage{UID: 3, MessageID: "skip"},
	)
	factory := &fakeMailboxFactory{openFunc: func(MailboxConfig) (monitoredMailbox, error) {
		return mailbox, nil
	}}
	var retryAttempts atomic.Int32
	var orderMu sync.Mutex
	processedUIDs := make([]uint32, 0, 4)
	handler := MessageHandlerFunc(func(_ context.Context, message ReceivedMessage) ProcessResult {
		orderMu.Lock()
		processedUIDs = append(processedUIDs, message.UID)
		orderMu.Unlock()
		switch message.UID {
		case 2:
			if retryAttempts.Add(1) == 1 {
				return RetryMessage(errors.New("temporary business failure"))
			}
			return CommitMessage()
		case 3:
			return SkipMessage(errors.New("unsupported message"))
		default:
			return CommitMessage()
		}
	})
	hub, err := newHub(HubConfig{Handler: handler, CursorStore: NewMemoryCursorStore()}, factory)
	if err != nil {
		t.Fatalf("new hub: %v", err)
	}
	if err := hub.Register(testAccountConfig("account-a")); err != nil {
		t.Fatalf("register account: %v", err)
	}
	if err := hub.Online(context.Background(), "account-a"); err != nil {
		t.Fatalf("online account: %v", err)
	}
	waitForCondition(t, func() bool {
		status, ok := hub.Status("account-a")
		return ok && status.Cursor.LastUID == 3
	})
	status, ok := hub.Status("account-a")
	if !ok {
		t.Fatal("account status not found")
	}
	if status.Committed != 2 || status.Skipped != 1 || status.Retried != 1 {
		t.Fatalf("unexpected counters: %+v", status)
	}
	orderMu.Lock()
	gotUIDs := append([]uint32(nil), processedUIDs...)
	orderMu.Unlock()
	wantUIDs := []uint32{1, 2, 2, 3}
	if len(gotUIDs) != len(wantUIDs) {
		t.Fatalf("processed UID count = %d, want %d: %v", len(gotUIDs), len(wantUIDs), gotUIDs)
	}
	for index := range wantUIDs {
		if gotUIDs[index] != wantUIDs[index] {
			t.Fatalf("processed UIDs = %v, want %v", gotUIDs, wantUIDs)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := hub.Close(ctx); err != nil {
		t.Fatalf("close hub: %v", err)
	}
	if mailbox.closed.Load() != 1 {
		t.Fatalf("mailbox close count = %d, want 1", mailbox.closed.Load())
	}
}

// TestHubStartsAfterLatestMessageByDefault 验证首次上线默认不会误处理邮箱历史邮件。
func TestHubStartsAfterLatestMessageByDefault(t *testing.T) {
	mailbox := newFakeMonitoredMailbox(3,
		ReceivedMessage{UID: 8, MessageID: "existing-8"},
		ReceivedMessage{UID: 9, MessageID: "existing-9"},
	)
	factory := &fakeMailboxFactory{openFunc: func(MailboxConfig) (monitoredMailbox, error) {
		return mailbox, nil
	}}
	processed := make(chan uint32, 1)
	hub, err := newHub(HubConfig{
		Handler: MessageHandlerFunc(func(_ context.Context, message ReceivedMessage) ProcessResult {
			processed <- message.UID
			return CommitMessage()
		}),
		CursorStore: NewMemoryCursorStore(),
	}, factory)
	if err != nil {
		t.Fatalf("new hub: %v", err)
	}
	config := testAccountConfig("account-latest")
	config.ReplayHistory = false
	if err := hub.Register(config); err != nil {
		t.Fatalf("register account: %v", err)
	}
	if err := hub.Online(context.Background(), config.ID); err != nil {
		t.Fatalf("online account: %v", err)
	}
	waitForCondition(t, func() bool {
		status, ok := hub.Status(config.ID)
		return ok && status.Cursor.LastUID == 9 && mailbox.waits.Load() > 0
	})
	select {
	case uid := <-processed:
		t.Fatalf("processed historical UID %d", uid)
	default:
	}
	mailbox.mu.Lock()
	mailbox.messages = append(mailbox.messages, ReceivedMessage{UID: 10, MessageID: "new-10"})
	mailbox.mu.Unlock()
	mailbox.wake <- struct{}{}
	select {
	case uid := <-processed:
		if uid != 10 {
			t.Fatalf("processed UID = %d, want 10", uid)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for new message")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := hub.Close(ctx); err != nil {
		t.Fatalf("close hub: %v", err)
	}
}

// TestHubScansBacklogOncePerCycle 验证历史积压只扫描一次并按 BatchSize 分批抓取。
func TestHubScansBacklogOncePerCycle(t *testing.T) {
	messages := make([]ReceivedMessage, 25)
	for index := range messages {
		messages[index] = ReceivedMessage{UID: uint32(index + 1)}
	}
	mailbox := newFakeMonitoredMailbox(1, messages...)
	hub, err := newHub(HubConfig{
		Handler: MessageHandlerFunc(func(context.Context, ReceivedMessage) ProcessResult { return CommitMessage() }),
	}, &fakeMailboxFactory{openFunc: func(MailboxConfig) (monitoredMailbox, error) {
		return mailbox, nil
	}})
	if err != nil {
		t.Fatalf("new hub: %v", err)
	}
	config := testAccountConfig("account-backlog")
	config.BatchSize = 10
	if err := hub.Register(config); err != nil {
		t.Fatalf("register account: %v", err)
	}
	if err := hub.Online(context.Background(), config.ID); err != nil {
		t.Fatalf("online account: %v", err)
	}
	waitForCondition(t, func() bool {
		status, ok := hub.Status(config.ID)
		return ok && status.Cursor.LastUID == 25 && mailbox.waits.Load() > 0
	})
	if searches := mailbox.searches.Load(); searches != 2 {
		t.Fatalf("UID scan count = %d, want 2", searches)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := hub.Close(ctx); err != nil {
		t.Fatalf("close hub: %v", err)
	}
}

// TestHubResetsCursorWhenUIDValidityChanges 验证邮箱 UID 命名空间变化后从新游标重新消费。
func TestHubResetsCursorWhenUIDValidityChanges(t *testing.T) {
	store := NewMemoryCursorStore()
	key := CursorKey{AccountID: "account-reset", Mailbox: "INBOX"}
	if err := store.Save(context.Background(), Cursor{Key: key, UIDValidity: 10, LastUID: 100}); err != nil {
		t.Fatalf("seed cursor: %v", err)
	}
	mailbox := newFakeMonitoredMailbox(20, ReceivedMessage{UID: 1, MessageID: "new-namespace"})
	factory := &fakeMailboxFactory{openFunc: func(MailboxConfig) (monitoredMailbox, error) {
		return mailbox, nil
	}}
	hub, err := newHub(HubConfig{
		Handler:     MessageHandlerFunc(func(context.Context, ReceivedMessage) ProcessResult { return CommitMessage() }),
		CursorStore: store,
	}, factory)
	if err != nil {
		t.Fatalf("new hub: %v", err)
	}
	if err := hub.Register(testAccountConfig("account-reset")); err != nil {
		t.Fatalf("register account: %v", err)
	}
	if err := hub.Online(context.Background(), "account-reset"); err != nil {
		t.Fatalf("online account: %v", err)
	}
	waitForCondition(t, func() bool {
		cursor, found, loadErr := store.Load(context.Background(), key)
		return loadErr == nil && found && cursor.UIDValidity == 20 && cursor.LastUID == 1
	})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := hub.Close(ctx); err != nil {
		t.Fatalf("close hub: %v", err)
	}
	if mailbox.searches.Load() < 2 {
		t.Fatalf("search count = %d, want at least 2", mailbox.searches.Load())
	}
}

// TestHubUpdateRestartsOnlineAccount 验证在线账号更新配置后只重启一次会话。
func TestHubUpdateRestartsOnlineAccount(t *testing.T) {
	factory := &fakeMailboxFactory{openFunc: func(MailboxConfig) (monitoredMailbox, error) {
		return newFakeMonitoredMailbox(1), nil
	}}
	hub, err := newHub(HubConfig{
		Handler: MessageHandlerFunc(func(context.Context, ReceivedMessage) ProcessResult { return CommitMessage() }),
	}, factory)
	if err != nil {
		t.Fatalf("new hub: %v", err)
	}
	config := testAccountConfig("account-update")
	if err := hub.Register(config); err != nil {
		t.Fatalf("register account: %v", err)
	}
	if err := hub.Online(context.Background(), config.ID); err != nil {
		t.Fatalf("online account: %v", err)
	}
	waitForCondition(t, func() bool {
		opens, _ := factory.snapshot()
		return opens == 1
	})
	config.Mailbox = "Archive"
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := hub.Update(ctx, config); err != nil {
		t.Fatalf("update account: %v", err)
	}
	waitForCondition(t, func() bool {
		opens, configs := factory.snapshot()
		return opens == 2 && configs[1].Mailbox == "Archive"
	})
	status, ok := hub.Status(config.ID)
	if !ok || status.Generation != 2 || !status.DesiredOnline {
		t.Fatalf("unexpected updated status: %+v, found=%v", status, ok)
	}
	if err := hub.Close(ctx); err != nil {
		t.Fatalf("close hub: %v", err)
	}
}

// TestHubPermanentOpenErrorStopsSupervisor 验证永久认证错误不会无限重连。
func TestHubPermanentOpenErrorStopsSupervisor(t *testing.T) {
	authErr := wrapError("authenticate mailbox", ErrorKindAuthentication, false, errors.New("invalid credential"))
	factory := &fakeMailboxFactory{openFunc: func(MailboxConfig) (monitoredMailbox, error) {
		return nil, authErr
	}}
	hub, err := newHub(HubConfig{
		Handler: MessageHandlerFunc(func(context.Context, ReceivedMessage) ProcessResult { return CommitMessage() }),
	}, factory)
	if err != nil {
		t.Fatalf("new hub: %v", err)
	}
	if err := hub.Register(testAccountConfig("account-fault")); err != nil {
		t.Fatalf("register account: %v", err)
	}
	if err := hub.Online(context.Background(), "account-fault"); err != nil {
		t.Fatalf("online account: %v", err)
	}
	waitForCondition(t, func() bool {
		status, ok := hub.Status("account-fault")
		return ok && status.State == AccountStateFault && !status.DesiredOnline
	})
	opens, _ := factory.snapshot()
	if opens != 1 {
		t.Fatalf("open count = %d, want 1", opens)
	}
	if err := hub.Offline(context.Background(), "account-fault"); err != nil {
		t.Fatalf("offline faulted account: %v", err)
	}
	status, _ := hub.Status("account-fault")
	if status.State != AccountStateOffline {
		t.Fatalf("faulted account state after offline = %s, want offline", status.State)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := hub.Close(ctx); err != nil {
		t.Fatalf("close hub: %v", err)
	}
}

// TestHubReconnectsTemporaryOpenError 验证临时连接错误经过退避后自动恢复。
func TestHubReconnectsTemporaryOpenError(t *testing.T) {
	temporaryErr := wrapError("connect mailbox", ErrorKindConnection, true, errors.New("network unavailable"))
	mailbox := newFakeMonitoredMailbox(1)
	factory := &fakeMailboxFactory{}
	factory.openFunc = func(MailboxConfig) (monitoredMailbox, error) {
		opens, _ := factory.snapshot()
		if opens == 1 {
			return nil, temporaryErr
		}
		return mailbox, nil
	}
	hub, err := newHub(HubConfig{
		Handler: MessageHandlerFunc(func(context.Context, ReceivedMessage) ProcessResult { return CommitMessage() }),
	}, factory)
	if err != nil {
		t.Fatalf("new hub: %v", err)
	}
	config := testAccountConfig("account-reconnect")
	if err := hub.Register(config); err != nil {
		t.Fatalf("register account: %v", err)
	}
	if err := hub.Online(context.Background(), config.ID); err != nil {
		t.Fatalf("online account: %v", err)
	}
	waitForCondition(t, func() bool {
		status, ok := hub.Status(config.ID)
		return ok && status.State == AccountStateOnline && status.Reconnects == 1
	})
	opens, _ := factory.snapshot()
	if opens != 2 {
		t.Fatalf("open count = %d, want 2", opens)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := hub.Close(ctx); err != nil {
		t.Fatalf("close hub: %v", err)
	}
}

// TestHubHandlerPanicKeepsCursor 验证业务 panic 被转成重试且不会推进游标。
func TestHubHandlerPanicKeepsCursor(t *testing.T) {
	mailbox := newFakeMonitoredMailbox(1, ReceivedMessage{UID: 9, MessageID: "panic"})
	factory := &fakeMailboxFactory{openFunc: func(MailboxConfig) (monitoredMailbox, error) {
		return mailbox, nil
	}}
	hub, err := newHub(HubConfig{
		Handler: MessageHandlerFunc(func(context.Context, ReceivedMessage) ProcessResult {
			panic("handler failed")
		}),
	}, factory)
	if err != nil {
		t.Fatalf("new hub: %v", err)
	}
	config := testAccountConfig("account-panic")
	config.RetryDelay = 10 * time.Millisecond
	if err := hub.Register(config); err != nil {
		t.Fatalf("register account: %v", err)
	}
	if err := hub.Online(context.Background(), config.ID); err != nil {
		t.Fatalf("online account: %v", err)
	}
	waitForCondition(t, func() bool {
		status, ok := hub.Status(config.ID)
		return ok && status.Retried > 0
	})
	status, _ := hub.Status(config.ID)
	if status.Cursor.LastUID != 0 {
		t.Fatalf("cursor advanced to %d after handler panic", status.Cursor.LastUID)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := hub.Close(ctx); err != nil {
		t.Fatalf("close hub: %v", err)
	}
}

// TestHubListIsStable 验证账号快照按账号标识稳定排序。
func TestHubListIsStable(t *testing.T) {
	hub, err := newHub(HubConfig{
		Handler: MessageHandlerFunc(func(context.Context, ReceivedMessage) ProcessResult { return CommitMessage() }),
	}, &fakeMailboxFactory{openFunc: func(MailboxConfig) (monitoredMailbox, error) {
		return newFakeMonitoredMailbox(1), nil
	}})
	if err != nil {
		t.Fatalf("new hub: %v", err)
	}
	for _, accountID := range []string{"c", "a", "b"} {
		if err := hub.Register(testAccountConfig(accountID)); err != nil {
			t.Fatalf("register %s: %v", accountID, err)
		}
	}
	statuses := hub.List()
	if len(statuses) != 3 || statuses[0].AccountID != "a" || statuses[1].AccountID != "b" || statuses[2].AccountID != "c" {
		t.Fatalf("unexpected account order: %+v", statuses)
	}
	if err := hub.Close(context.Background()); err != nil {
		t.Fatalf("close hub: %v", err)
	}
}

// TestHubRemoveKeepsExternalCursor 验证移除账号不会隐式删除业务游标。
func TestHubRemoveKeepsExternalCursor(t *testing.T) {
	store := NewMemoryCursorStore()
	key := CursorKey{AccountID: "remove", Mailbox: "INBOX"}
	if err := store.Save(context.Background(), Cursor{Key: key, UIDValidity: 1, LastUID: 8}); err != nil {
		t.Fatalf("seed cursor: %v", err)
	}
	hub, err := newHub(HubConfig{
		Handler:     MessageHandlerFunc(func(context.Context, ReceivedMessage) ProcessResult { return CommitMessage() }),
		CursorStore: store,
	}, &fakeMailboxFactory{openFunc: func(MailboxConfig) (monitoredMailbox, error) {
		return newFakeMonitoredMailbox(1), nil
	}})
	if err != nil {
		t.Fatalf("new hub: %v", err)
	}
	if err := hub.Register(testAccountConfig("remove")); err != nil {
		t.Fatalf("register account: %v", err)
	}
	if err := hub.Remove(context.Background(), "remove"); err != nil {
		t.Fatalf("remove account: %v", err)
	}
	if _, found := hub.Status("remove"); found {
		t.Fatal("removed account remained registered")
	}
	cursor, found, err := store.Load(context.Background(), key)
	if err != nil || !found || cursor.LastUID != 8 {
		t.Fatalf("cursor after remove = %+v, found=%v, err=%v", cursor, found, err)
	}
	if err := hub.Close(context.Background()); err != nil {
		t.Fatalf("close hub: %v", err)
	}
}

// TestHubEventBufferNeverBlocks 验证观测消费者停滞时不会阻塞 Hub 运行。
func TestHubEventBufferNeverBlocks(t *testing.T) {
	hub, err := newHub(HubConfig{
		Handler:     MessageHandlerFunc(func(context.Context, ReceivedMessage) ProcessResult { return CommitMessage() }),
		EventBuffer: 1,
	}, &fakeMailboxFactory{openFunc: func(MailboxConfig) (monitoredMailbox, error) {
		return newFakeMonitoredMailbox(1), nil
	}})
	if err != nil {
		t.Fatalf("new hub: %v", err)
	}
	for index := 0; index < 10; index++ {
		hub.emit(Event{Type: EventAccountError, AccountID: "account"})
	}
	if hub.DroppedEvents() != 9 {
		t.Fatalf("dropped events = %d, want 9", hub.DroppedEvents())
	}
	if err := hub.Close(context.Background()); err != nil {
		t.Fatalf("close hub: %v", err)
	}
}

// TestHubDroppedObservationsDoNotDropMessages 验证观测副本被覆盖不会影响邮件正文交付和游标提交。
func TestHubDroppedObservationsDoNotDropMessages(t *testing.T) {
	mailbox := newFakeMonitoredMailbox(12,
		ReceivedMessage{UID: 1, MessageID: "message-1"},
		ReceivedMessage{UID: 2, MessageID: "message-2"},
		ReceivedMessage{UID: 3, MessageID: "message-3"},
	)
	factory := &fakeMailboxFactory{openFunc: func(MailboxConfig) (monitoredMailbox, error) {
		return mailbox, nil
	}}
	var handled atomic.Int32
	hub, err := newHub(HubConfig{
		Handler: MessageHandlerFunc(func(context.Context, ReceivedMessage) ProcessResult {
			handled.Add(1)
			return CommitMessage()
		}),
		CursorStore: NewMemoryCursorStore(),
		EventBuffer: 1,
	}, factory)
	if err != nil {
		t.Fatalf("new hub: %v", err)
	}
	config := testAccountConfig("account-observation")
	if err = hub.Register(config); err != nil {
		t.Fatalf("register account: %v", err)
	}
	if err = hub.Online(context.Background(), config.ID); err != nil {
		t.Fatalf("online account: %v", err)
	}
	waitForCondition(t, func() bool {
		status, found := hub.Status(config.ID)
		return found && status.Cursor.LastUID == 3
	})
	if handled.Load() != 3 {
		t.Fatalf("handled messages = %d, want 3", handled.Load())
	}
	if hub.DroppedEvents() == 0 {
		t.Fatal("expected observation copies to be overwritten")
	}
	if err = hub.Close(context.Background()); err != nil {
		t.Fatalf("close hub: %v", err)
	}
}

// TestHubOnlineCloseRace 验证账号上线和 Hub 关闭并发时不会遗留会话。
func TestHubOnlineCloseRace(t *testing.T) {
	for index := 0; index < 100; index++ {
		factory := &fakeMailboxFactory{openFunc: func(MailboxConfig) (monitoredMailbox, error) {
			return newFakeMonitoredMailbox(1), nil
		}}
		hub, err := newHub(HubConfig{
			Handler: MessageHandlerFunc(func(context.Context, ReceivedMessage) ProcessResult { return CommitMessage() }),
		}, factory)
		if err != nil {
			t.Fatalf("new hub: %v", err)
		}
		if err := hub.Register(testAccountConfig("race")); err != nil {
			t.Fatalf("register account: %v", err)
		}
		start := make(chan struct{})
		onlineDone := make(chan error, 1)
		closeDone := make(chan error, 1)
		go func() {
			<-start
			onlineDone <- hub.Online(context.Background(), "race")
		}()
		go func() {
			<-start
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			closeDone <- hub.Close(ctx)
		}()
		close(start)
		onlineErr := <-onlineDone
		if onlineErr != nil && !errors.Is(onlineErr, ErrClosed) {
			t.Fatalf("online race error: %v", onlineErr)
		}
		if err := <-closeDone; err != nil {
			t.Fatalf("close race error: %v", err)
		}
		for range hub.Events() {
			// 清空关闭前已经进入缓冲区的生命周期事件。
		}
	}
}

// TestHubConcurrentAccountLifecycle 验证多账号并发上下线不会重复或遗漏会话。
func TestHubConcurrentAccountLifecycle(t *testing.T) {
	const accountCount = 200
	factory := &fakeMailboxFactory{openFunc: func(MailboxConfig) (monitoredMailbox, error) {
		return newFakeMonitoredMailbox(1), nil
	}}
	hub, err := newHub(HubConfig{
		Handler:     MessageHandlerFunc(func(context.Context, ReceivedMessage) ProcessResult { return CommitMessage() }),
		EventBuffer: accountCount * 4,
	}, factory)
	if err != nil {
		t.Fatalf("new hub: %v", err)
	}
	accountIDs := make([]string, accountCount)
	for index := range accountIDs {
		accountIDs[index] = fmt.Sprintf("account-%03d", index)
		if err := hub.Register(testAccountConfig(accountIDs[index])); err != nil {
			t.Fatalf("register account: %v", err)
		}
	}
	var onlineWait sync.WaitGroup
	for _, accountID := range accountIDs {
		onlineWait.Add(1)
		go func(id string) {
			defer onlineWait.Done()
			if onlineErr := hub.Online(context.Background(), id); onlineErr != nil {
				t.Errorf("online %s: %v", id, onlineErr)
			}
		}(accountID)
	}
	onlineWait.Wait()
	waitForCondition(t, func() bool {
		opens, _ := factory.snapshot()
		return opens == accountCount
	})
	var duplicateWait sync.WaitGroup
	for index := 0; index < 100; index++ {
		duplicateWait.Add(1)
		go func() {
			defer duplicateWait.Done()
			if onlineErr := hub.Online(context.Background(), accountIDs[0]); onlineErr != nil {
				t.Errorf("repeat online: %v", onlineErr)
			}
		}()
	}
	duplicateWait.Wait()
	opens, _ := factory.snapshot()
	if opens != accountCount {
		t.Fatalf("open count after repeated online = %d, want %d", opens, accountCount)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var offlineWait sync.WaitGroup
	for _, accountID := range accountIDs {
		offlineWait.Add(1)
		go func(id string) {
			defer offlineWait.Done()
			if offlineErr := hub.Offline(ctx, id); offlineErr != nil {
				t.Errorf("offline %s: %v", id, offlineErr)
			}
		}(accountID)
	}
	offlineWait.Wait()
	for _, status := range hub.List() {
		if status.State != AccountStateOffline || status.DesiredOnline {
			t.Fatalf("account did not stop: %+v", status)
		}
	}
	if err := hub.Close(ctx); err != nil {
		t.Fatalf("close hub: %v", err)
	}
}

// TestAccountConfigDefaultsCommandTimeout 验证 Hub 会话关闭使用有效的默认超时。
func TestAccountConfigDefaultsCommandTimeout(t *testing.T) {
	config := testAccountConfig("defaults")
	config.ConnectTimeout = 0
	config.CommandTimeout = 0
	normalized := config.normalized()
	if normalized.ConnectTimeout != defaultIMAPConnectTimeout {
		t.Fatalf("connect timeout = %v, want %v", normalized.ConnectTimeout, defaultIMAPConnectTimeout)
	}
	if normalized.CommandTimeout != defaultIMAPCommandTimeout {
		t.Fatalf("command timeout = %v, want %v", normalized.CommandTimeout, defaultIMAPCommandTimeout)
	}
}
