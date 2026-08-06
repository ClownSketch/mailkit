package mailkit

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"math/rand/v2"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultAccountBatchSize  = 50
	defaultEventBuffer       = 256
	defaultHandlerRetryDelay = 5 * time.Second
)

// AccountState 表示一个托管邮箱账号的运行状态。
type AccountState string

const (
	// AccountStateOffline 表示账号已注册但没有运行会话。
	AccountStateOffline AccountState = "offline"
	// AccountStateConnecting 表示账号正在建立和认证连接。
	AccountStateConnecting AccountState = "connecting"
	// AccountStateOnline 表示账号正在接收邮件。
	AccountStateOnline AccountState = "online"
	// AccountStateReconnecting 表示账号正在恢复临时故障。
	AccountStateReconnecting AccountState = "reconnecting"
	// AccountStateStopping 表示账号正在停止当前会话。
	AccountStateStopping AccountState = "stopping"
	// AccountStateFault 表示账号遇到不可直接重试的配置、认证或协议错误。
	AccountStateFault AccountState = "fault"
)

// ProcessAction 表示业务处理一封邮件后的游标决策。
type ProcessAction string

const (
	// ProcessCommit 表示处理成功并允许推进游标。
	ProcessCommit ProcessAction = "commit"
	// ProcessRetry 表示本次未完成，必须保留游标并再次投递。
	ProcessRetry ProcessAction = "retry"
	// ProcessSkip 表示邮件永久不可处理，但允许推进游标。
	ProcessSkip ProcessAction = "skip"
)

// ProcessResult 保存业务处理结果。
type ProcessResult struct {
	Action ProcessAction // Action 决定当前邮件是否推进游标。
	Err    error         // Err 保存业务失败或跳过原因。
}

// CommitMessage 返回成功处理结果。
func CommitMessage() ProcessResult {
	return ProcessResult{Action: ProcessCommit}
}

// RetryMessage 返回稍后重试结果。
func RetryMessage(err error) ProcessResult {
	return ProcessResult{Action: ProcessRetry, Err: err}
}

// SkipMessage 返回永久跳过结果。
func SkipMessage(err error) ProcessResult {
	return ProcessResult{Action: ProcessSkip, Err: err}
}

// MessageHandler 处理 Hub 按 UID 顺序投递的邮件。
type MessageHandler interface {
	// Handle 处理一封邮件，并明确返回提交、重试或跳过决策。
	Handle(ctx context.Context, message ReceivedMessage) ProcessResult
}

// MessageHandlerFunc 将普通函数适配为 MessageHandler。
type MessageHandlerFunc func(ctx context.Context, message ReceivedMessage) ProcessResult

// Handle 调用邮件处理函数。
func (f MessageHandlerFunc) Handle(ctx context.Context, message ReceivedMessage) ProcessResult {
	return f(ctx, message)
}

// ReconnectPolicy 控制邮箱会话断开后的指数退避。
type ReconnectPolicy struct {
	InitialDelay   time.Duration // InitialDelay 是第一次重连等待时间。
	MaxDelay       time.Duration // MaxDelay 是重连等待上限。
	Multiplier     float64       // Multiplier 是每次失败后的退避倍数。
	JitterFraction float64       // JitterFraction 是用于错开多账号重连的抖动比例。
}

// normalized 返回补齐默认值后的重连策略。
func (p ReconnectPolicy) normalized() ReconnectPolicy {
	result := p
	if result.InitialDelay == 0 {
		result.InitialDelay = time.Second
	}
	if result.MaxDelay == 0 {
		result.MaxDelay = time.Minute
	}
	if result.Multiplier == 0 {
		result.Multiplier = 2
	}
	if result.JitterFraction == 0 {
		result.JitterFraction = 0.2
	}
	return result
}

// Validate 检查重连策略是否有效。
func (p ReconnectPolicy) Validate() error {
	if p.InitialDelay < 0 || p.MaxDelay < 0 || p.Multiplier < 1 {
		return fmt.Errorf("%w: invalid reconnect policy", ErrInvalidConfig)
	}
	if p.JitterFraction < 0 || p.JitterFraction > 1 {
		return fmt.Errorf("%w: reconnect jitter must be between 0 and 1", ErrInvalidConfig)
	}
	if p.MaxDelay > 0 && p.InitialDelay > p.MaxDelay {
		return fmt.Errorf("%w: reconnect initial delay exceeds max delay", ErrInvalidConfig)
	}
	return nil
}

