# MailKit

MailKit 是面向 Go 服务的通用邮件能力库，统一提供 SMTP 邮件发送、IMAP 邮箱查询、MIME 标准化，以及多邮箱账号动态托管。

它适合验证码、运营通知、工单归档和长期邮箱接收等场景。MailKit 只负责邮件协议、内容解析和账号生命周期，不承载调用方的业务判断。

## 核心能力

- `Sender`：SMTP 密码或 XOAUTH2 认证，连接池复用，限并发批量发送，正文、HTML、附件及内嵌资源。
- `Mailbox`：单邮箱 IMAP 查询，支持 UID、时间、地址、主题、标记和邮件头过滤。
- `Hub`：同一进程动态注册、上线、下线、更新和移除多个不同服务商邮箱账号。
- `MIME`：解析字符集、纯文本、HTML、附件和内嵌资源，并限制单封邮件与附件内存占用。
- `CursorStore`：按 `AccountID + Mailbox + UIDValidity + LastUID` 协调至少一次邮件处理进度。
- 自定义网络出口：SMTP、IMAP 共用 `DialContext`，可接 HTTP CONNECT、SOCKS5、专线或应用自己的拨号器。
- 服务商配置：Gmail、Microsoft 365 / Outlook、QQ 邮箱、腾讯企业邮箱、网易 163/126 和自定义端点。

## 安装

```bash
go get github.com/ClownSketch/mailkit@v1.0.0
```

当前模块使用 Go `1.25.12`。

## 快速发送

```go
package main

import (
	"context"
	"log"

	"github.com/ClownSketch/mailkit"
)

func main() {
	provider, err := mailkit.BuiltinProvider(mailkit.ProviderQQ)
	if err != nil {
		log.Fatal(err)
	}

	sender, err := mailkit.NewSender(mailkit.SenderConfig{
		Endpoint: provider.SMTP,
		Auth:     mailkit.PasswordAuth("sender@qq.com", "app-password"),
	})
	if err != nil {
		log.Fatal(err)
	}
	defer sender.Close(context.Background())

	err = sender.Send(context.Background(), mailkit.OutgoingMessage{
		From:    mailkit.Address{Name: "MailKit", Email: "sender@qq.com"},
		To:      []mailkit.Address{{Email: "receiver@example.com"}},
		Subject: "MailKit test",
		Text:    "plain text body",
		HTML:    "<p>HTML body</p>",
	})
	if err != nil {
		log.Fatal(err)
	}
}
```

## 快速查询

```go
mailbox, err := mailkit.OpenMailbox(ctx, mailkit.MailboxConfig{
	AccountID: "support-mailbox-01",
	Endpoint:  provider.IMAP,
	Auth:      mailkit.PasswordAuth("support@example.com", "app-password"),
})
if err != nil {
	return err
}
defer mailbox.Close(context.Background())

result, err := mailbox.Search(ctx, mailkit.SearchQuery{
	Mailbox:  "INBOX",
	AfterUID: 100,
	Subject:  "Service request",
	Limit:    50,
	Fetch: mailkit.FetchOptions{
		IncludeBody:        true,
		IncludeAttachments: false,
	},
})
```

## 动态托管邮箱

```go
hub, err := mailkit.NewHub(mailkit.HubConfig{
	CursorStore: productionCursorStore,
	Handler: mailkit.MessageHandlerFunc(func(ctx context.Context, message mailkit.ReceivedMessage) mailkit.ProcessResult {
		if err := processMessageIdempotently(ctx, message); err != nil {
			return mailkit.RetryMessage(err)
		}
		return mailkit.CommitMessage()
	}),
})
if err != nil {
	return err
}

config := mailkit.NewAccountConfig("mail-account-01", provider, auth)
config.Query.Fetch.IncludeBody = true

if err := hub.Register(config); err != nil {
	return err
}
if err := hub.Online(ctx, config.ID); err != nil {
	return err
}

// 后台停用账号时只停止会话，账号配置和游标仍然保留。
if err := hub.Offline(ctx, config.ID); err != nil {
	return err
}
```

首次上线且尚无游标时，Hub 默认把游标初始化到邮箱当前最新 UID，只处理之后到达的新邮件。如果业务需要回放已有邮件，必须显式设置：

```go
config.ReplayHistory = true
```

已有持久化游标时始终从游标继续，不受该开关影响。

## 处理语义

同一账号内按 UID 升序串行处理，不同账号并行运行：

- `CommitMessage()`：业务完成，保存游标。
- `RetryMessage(err)`：业务暂未完成，不推进游标，稍后重试同一封邮件。
- `SkipMessage(err)`：邮件永久不可处理，记录原因并推进游标。

MailKit 使用至少一次语义。如果业务已经成功，但外部 `CursorStore` 保存失败，同一邮件会再次投递。业务处理器必须以 `AccountID + Mailbox + UIDValidity + UID` 或自身稳定业务键实现幂等。

历史积压会先执行一次 UID 扫描，再按 `BatchSize` 分批抓取邮件内容，不会为每个批次重复全量搜索。邮箱历史非常大时，建议通过 `Query.Since`、发件人或主题条件缩小首次扫描范围。

MailKit 保证正文来自已认证连接的目标 IMAP 邮箱，并保留 `UIDValidity + UID`、服务端接收时间和原始邮件头。它不替调用方判断发件人身份和内容含义；需要验证外部发件人时，应结合 `Authentication-Results`、DKIM、SPF、DMARC 结果和调用方自己的规则。

## 生产边界

MailKit 负责协议和进程内生命周期，主项目负责：

- 邮箱账号、开关和业务归属落库；
- 密码、应用专用密码、Refresh Token 的加密存储；
- OAuth2 Access Token 刷新；
- 多节点账号租约，保证同一账号只由一个节点托管；
- MySQL 或 Redis `CursorStore`；
- 邮件内容识别、业务处理、告警和审计；
- 业务处理幂等。

邮件正文只通过 `MessageHandler.Handle()` 交付。处理器返回 `RetryMessage(err)` 时游标不会前进，同一 UID 会再次交付；只有返回 `CommitMessage()` 或调用方明确返回 `SkipMessage(err)` 后才会推进游标。

`Hub.Events()` 只提供账号状态和处理结果的观测副本，供日志、指标和管理页面使用。观测消费者过慢时可能遗漏旧的状态副本，但不会丢失邮件正文、跳过 `MessageHandler` 或推进邮件游标。

## 文档

- [API 与配置](docs/api.md)
- [架构与生命周期](docs/architecture.md)
- [生产接入检查](docs/production.md)
- [完整示例](examples)

## 验证

```bash
go test ./...
go test -race ./...
go vet ./...
go test -run '^$' -bench . -benchmem ./...
```

测试包含本地 TCP SMTP/IMAP 协议链路、MIME、游标、连接复用、重试、200 账号并发上下线和关闭竞态。

## License

[MIT](LICENSE)
