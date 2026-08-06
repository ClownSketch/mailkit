# MailKit 架构与生命周期

## 1. 定位

MailKit 是邮件协议和会话基础库，不是邮件业务平台。它把第三方 SMTP、IMAP 和 MIME 类型隐藏在内部，主项目只接触稳定的 MailKit 模型。

```mermaid
flowchart LR
    APP["主项目"] --> SENDER["Sender"]
    APP --> MAILBOX["Mailbox"]
    APP --> HUB["Hub"]
    SENDER --> SMTP["SMTP 服务"]
    MAILBOX --> IMAP["IMAP 服务"]
    HUB --> IMAP
    HUB --> CURSOR["CursorStore"]
    HUB --> HANDLER["MessageHandler"]
```

## 2. 三个入口

### Sender

`Sender` 管理固定数量的连接槽位。每个 worker 串行持有并复用一个 SMTP 连接，所有 worker 并行发送。连接达到最大生命周期或发送失败后会被关闭，下次使用时重新建立。

SMTP 默认只尝试一次。即使客户端收到临时网络错误，服务端也可能已经接收邮件，自动重试会产生重复邮件。只有调用方明确增加 `Retry.MaxAttempts` 时，MailKit 才对已分类为临时错误的请求重试。

### Mailbox

`Mailbox` 表示一个已认证 IMAP 会话。公开操作是串行的，避免同一 IMAP 连接同时执行多个命令。查询先读取元数据，再只为未超过 `MaxMessageBytes` 的邮件加载正文。

### Hub

`Hub` 托管多个邮箱账号。每个在线账号拥有独立 supervisor、IMAP 会话、重连退避和游标，同一账号内邮件按 UID 串行处理，不同账号并行运行。

## 3. 账号生命周期

```mermaid
stateDiagram-v2
    [*] --> offline: Register
    offline --> connecting: Online
    connecting --> online: 连接并认证成功
    connecting --> reconnecting: 临时连接错误
    connecting --> fault: 永久认证或协议错误
    online --> reconnecting: 会话临时中断
    reconnecting --> connecting: 退避结束
    online --> stopping: Offline / Update / Remove / Close
    reconnecting --> stopping: Offline / Update / Remove / Close
    stopping --> offline: 会话退出
    fault --> connecting: 再次 Online
    fault --> offline: Offline
```

- `Register` 只保存进程内配置，不自动连接。
- `Online` 和 `Offline` 都是幂等操作。
- `Update` 对在线账号执行“停止旧会话、替换配置、启动新会话”。
- `Remove` 停止并删除进程内账号，但不会隐式删除外部游标。
- `Close` 拒绝新会话，取消全部账号，并等待所有 supervisor 结束后关闭事件通道。
- 每次上线都有新的 generation，旧会话不能覆盖新会话状态。

## 4. 游标与 UIDValidity

游标主键由 `AccountID + Mailbox` 组成，内容保存 `UIDValidity + LastUID`。

1. 首次没有游标时，默认把 `LastUID` 初始化到邮箱当前最新 UID；`ReplayHistory=true` 才从已有历史开始读取。
2. 每轮只执行一次 UID 扫描，再按 `BatchSize` 精确抓取邮件内容。
3. `commit` 和 `skip` 成功保存游标后才继续下一封。
4. `retry` 不保存游标，并在 `RetryDelay` 后重新扫描当前邮件。
5. UIDValidity 改变时沿用首次上线策略：默认从新命名空间最新 UID 之后接收，开启历史回放时从头读取。
6. 同一 UIDValidity 下，`CursorStore` 必须拒绝 LastUID 倒退。

生产环境必须结合分布式账号租约，防止多个节点同时消费同一邮箱。MailKit 不内置 Redis 或数据库租约，避免强制绑定基础设施。

## 5. 至少一次处理

业务处理和游标存储不在同一个数据库事务中，因此不能承诺恰好一次：

- 业务失败：返回 `retry`，游标不推进。
- 业务成功且游标成功：正常进入下一封。
- 业务成功但游标保存失败：会重放当前邮件。

主项目应先用稳定键写入幂等记录，再返回 `commit`。不能只依赖 Message-ID；建议使用邮箱账号、UIDValidity、UID 与调用方业务键共同校验。

## 6. 事件通道

`MessageHandler.Handle()` 是邮件正文的唯一交付入口，游标只根据处理器返回的 `ProcessResult` 推进。`Hub.Events()` 仅复制账号状态和处理结果供页面、日志及指标观测；缓冲满时覆盖最旧观测副本，并通过 `DroppedEvents()` 暴露数量，不影响正文交付和游标状态。

事件通道不提供持久化、确认和重放，不能代替消息队列。

## 7. 安全边界

- TLS 默认最低版本为 TLS 1.2。
- 明文 SMTP/IMAP 必须显式设置 `AllowInsecureAuth`。
- MailKit 不持久化密码、Refresh Token 或 Access Token。
- XOAUTH2 通过 `TokenSource` 每次建连获取当前 Access Token。
- 自定义邮件头、主题、Message-ID、附件名称、Content-ID 和 Content-Type 在发送前校验，拒绝换行注入。
- MIME 原始流和附件内容使用独立大小上限，畸形邮件错误保存在单封消息中，不中断整个邮箱账号。
- 主项目负责凭证加密、轮换、权限控制和审计。