// AccountConfig 描述 Hub 托管的一个邮箱账号。
type AccountConfig struct {
	ID                string          // ID 是应用定义的稳定账号标识。
	Endpoint          Endpoint        // Endpoint 是 IMAP 服务地址。
	Auth              Auth            // Auth 是 IMAP 认证信息。
	TLSConfig         *tls.Config     // TLSConfig 是可选的自定义 TLS 配置。
	DialContext       DialContextFunc // DialContext 是可选的自定义网络拨号函数。
	Mailbox           string          // Mailbox 是接收目录，空值使用 INBOX。
	Query             SearchQuery     // Query 是每轮接收都要应用的通用过滤条件。
	PreferIMAPIdle    bool            // PreferIMAPIdle 表示优先使用 IMAP IDLE。
	PollInterval      time.Duration   // PollInterval 是 IDLE 不可用或关闭时的轮询周期。
	IdleRefresh       time.Duration   // IdleRefresh 是主动重启 IDLE 命令的周期。
	ConnectTimeout    time.Duration   // ConnectTimeout 是 IMAP 建连超时。
	CommandTimeout    time.Duration   // CommandTimeout 是单次 IMAP 命令超时。
	BatchSize         int             // BatchSize 是每轮按 UID 获取的最大邮件数。
	ReplayHistory     bool            // ReplayHistory 表示首次上线或 UIDValidity 变化后回放已有邮件。
	RetryDelay        time.Duration   // RetryDelay 是业务要求重试同一封邮件前的等待时间。
	Reconnect         ReconnectPolicy // Reconnect 控制断线恢复退避。
	AllowInsecureAuth bool            // AllowInsecureAuth 允许在明文链路发送认证信息。
}

// NewAccountConfig 使用服务商配置创建邮箱账号。
func NewAccountConfig(id string, provider ProviderProfile, auth Auth) AccountConfig {
	return AccountConfig{
		ID:             strings.TrimSpace(id),
		Endpoint:       provider.IMAP,
		Auth:           auth,
		Mailbox:        defaultMailboxName,
		PreferIMAPIdle: provider.PreferIMAPIdle,
	}
}

// normalized 返回补齐默认值并复制可变字段后的账号配置。
func (c AccountConfig) normalized() AccountConfig {
	result := c
	result.ID = strings.TrimSpace(result.ID)
	if strings.TrimSpace(result.Mailbox) == "" {
		result.Mailbox = defaultMailboxName
	}
	if result.PollInterval == 0 {
		result.PollInterval = defaultPollInterval
	}
	if result.IdleRefresh == 0 {
		result.IdleRefresh = defaultIdleRefresh
	}
	if result.BatchSize == 0 {
		result.BatchSize = defaultAccountBatchSize
	}
	if result.RetryDelay == 0 {
		result.RetryDelay = defaultHandlerRetryDelay
	}
	if result.ConnectTimeout == 0 {
		result.ConnectTimeout = defaultIMAPConnectTimeout
	}
	if result.CommandTimeout == 0 {
		result.CommandTimeout = defaultIMAPCommandTimeout
	}
	result.Reconnect = result.Reconnect.normalized()
	result.Query = result.Query.normalized()
	result.Query.Mailbox = result.Mailbox
	if result.TLSConfig != nil {
		result.TLSConfig = result.TLSConfig.Clone()
	}
	return result
}

// Validate 检查托管邮箱账号配置是否完整。
func (c AccountConfig) Validate() error {
	normalized := c.normalized()
	mailboxConfig := normalized.mailboxConfig()
	if err := mailboxConfig.Validate(); err != nil {
		return err
	}
	if normalized.BatchSize < 0 || normalized.RetryDelay < 0 || normalized.PollInterval < 0 || normalized.IdleRefresh < 0 {
		return fmt.Errorf("%w: account limits cannot be negative", ErrInvalidConfig)
	}
	if err := normalized.Query.Validate(); err != nil {
		return err
	}
	return normalized.Reconnect.Validate()
}

// mailboxConfig 构建单邮箱连接配置。
func (c AccountConfig) mailboxConfig() MailboxConfig {
	return MailboxConfig{
		AccountID:         c.ID,
		Endpoint:          c.Endpoint,
		Auth:              c.Auth,
		TLSConfig:         c.TLSConfig,
		DialContext:       c.DialContext,
		Mailbox:           c.Mailbox,
		ConnectTimeout:    c.ConnectTimeout,
		CommandTimeout:    c.CommandTimeout,
		AllowInsecureAuth: c.AllowInsecureAuth,
	}
}

