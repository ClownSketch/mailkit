# MailKit API 与配置

## 1. 服务商配置

```go
provider, err := mailkit.BuiltinProvider(mailkit.ProviderGmail)
```

内置服务商：

- `ProviderGmail`
- `ProviderMicrosoft`
- `ProviderQQ`
- `ProviderTencentExmail`
- `ProviderNetEase163`
- `ProviderNetEase126`

自定义服务商直接构造 `ProviderProfile` 或单独构造 `Endpoint`。`BuiltinProvider` 每次返回独立副本，调用方修改 `AuthModes` 不会污染全局配置。

## 2. 认证

### 密码或应用专用密码

```go
auth := mailkit.PasswordAuth("user@example.com", "app-password")
```

### XOAUTH2

```go
auth := mailkit.OAuth2Auth("user@example.com", mailkit.TokenSourceFunc(
	func(ctx context.Context) (string, error) {
		return tokenService.AccessToken(ctx, "mail-account-01")
	},
))
```

MailKit 只读取 Access Token，不保存或刷新 Refresh Token。
`TokenSource` 返回的网络错误或 `Temporary=true` 的 MailKit 错误会保留临时错误语义，Hub 可以自动重连；空 Token 和服务端认证拒绝仍视为需要修正配置或凭证的永久错误。
当 `Sender.MaxConnections` 大于 1 时，多个连接可能并发调用 `TokenSource.Token`，主项目实现必须保证并发安全，并自行合并同一时刻的 Token 刷新。
`Auth` 的字符串格式只显示认证模式和账号名，常规日志不会输出密码或 TokenSource 内容；主项目仍不应记录原始配置来源和 Token 返回值。

## 3. Sender

### 配置

| 字段 | 默认值 | 说明 |
| --- | --- | --- |
| `Timeout` | 15 秒 | SMTP 建连和命令超时 |
| `MaxConnections` | 2 | 并发 SMTP 连接槽位 |
| `ConnectionMaxLifetime` | 10 分钟 | 单连接最大复用时间 |
| `Retry.MaxAttempts` | 1 | 包含首次发送的总尝试次数 |
| `Retry.Backoff` | 0 | 临时错误重试间隔 |
| `AllowInsecureAuth` | false | 是否允许在明文链路发送凭证 |
| `TLSConfig` | 安全默认值 | 可选的 TLS 配置，内部会复制后使用 |
| `DialContext` | 标准网络拨号 | 可选的自定义原始网络拨号函数 |

零值使用默认值，负数配置会被拒绝。

### 单封发送

```go
err := sender.Send(ctx, mailkit.OutgoingMessage{
	MessageID: "notice-20260805-001",
	From:      mailkit.Address{Name: "Operations", Email: "ops@example.com"},
	To:        []mailkit.Address{{Email: "user@example.com"}},
	CC:        []mailkit.Address{{Email: "audit@example.com"}},
	Subject:   "Service notice",
	Text:      "Your request has been received.",
	HTML:      "<p>Your request has been received.</p>",
	Attachments: []mailkit.Attachment{
		mailkit.FileAttachment("receipt.pdf"),
	},
})
```

`MessageID` 不需要包含尖括号。自定义 Header 不能覆盖 From、To、CC、BCC、Reply-To、Subject、Date、Message-ID、MIME-Version 和 Content-Type。

附件的 `Source` 会在每次发送尝试前重新打开。文件附件使用可 seek 的文件流，避免预先把整个文件读入内存。
同一个 `OutgoingMessage` 被并发发送时，不要在发送期间修改其切片、Header 或附件配置；每次 `Attachment.Source` 必须返回独立且未消费的 Reader。

### 批量发送

```go
result := sender.SendBatch(ctx, messages)
for _, item := range result.Results {
	log.Printf("index=%d attempts=%d err=%v", item.Index, item.Attempts, item.Err)
}
```

批量结果顺序与输入顺序一致。并发上限由 `MaxConnections` 统一控制。

### 关闭

```go
ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
defer cancel()
err := sender.Close(ctx)
```

关闭开始后不再接收新任务。首次等待超时不会中断后台清理，后续可以再次调用 `Close` 等待同一关闭流程。

## 4. Mailbox

### 配置

| 字段 | 默认值 | 说明 |
| --- | --- | --- |
| `Mailbox` | `INBOX` | 默认邮箱目录 |
| `ConnectTimeout` | 15 秒 | IMAP 建连超时 |
| `CommandTimeout` | 30 秒 | 单次 IMAP 命令超时 |
| `AllowInsecureAuth` | false | 是否允许明文认证 |
| `TLSConfig` | 安全默认值 | 可选的 TLS 配置，内部会复制后使用 |
| `DialContext` | 标准网络拨号 | 可选的自定义原始网络拨号函数 |

### 查询

`SearchQuery` 支持 UID、Since、Before、From、To、Subject、Text、Headers、WithFlags、WithoutFlags 和 Limit。`Since` 与 `Before` 遵循 IMAP 协议的日期粒度，不提供秒级时间过滤；`Limit` 只限制最终返回数量，服务端仍可能扫描全部匹配 UID。

