# MailKit 生产接入检查

## 1. 邮箱和凭证

- 使用应用专用密码或 XOAUTH2，不直接保存用户主密码。
- 密码、Refresh Token 和客户端密钥在主项目加密落库。
- `TokenSource` 返回当前可用 Access Token，并由主项目负责刷新和并发合并。
- `TokenSource`、`DialContext` 和 `Attachment.Source` 的主项目实现必须支持其配置允许的并发调用。
- 生产端点使用 STARTTLS 或隐式 TLS；不要启用 `AllowInsecureAuth`。
- 自定义 TLS 配置保留 TLS 1.2 或更高版本，并正确验证服务端名称。

## 2. 网络出口

- 需要代理或专线时，通过 `DialContext` 注入主项目维护的拨号器。
- `DialContext` 只建立原始网络连接，不负责 SMTP、IMAP 或 TLS 协议处理。
- 拨号器必须响应上下文取消，且不得在调用返回后复用同一条 `net.Conn`。
- 代理凭证、路由规则、健康检查和切换策略属于主项目，不存入 MailKit。
- 上线前分别验证 SMTP 和 IMAP 的建连、TLS 握手、认证、断线重连与关闭流程。

## 3. 多节点托管

- 主项目为每个邮箱账号建立分布式租约或节点归属。
- 只有持有租约的节点调用 `Online`。
- 租约丢失时立即调用 `Offline`，并等待会话停止。
- 账号更新先更新数据库，再通知当前归属节点执行 `Update`。
- 节点关闭时先停止业务入口，再调用 `Hub.Close`。

MailKit 的进程内 generation 只能防止本节点旧会话覆盖新状态，不能替代分布式租约。

## 4. CursorStore

- 持久化 `AccountID`、`Mailbox`、`UIDValidity`、`LastUID` 和 `UpdatedAt`。
- 明确首次接入策略：默认只接收上线后的新邮件；历史迁移任务才开启 `ReplayHistory`。
- 同一 UIDValidity 下使用条件更新，拒绝 LastUID 倒退。
- UIDValidity 变化时允许原子切换到新命名空间并重置 LastUID。
- 游标库暂时不可用时返回错误，不要伪装保存成功。
- 备份和监控游标表，避免误删后大量历史邮件重放。

## 5. 业务幂等

- 处理器以 `AccountID + Mailbox + UIDValidity + UID` 建立邮件投递幂等键。
- 业务流水号、金额、币种和付款方仍需进行业务级二次校验。
- 业务事务成功后才能返回 `CommitMessage`。
- 处理器必须响应传入的 `context.Context`，避免账号下线时长期卡在业务代码中。
- 临时依赖失败返回 `RetryMessage`。
- 确认永久无效的邮件才返回 `SkipMessage`，并保存原因供审计。
- 不依赖 Message-ID 作为唯一幂等键，部分邮件可能缺失或重复该字段。

## 6. 内存与附件

- 只在业务需要时启用 `IncludeBody` 和 `IncludeAttachments`。
- 根据邮箱用途设置 `MaxMessageBytes` 和 `MaxAttachmentBytes`。
- 超限邮件通过 `ParseError` 进入业务审计，不要因为单封异常中断整个账号。
- 大文件发送优先使用 `FileAttachment` 或返回 `io.ReadSeeker` 的自定义 Source。

## 7. SMTP 重试

- 默认保持 `MaxAttempts=1`。
- 只有业务可以接受重复邮件时才增加尝试次数。
- 对验证码、账号提醒等邮件，主项目保存稳定 MessageID 和发送记录。
- SMTP 返回模糊网络错误时，以发送记录和业务幂等为准，不假定服务端未接收。

## 8. 观测和关闭

- 按需消费 `Hub.Events()` 展示账号状态和处理结果，并监控 `DroppedEvents()`；该通道只承载观测副本，不参与邮件正文交付和游标提交。
- 定时读取 `Hub.List()` 和 `Sender.Stats()` 生成运行指标。
- `fault` 状态通常表示认证、配置或协议错误，需要人工或配置更新。
- 对 `LastError`、重连次数、retry 数量和游标停滞设置告警。
- 关闭时为 `Sender.Close` 和 `Hub.Close` 提供足够的超时时间。

## 9. 上线前命令

```bash
go test ./...
go test -race ./...
go vet ./...
go test -run '^$' -bench . -benchmem ./...
```

真实邮箱联调至少覆盖一个密码认证服务商和一个 XOAUTH2 服务商，并验证服务商实际的 SMTP/IMAP 开关、授权码和限流规则。