// EventType 表示 Hub 运行事件类型。
type EventType string

const (
	// EventStateChanged 表示账号运行状态变化。
	EventStateChanged EventType = "state_changed"
	// EventMessageCommitted 表示邮件处理成功并已推进游标。
	EventMessageCommitted EventType = "message_committed"
	// EventMessageRetried 表示邮件业务处理要求重试。
	EventMessageRetried EventType = "message_retried"
	// EventMessageSkipped 表示邮件被永久跳过并已推进游标。
	EventMessageSkipped EventType = "message_skipped"
	// EventAccountError 表示账号会话或游标操作失败。
	EventAccountError EventType = "account_error"
)

// Event 保存 Hub 生命周期和邮件处理事件。
type Event struct {
	Type       EventType    // Type 是事件类型。
	AccountID  string       // AccountID 是邮箱账号标识。
	State      AccountState // State 是事件发生时的账号状态。
	UID        uint32       // UID 是相关邮件 UID。
	MessageID  string       // MessageID 是相关邮件头标识。
	Err        error        // Err 是相关错误或跳过原因。
	OccurredAt time.Time    // OccurredAt 是事件发生时间。
}

// AccountStatus 是托管邮箱账号的线程安全运行快照。
type AccountStatus struct {
	AccountID       string       // AccountID 是邮箱账号标识。
	State           AccountState // State 是当前运行状态。
	Generation      uint64       // Generation 是当前会话代次。
	DesiredOnline   bool         // DesiredOnline 表示调用方是否要求账号在线。
	LastStateAt     time.Time    // LastStateAt 是最近状态变化时间。
	LastConnectedAt time.Time    // LastConnectedAt 是最近连接成功时间。
	LastMessageAt   time.Time    // LastMessageAt 是最近完成业务处理时间。
	LastError       string       // LastError 是最近错误文本，成功后会清空。
	Committed       uint64       // Committed 是成功处理数量。
	Skipped         uint64       // Skipped 是永久跳过数量。
	Retried         uint64       // Retried 是业务重试数量。
	Reconnects      uint64       // Reconnects 是断线重连次数。
	Cursor          Cursor       // Cursor 是最近已提交的处理进度。
}

// HubConfig 描述多账号 Hub 的公共依赖和事件缓冲。
type HubConfig struct {
	Handler     MessageHandler // Handler 处理按账号和 UID 排序的邮件。
	CursorStore CursorStore    // CursorStore 保存已经提交的邮件进度。
	EventBuffer int            // EventBuffer 是运行观测副本的通道容量，不参与邮件交付。
}

// mailboxUIDScan 保存一次轻量 UID 扫描结果。
type mailboxUIDScan struct {
	Mailbox     string   // Mailbox 是扫描的邮箱目录。
	UIDValidity uint32   // UIDValidity 标识当前 UID 命名空间。
	LatestUID   uint32   // LatestUID 是扫描时邮箱已经分配的最大 UID。
	UIDs        []uint32 // UIDs 是满足查询条件的升序 UID 列表。
}

// monitoredMailbox 是 Hub 需要的单邮箱内部能力。
type monitoredMailbox interface {
	Mailbox
	scanUIDs(ctx context.Context, query SearchQuery) (mailboxUIDScan, error)
	fetchUIDs(ctx context.Context, query SearchQuery, uids []uint32) (SearchResult, error)
	wait(ctx context.Context, mailbox string, preferIdle bool, pollInterval, idleRefresh time.Duration) error
}

// mailboxFactory 为账号会话创建独立邮箱客户端。
type mailboxFactory interface {
	Open(ctx context.Context, config MailboxConfig) (monitoredMailbox, error)
}

// defaultMailboxFactory 创建默认 IMAP 邮箱客户端。
type defaultMailboxFactory struct{}

// Open 创建默认 IMAP 邮箱客户端。
func (defaultMailboxFactory) Open(ctx context.Context, config MailboxConfig) (monitoredMailbox, error) {
	mailbox, err := OpenMailbox(ctx, config)
	if err != nil {
		return nil, err
	}
	monitored, ok := mailbox.(monitoredMailbox)
	if !ok {
		_ = mailbox.Close(context.Background())
		return nil, errors.New("mailkit: mailbox does not support monitoring")
	}
	return monitored, nil
}