`AfterUID` 等于 `math.MaxUint32` 时结果固定为空，不会退化为全邮箱查询。

`FetchOptions` 默认单封邮件上限 10 MiB，单个附件上限 5 MiB。超过上限时查询不会整体失败：该邮件仍会返回，错误保存在 `ReceivedMessage.ParseError`，超大附件只保留元数据和实际大小。

```go
result, err := mailbox.Search(ctx, mailkit.SearchQuery{
	AfterUID: 1200,
	From:     "service@example.com",
	Limit:    100,
	Fetch: mailkit.FetchOptions{
		IncludeBody:        true,
		IncludeAttachments: true,
		MaxMessageBytes:    20 << 20,
		MaxAttachmentBytes: 8 << 20,
	},
})
```

`Mailbox` 会串行执行同一连接上的协议命令。`Close(ctx)` 开始后立即拒绝新查询；如果调用方等待超时，后台仍会继续清理，后续再次调用 `Close` 会等待同一关闭流程。

## 5. 自定义网络出口

`SenderConfig`、`MailboxConfig` 和 `AccountConfig` 都支持同一个 `DialContext`。调用方可以传入代理、专线或自定义 DNS 拨号器，不需要 MailKit 理解代理配置格式。

```go
dialer := createApplicationProxyDialer()

config := mailkit.MailboxConfig{
	AccountID:   "support-mailbox-01",
	Endpoint:    provider.IMAP,
	Auth:        auth,
	DialContext: dialer.DialContext,
}
```

`DialContext` 必须返回原始 `net.Conn`。对于隐式 TLS，MailKit 会在该连接上完成 TLS 握手；调用方不要提前包装 TLS。传入的 `context.Context` 包含建连超时，拨号器必须响应取消。

## 6. Hub

### 创建

```go
hub, err := mailkit.NewHub(mailkit.HubConfig{
	Handler:     handler,
	CursorStore: cursorStore,
	EventBuffer: 1024,
})
```

未传 `CursorStore` 时使用进程内实现，仅适合测试或单进程临时任务。

### 账号配置默认值

| 字段 | 默认值 | 说明 |
| --- | --- | --- |
| `Mailbox` | `INBOX` | 接收目录 |
| `PollInterval` | 30 秒 | 轮询或 IDLE 回退间隔 |
| `IdleRefresh` | 25 分钟 | 主动重启 IDLE 周期 |
| `ConnectTimeout` | 15 秒 | IMAP 建连超时 |
| `CommandTimeout` | 30 秒 | IMAP 命令和关闭超时 |
| `BatchSize` | 50 | 单轮最大邮件数量 |
| `ReplayHistory` | false | 首次无游标或 UIDValidity 变化后是否回放已有邮件 |
| `RetryDelay` | 5 秒 | 业务 retry 等待时间 |
| `Reconnect.InitialDelay` | 1 秒 | 首次重连等待 |
| `Reconnect.MaxDelay` | 1 分钟 | 重连等待上限 |
| `Reconnect.Multiplier` | 2 | 指数退避倍数 |
| `Reconnect.JitterFraction` | 0.2 | 重连随机抖动比例 |

首次上线且 `CursorStore` 中没有游标时，默认从邮箱当前最新 UID 之后开始接收，防止接入一个旧邮箱时误放大量历史邮件。需要处理已有邮件时显式设置 `ReplayHistory=true`；已有游标始终优先按游标续跑。

Hub 每轮只扫描一次匹配 UID，再按 `BatchSize` 抓取和处理邮件。`BatchSize` 控制单批正文和附件的内存压力，不会改变 UID 的顺序处理语义。
`AccountConfig.Query.Limit` 不参与 Hub 批处理，托管模式统一使用 `BatchSize` 控制单批数量；`Limit` 仅用于直接调用 `Mailbox.Search`。

### 生命周期 API

- `Register(config)`：注册但不连接。
- `Online(ctx, accountID)`：启动接收，重复调用不会创建第二个会话。
- `Offline(ctx, accountID)`：停止接收，保留配置和游标。
- `Update(ctx, config)`：更新配置；在线账号受控重启。
- `Remove(ctx, accountID)`：停止并移除进程内配置，不删除外部游标。
- `Status(accountID)`：读取单账号状态。
- `List()`：按 AccountID 排序返回全部状态。
- `Close(ctx)`：关闭 Hub 和事件通道。

### 处理结果

```go
return mailkit.CommitMessage()
return mailkit.RetryMessage(err)
return mailkit.SkipMessage(err)
```

处理器 panic 会被转换为 retry，不会推进游标。

## 7. 错误判断

```go
var mailErr *mailkit.Error
if errors.As(err, &mailErr) {
	log.Printf("op=%s kind=%s temporary=%v", mailErr.Op, mailErr.Kind, mailErr.Temporary)
}

if mailkit.IsTemporary(err) {
	// 适合稍后重试。
}
```

稳定错误分类包括 config、connection、authentication、protocol、message 和 lifecycle。哨兵错误支持 `errors.Is`。