// managedAccount 保存一个托管账号的可变运行状态。
type managedAccount struct {
	mu     sync.Mutex
	config AccountConfig
	status AccountStatus
	cancel context.CancelFunc
	done   chan struct{}
}

// Hub 动态管理多个邮箱账号的上线、下线和邮件投递。
type Hub struct {
	mu            sync.RWMutex
	accounts      map[string]*managedAccount
	handler       MessageHandler
	cursorStore   CursorStore
	factory       mailboxFactory
	events        chan Event
	done          chan struct{}
	closeDone     chan struct{}
	closeOnce     sync.Once
	closed        bool
	droppedEvents atomic.Uint64
}

// NewHub 创建多邮箱账号 Hub。
// @param config HubConfig Hub 运行配置
// @return *Hub 多账号 Hub
// @return error 创建失败信息
func NewHub(config HubConfig) (*Hub, error) {
	return newHub(config, defaultMailboxFactory{})
}

// newHub 使用指定邮箱工厂创建 Hub，便于生命周期测试替换协议层。
func newHub(config HubConfig, factory mailboxFactory) (*Hub, error) {
	if config.Handler == nil {
		return nil, wrapError("create hub", ErrorKindConfig, false, fmt.Errorf("%w: message handler is required", ErrInvalidConfig))
	}
	if config.CursorStore == nil {
		config.CursorStore = NewMemoryCursorStore()
	}
	if config.EventBuffer == 0 {
		config.EventBuffer = defaultEventBuffer
	}
	if config.EventBuffer < 1 {
		return nil, wrapError("create hub", ErrorKindConfig, false, fmt.Errorf("%w: event buffer must be positive", ErrInvalidConfig))
	}
	return &Hub{
		accounts:    make(map[string]*managedAccount),
		handler:     config.Handler,
		cursorStore: config.CursorStore,
		factory:     factory,
		events:      make(chan Event, config.EventBuffer),
		done:        make(chan struct{}),
		closeDone:   make(chan struct{}),
	}, nil
}

// Register 注册邮箱账号，但不自动建立连接。
func (h *Hub) Register(config AccountConfig) error {
	normalized := config.normalized()
	if err := normalized.Validate(); err != nil {
		return wrapError("register account", ErrorKindConfig, false, err)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return ErrClosed
	}
	if _, exists := h.accounts[normalized.ID]; exists {
		return ErrAccountExists
	}
	now := time.Now()
	h.accounts[normalized.ID] = &managedAccount{
		config: normalized,
		status: AccountStatus{
			AccountID:   normalized.ID,
			State:       AccountStateOffline,
			LastStateAt: now,
		},
	}
	return nil
}

// Online 启动指定账号的独立接收会话。
func (h *Hub) Online(ctx context.Context, accountID string) error {
	for {
		// 持有 Hub 读锁直到会话登记完成，防止 Close 漏掉刚启动的账号。
		h.mu.RLock()
		if h.closed {
			h.mu.RUnlock()
			return ErrClosed
		}
		account, exists := h.accounts[accountID]
		if !exists {
			h.mu.RUnlock()
			return ErrAccountNotFound
		}
		account.mu.Lock()
		if account.status.State == AccountStateStopping {
			done := account.done
			account.mu.Unlock()
			h.mu.RUnlock()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-done:
				continue
			}
		}
		if account.status.DesiredOnline {
			account.mu.Unlock()
			h.mu.RUnlock()
			return nil
		}
		account.status.DesiredOnline = true
		account.status.Generation++
		account.status.State = AccountStateConnecting
		account.status.LastStateAt = time.Now()
		generation := account.status.Generation
		runCtx, cancel := context.WithCancel(context.Background())
		account.cancel = cancel
		account.done = make(chan struct{})
		done := account.done
		config := account.config
		account.mu.Unlock()
		h.mu.RUnlock()
		h.emit(Event{Type: EventStateChanged, AccountID: accountID, State: AccountStateConnecting})
		go h.runAccount(runCtx, account, config, generation, done)
		return nil
	}
}

// Offline 停止指定账号的接收会话并保留账号配置和游标。
func (h *Hub) Offline(ctx context.Context, accountID string) error {
	account, err := h.account(accountID)
	if err != nil {
		return err
	}
	done := h.stopAccount(account)
	if done == nil {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-done:
		return nil
	}
}

// Update 替换账号配置；在线账号通过受控下线和重新上线应用新配置。
func (h *Hub) Update(ctx context.Context, config AccountConfig) error {
	normalized := config.normalized()
	if err := normalized.Validate(); err != nil {
		return wrapError("update account", ErrorKindConfig, false, err)
	}
	account, err := h.account(normalized.ID)
	if err != nil {
		return err
	}
	account.mu.Lock()
	wasOnline := account.status.DesiredOnline
	account.mu.Unlock()
	if err := h.Offline(ctx, normalized.ID); err != nil {
		return err
	}
	account.mu.Lock()
	account.config = normalized
	account.mu.Unlock()
	if wasOnline {
		return h.Online(ctx, normalized.ID)
	}
	return nil
}

// Remove 停止并删除账号，但不删除外部 CursorStore 中的游标。
func (h *Hub) Remove(ctx context.Context, accountID string) error {
	account, err := h.account(accountID)
	if err != nil {
		return err
	}
	if err := h.Offline(ctx, accountID); err != nil {
		return err
	}
	h.mu.Lock()
	if current := h.accounts[accountID]; current == account {
		delete(h.accounts, accountID)
	}
	h.mu.Unlock()
	return nil
}

// Status 返回指定账号的运行快照。
func (h *Hub) Status(accountID string) (AccountStatus, bool) {
	h.mu.RLock()
	account, exists := h.accounts[accountID]
	h.mu.RUnlock()
	if !exists {
		return AccountStatus{}, false
	}
	account.mu.Lock()
	status := account.status
	account.mu.Unlock()
	return status, true
}

// List 返回所有账号的运行快照。
func (h *Hub) List() []AccountStatus {
	h.mu.RLock()
	accounts := make([]*managedAccount, 0, len(h.accounts))
	for _, account := range h.accounts {
		accounts = append(accounts, account)
	}
	h.mu.RUnlock()
	result := make([]AccountStatus, 0, len(accounts))
	for _, account := range accounts {
		account.mu.Lock()
		result = append(result, account.status)
		account.mu.Unlock()
	}
	sort.Slice(result, func(left, right int) bool {
		return result[left].AccountID < result[right].AccountID
	})
	return result
}

// Events 返回账号状态和处理结果的只读观测通道。
// @description 该通道不承载邮件正文，不参与 MessageHandler 调用和游标提交
// @return result <-chan Event 运行观测事件通道
func (h *Hub) Events() <-chan Event {
	return h.events
}

// DroppedEvents 返回消费者过慢时被覆盖的观测副本数量。
// @description 观测副本被覆盖不会影响邮件正文交付或游标推进
// @return result uint64 被覆盖的观测副本数量
func (h *Hub) DroppedEvents() uint64 {
	return h.droppedEvents.Load()
}

// Close 同时停止所有账号，并在完成后关闭事件通道。
func (h *Hub) Close(ctx context.Context) error {
	h.closeOnce.Do(func() {
		h.mu.Lock()
		h.closed = true
		close(h.done)
		accounts := make([]*managedAccount, 0, len(h.accounts))
		for _, account := range h.accounts {
			accounts = append(accounts, account)
		}
		h.mu.Unlock()
		waiters := make([]<-chan struct{}, 0, len(accounts))
		for _, account := range accounts {
			if done := h.stopAccount(account); done != nil {
				waiters = append(waiters, done)
			}
		}
		go func() {
			for _, done := range waiters {
				<-done
			}
			close(h.events)
			close(h.closeDone)
		}()
	})
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-h.closeDone:
		return nil
	}
}

// account 查询指定托管账号。
func (h *Hub) account(accountID string) (*managedAccount, error) {
	h.mu.RLock()
	account, exists := h.accounts[accountID]
	closed := h.closed
	h.mu.RUnlock()
	if closed {
		return nil, ErrClosed
	}
	if !exists {
		return nil, ErrAccountNotFound
	}
	return account, nil
}

// stopAccount 取消账号会话并返回会话结束信号。
func (h *Hub) stopAccount(account *managedAccount) <-chan struct{} {
	account.mu.Lock()
	if !account.status.DesiredOnline && account.cancel == nil {
		stateChanged := account.status.State != AccountStateOffline
		account.status.State = AccountStateOffline
		account.status.LastStateAt = time.Now()
		accountID := account.status.AccountID
		account.mu.Unlock()
		if stateChanged {
			h.emit(Event{Type: EventStateChanged, AccountID: accountID, State: AccountStateOffline})
		}
		return nil
	}
	account.status.DesiredOnline = false
	if account.status.State != AccountStateStopping {
		account.status.State = AccountStateStopping
		account.status.LastStateAt = time.Now()
	}
	cancel := account.cancel
	done := account.done
	accountID := account.status.AccountID
	account.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	h.emit(Event{Type: EventStateChanged, AccountID: accountID, State: AccountStateStopping})
	return done
}

// runAccount 维护一个账号的连接、消费和重连循环。
func (h *Hub) runAccount(
	ctx context.Context,
	account *managedAccount,
	config AccountConfig,
	generation uint64,
	done chan struct{},
) {
	defer func() {
		account.mu.Lock()
		state := account.status.State
		if account.status.Generation == generation {
			if state != AccountStateFault {
				account.status.State = AccountStateOffline
			}
			account.status.DesiredOnline = false
			account.status.LastStateAt = time.Now()
			account.cancel = nil
		}
		finalState := account.status.State
		account.mu.Unlock()
		if finalState == AccountStateOffline {
			h.emit(Event{Type: EventStateChanged, AccountID: config.ID, State: AccountStateOffline})
		}
		// 最终事件发布完成后再通知等待方，避免旧会话事件与 Hub 关闭并发。
		close(done)
	}()
	delay := config.Reconnect.InitialDelay
	for {
		if ctx.Err() != nil {
			return
		}
		mailbox, err := h.factory.Open(ctx, config.mailboxConfig())
		if err != nil {
			h.recordAccountError(account, config.ID, err)
			if !shouldReconnect(err) {
				h.setAccountState(account, config.ID, AccountStateFault, err)
				return
			}
			h.setAccountState(account, config.ID, AccountStateReconnecting, err)
			if !waitContext(ctx, jitterDuration(delay, config.Reconnect.JitterFraction)) {
				return
			}
			delay = nextReconnectDelay(delay, config.Reconnect)
			continue
		}
		h.markConnected(account, config.ID)
		delay = config.Reconnect.InitialDelay
		err = h.consumeAccount(ctx, account, config, mailbox)
		closeCtx, cancel := context.WithTimeout(context.Background(), config.CommandTimeout)
		_ = mailbox.Close(closeCtx)
		cancel()
		if ctx.Err() != nil {
			return
		}
		h.recordAccountError(account, config.ID, err)
		if !shouldReconnect(err) {
			h.setAccountState(account, config.ID, AccountStateFault, err)
			return
		}
		h.setAccountState(account, config.ID, AccountStateReconnecting, err)
		if !waitContext(ctx, jitterDuration(delay, config.Reconnect.JitterFraction)) {
			return
		}
		delay = nextReconnectDelay(delay, config.Reconnect)
	}
}

// consumeAccount 按游标顺序查询、处理并提交邮件。
func (h *Hub) consumeAccount(
	ctx context.Context,
	account *managedAccount,
	config AccountConfig,
	mailbox monitoredMailbox,
) error {
	key := CursorKey{AccountID: config.ID, Mailbox: config.Mailbox}
	cursor, found, err := h.cursorStore.Load(ctx, key)
	if err != nil {
		return fmt.Errorf("load cursor: %w", err)
	}
	if !found {
		cursor = Cursor{Key: key}
		if !config.ReplayHistory {
			// 首次上线默认只接收当前最新邮件之后的新邮件，避免意外回放整个邮箱。
			query := config.Query
			query.Mailbox = config.Mailbox
			query.AfterUID = ^uint32(0)
			scan, scanErr := mailbox.scanUIDs(ctx, query)
			if scanErr != nil {
				return scanErr
			}
			if scan.UIDValidity == 0 {
				return errors.New("mailkit: IMAP server returned zero UIDValidity")
			}
			cursor.UIDValidity = scan.UIDValidity
			cursor.LastUID = scan.LatestUID
			cursor.UpdatedAt = time.Now()
			if saveErr := h.cursorStore.Save(ctx, cursor); saveErr != nil {
				return fmt.Errorf("initialize cursor at latest UID: %w", saveErr)
			}
			h.updateCursor(account, cursor)
		}
	}
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		query := config.Query
		query.Mailbox = config.Mailbox
		query.AfterUID = max(query.AfterUID, cursor.LastUID)
		query.Limit = 0
		scan, err := mailbox.scanUIDs(ctx, query)
		if err != nil {
			return err
		}
		if scan.UIDValidity == 0 {
			return errors.New("mailkit: IMAP server returned zero UIDValidity")
		}
		if cursor.UIDValidity != 0 && cursor.UIDValidity != scan.UIDValidity {
			cursor.UIDValidity = scan.UIDValidity
			cursor.LastUID = scan.LatestUID
			if config.ReplayHistory {
				cursor.LastUID = 0
			}
			cursor.UpdatedAt = time.Now()
			if err := h.cursorStore.Save(ctx, cursor); err != nil {
				return fmt.Errorf("reset cursor after UIDValidity change: %w", err)
			}
			h.updateCursor(account, cursor)
			continue
		}
		if cursor.UIDValidity == 0 {
			cursor.UIDValidity = scan.UIDValidity
			cursor.UpdatedAt = time.Now()
			if err := h.cursorStore.Save(ctx, cursor); err != nil {
				return fmt.Errorf("initialize cursor: %w", err)
			}
			h.updateCursor(account, cursor)
		}
		if len(scan.UIDs) == 0 {
			if err := mailbox.wait(ctx, config.Mailbox, config.PreferIMAPIdle, config.PollInterval, config.IdleRefresh); err != nil {
				return err
			}
			continue
		}
		retryCurrent := false
		rescan := false
		for start := 0; start < len(scan.UIDs); start += config.BatchSize {
			end := min(start+config.BatchSize, len(scan.UIDs))
			result, fetchErr := mailbox.fetchUIDs(ctx, query, scan.UIDs[start:end])
			if fetchErr != nil {
				return fetchErr
			}
			if result.UIDValidity == 0 {
				return errors.New("mailkit: IMAP server returned zero UIDValidity")
			}
			if result.UIDValidity != cursor.UIDValidity {
				// 极少数邮箱会在扫描与抓取之间重建 UID 命名空间，此时重新读取最新边界。
				resetQuery := query
				resetQuery.AfterUID = ^uint32(0)
				resetScan, resetErr := mailbox.scanUIDs(ctx, resetQuery)
				if resetErr != nil {
					return resetErr
				}
				if resetScan.UIDValidity == 0 {
					return errors.New("mailkit: IMAP server returned zero UIDValidity")
				}
				cursor.UIDValidity = resetScan.UIDValidity
				cursor.LastUID = resetScan.LatestUID
				if config.ReplayHistory {
					cursor.LastUID = 0
				}
				cursor.UpdatedAt = time.Now()
				if err := h.cursorStore.Save(ctx, cursor); err != nil {
					return fmt.Errorf("reset cursor while fetching after UIDValidity change: %w", err)
				}
				h.updateCursor(account, cursor)
				rescan = true
				break
			}
			for _, message := range result.Messages {
				if message.UID <= cursor.LastUID {
					continue
				}
				processResult := h.handleMessage(ctx, message)
				switch processResult.Action {
				case ProcessCommit, ProcessSkip:
					cursor.LastUID = message.UID
					cursor.UpdatedAt = time.Now()
					if err := h.cursorStore.Save(ctx, cursor); err != nil {
						return fmt.Errorf("commit cursor UID %d: %w", message.UID, err)
					}
					h.recordMessage(account, config.ID, cursor, message, processResult)
				case ProcessRetry:
					h.recordMessageRetry(account, config.ID, message, processResult.Err)
					retryCurrent = true
				default:
					err := fmt.Errorf("mailkit: handler returned invalid action %q", processResult.Action)
					h.recordMessageRetry(account, config.ID, message, err)
					retryCurrent = true
				}
				if retryCurrent {
					break
				}
			}
			if retryCurrent {
				break
			}
		}
		if rescan {
			continue
		}
		if retryCurrent {
			if !waitContext(ctx, config.RetryDelay) {
				return ctx.Err()
			}
			continue
		}
		// 完成当前扫描后立即补扫一次，避免处理期间到达的新邮件等待下一轮心跳。
	}
}

// handleMessage 捕获业务处理器 panic，并把它转换为重试结果。
func (h *Hub) handleMessage(ctx context.Context, message ReceivedMessage) (result ProcessResult) {
	defer func() {
		if panicValue := recover(); panicValue != nil {
			result = RetryMessage(fmt.Errorf("mailkit: message handler panic: %v", panicValue))
		}
	}()
	return h.handler.Handle(ctx, message)
}

// markConnected 更新账号连接成功状态。
func (h *Hub) markConnected(account *managedAccount, accountID string) {
	now := time.Now()
	account.mu.Lock()
	account.status.State = AccountStateOnline
	account.status.LastStateAt = now
	account.status.LastConnectedAt = now
	account.status.LastError = ""
	account.mu.Unlock()
	h.emit(Event{Type: EventStateChanged, AccountID: accountID, State: AccountStateOnline})
}

// setAccountState 更新账号状态和最近错误。
func (h *Hub) setAccountState(account *managedAccount, accountID string, state AccountState, err error) {
	account.mu.Lock()
	account.status.State = state
	account.status.LastStateAt = time.Now()
	if err != nil {
		account.status.LastError = err.Error()
	}
	if state == AccountStateReconnecting {
		account.status.Reconnects++
	}
	account.mu.Unlock()
	h.emit(Event{Type: EventStateChanged, AccountID: accountID, State: state, Err: err})
}

// recordAccountError 保存账号错误并发布事件。
func (h *Hub) recordAccountError(account *managedAccount, accountID string, err error) {
	if err == nil {
		return
	}
	account.mu.Lock()
	account.status.LastError = err.Error()
	state := account.status.State
	account.mu.Unlock()
	h.emit(Event{Type: EventAccountError, AccountID: accountID, State: state, Err: err})
}

// recordMessage 保存已经提交或跳过的邮件处理结果。
func (h *Hub) recordMessage(
	account *managedAccount,
	accountID string,
	cursor Cursor,
	message ReceivedMessage,
	result ProcessResult,
) {
	eventType := EventMessageCommitted
	account.mu.Lock()
	account.status.Cursor = cursor
	account.status.LastMessageAt = time.Now()
	if result.Action == ProcessSkip {
		account.status.Skipped++
		eventType = EventMessageSkipped
		if result.Err != nil {
			account.status.LastError = result.Err.Error()
		}
	} else {
		account.status.Committed++
		account.status.LastError = ""
	}
	account.mu.Unlock()
	h.emit(Event{
		Type:      eventType,
		AccountID: accountID,
		State:     AccountStateOnline,
		UID:       message.UID,
		MessageID: message.MessageID,
		Err:       result.Err,
	})
}

// recordMessageRetry 保存业务重试次数和原因。
func (h *Hub) recordMessageRetry(account *managedAccount, accountID string, message ReceivedMessage, err error) {
	account.mu.Lock()
	account.status.Retried++
	if err != nil {
		account.status.LastError = err.Error()
	}
	account.mu.Unlock()
	h.emit(Event{
		Type:      EventMessageRetried,
		AccountID: accountID,
		State:     AccountStateOnline,
		UID:       message.UID,
		MessageID: message.MessageID,
		Err:       err,
	})
}

// shouldReconnect 判断会话错误是否适合自动恢复。
func shouldReconnect(err error) bool {
	if err == nil {
		return true
	}
	var mailErr *Error
	if errors.As(err, &mailErr) {
		return mailErr.Temporary
	}
	// CursorStore 等应用实现可能返回普通临时错误，默认保留自动恢复能力。
	return true
}

// updateCursor 更新账号状态中的游标快照。
func (h *Hub) updateCursor(account *managedAccount, cursor Cursor) {
	account.mu.Lock()
	account.status.Cursor = cursor
	account.mu.Unlock()
}

// emit 非阻塞发布运行观测副本；缓冲区满时覆盖最旧副本。
// @param event Event 账号状态或邮件处理结果副本
func (h *Hub) emit(event Event) {
	event.OccurredAt = time.Now()
	select {
	case <-h.done:
		return
	default:
	}
	select {
	case h.events <- event:
		return
	default:
	}
	select {
	case <-h.events:
		h.droppedEvents.Add(1)
	default:
	}
	select {
	case h.events <- event:
	case <-h.done:
	}
}

// nextReconnectDelay 计算下一次指数退避时间。
func nextReconnectDelay(current time.Duration, policy ReconnectPolicy) time.Duration {
	next := time.Duration(float64(current) * policy.Multiplier)
	if next <= 0 || next > policy.MaxDelay {
		return policy.MaxDelay
	}
	return next
}

// jitterDuration 为重连延迟加入对称随机抖动。
func jitterDuration(delay time.Duration, fraction float64) time.Duration {
	if delay <= 0 || fraction <= 0 {
		return delay
	}
	factor := 1 + ((rand.Float64()*2 - 1) * fraction)
	result := time.Duration(float64(delay) * factor)
	if result < 0 {
		return 0
	}
	return result
}

// waitContext 等待指定时间，并响应上下文取消。
func waitContext(ctx context.Context, delay time.Duration) bool {
	if delay <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
