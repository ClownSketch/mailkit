package mailkit

import (
	"context"
	"crypto/tls"
	"fmt"
	"strings"
	"time"
)

const defaultMailboxName = "INBOX"

const (
	defaultIMAPConnectTimeout = 15 * time.Second
	defaultIMAPCommandTimeout = 30 * time.Second
	defaultMaxMessageBytes    = 10 << 20
	defaultMaxAttachmentBytes = 5 << 20
)

// FetchOptions 控制 IMAP 邮件内容的读取范围和内存上限。
type FetchOptions struct {
	IncludeBody        bool  // IncludeBody 控制是否解析文本和 HTML 正文。
	IncludeAttachments bool  // IncludeAttachments 控制是否读取附件内容。
	MaxMessageBytes    int64 // MaxMessageBytes 限制单封原始邮件大小，零使用默认值。
	MaxAttachmentBytes int64 // MaxAttachmentBytes 限制单个附件大小，零使用默认值。
}

// SearchQuery 描述一个与具体 IMAP 库无关的邮件查询。
type SearchQuery struct {
	Mailbox      string            // Mailbox 是待查询的邮箱目录，空值使用 INBOX。
	AfterUID     uint32            // AfterUID 只查询 UID 大于该值的邮件。
	Since        time.Time         // Since 按 IMAP 日期粒度查询该日期及之后的邮件。
	Before       time.Time         // Before 按 IMAP 日期粒度查询该日期之前的邮件。
	From         string            // From 按发件地址或名称匹配。
	To           string            // To 按收件地址或名称匹配。
	Subject      string            // Subject 按主题文本匹配。
	Text         string            // Text 按服务端全文搜索能力匹配。
	Headers      map[string]string // Headers 按指定邮件头匹配。
	WithFlags    []string          // WithFlags 要求邮件包含这些标记。
	WithoutFlags []string          // WithoutFlags 要求邮件不包含这些标记。
	Limit        int               // Limit 限制最终返回数量，零表示不额外限制。
	Fetch        FetchOptions      // Fetch 控制邮件内容读取范围。
}

// normalized 返回补齐默认值后的独立查询副本。
func (q SearchQuery) normalized() SearchQuery {
	result := q
	if strings.TrimSpace(result.Mailbox) == "" {
		result.Mailbox = defaultMailboxName
	}
	result.Headers = cloneStringMap(result.Headers)
	result.WithFlags = append([]string(nil), result.WithFlags...)
	result.WithoutFlags = append([]string(nil), result.WithoutFlags...)
	return result
}

// Validate 检查查询范围是否有效。
func (q SearchQuery) Validate() error {
	if q.Limit < 0 {
		return fmt.Errorf("%w: query limit cannot be negative", ErrInvalidConfig)
	}
	if !q.Since.IsZero() && !q.Before.IsZero() && !q.Since.Before(q.Before) {
		return fmt.Errorf("%w: query Since must be earlier than Before", ErrInvalidConfig)
	}
	if q.Fetch.MaxMessageBytes < 0 || q.Fetch.MaxAttachmentBytes < 0 {
		return fmt.Errorf("%w: fetch size limits cannot be negative", ErrInvalidConfig)
	}
	for key, value := range q.Headers {
		if !validHeaderName(key) || strings.ContainsAny(value, "\r\n") {
			return fmt.Errorf("%w: invalid search header %q", ErrInvalidConfig, key)
		}
	}
	return nil
}

// MailboxConfig 描述一个独立 IMAP 连接。
type MailboxConfig struct {
	AccountID         string          // AccountID 是调用方定义的稳定账号标识。
	Endpoint          Endpoint        // Endpoint 是 IMAP 服务地址。
	Auth              Auth            // Auth 是 IMAP 认证信息。
	TLSConfig         *tls.Config     // TLSConfig 是可选的自定义 TLS 配置。
	DialContext       DialContextFunc // DialContext 是可选的自定义网络拨号函数。
	Mailbox           string          // Mailbox 是默认邮箱目录，空值使用 INBOX。
	ConnectTimeout    time.Duration   // ConnectTimeout 是建连超时。
	CommandTimeout    time.Duration   // CommandTimeout 是单次 IMAP 命令超时。
	AllowInsecureAuth bool            // AllowInsecureAuth 允许在明文链路发送认证信息。
}

// normalized 返回补齐默认值后的单邮箱配置。
func (c MailboxConfig) normalized() MailboxConfig {
	result := c
	if strings.TrimSpace(result.Mailbox) == "" {
		result.Mailbox = defaultMailboxName
	}
	if result.ConnectTimeout == 0 {
		result.ConnectTimeout = defaultIMAPConnectTimeout
	}
	if result.CommandTimeout == 0 {
		result.CommandTimeout = defaultIMAPCommandTimeout
	}
	if result.TLSConfig != nil {
		result.TLSConfig = result.TLSConfig.Clone()
	}
	return result
}

// Validate 检查单邮箱配置是否完整。
func (c MailboxConfig) Validate() error {
	if strings.TrimSpace(c.AccountID) == "" {
		return fmt.Errorf("%w: account ID is required", ErrInvalidConfig)
	}
	if err := c.Endpoint.Validate(); err != nil {
		return err
	}
	if err := c.Auth.validate(); err != nil {
		return err
	}
	if c.ConnectTimeout < 0 || c.CommandTimeout < 0 {
		return fmt.Errorf("%w: mailbox timeouts cannot be negative", ErrInvalidConfig)
	}
	if c.Endpoint.TLSMode == TLSModePlain && !c.AllowInsecureAuth {
		return fmt.Errorf("%w: plaintext IMAP authentication requires AllowInsecureAuth", ErrInvalidConfig)
	}
	return nil
}

// Mailbox 提供单个邮箱的显式查询能力。
type Mailbox interface {
	// Search 查询并返回标准化邮件，结果按 UID 升序排列。
	Search(ctx context.Context, query SearchQuery) (SearchResult, error)
	// Close 关闭当前 IMAP 会话。
	Close(ctx context.Context) error
}

// SearchResult 保存一次 IMAP 查询的邮箱身份和邮件结果。
type SearchResult struct {
	Mailbox     string            // Mailbox 是本次查询的邮箱目录。
	UIDValidity uint32            // UIDValidity 标识当前 UID 命名空间。
	Messages    []ReceivedMessage // Messages 按 UID 升序排列。
}

// cloneStringMap 复制字符串映射，防止调用方并发修改内部配置。
func cloneStringMap(source map[string]string) map[string]string {
	if len(source) == 0 {
		return nil
	}
	result := make(map[string]string, len(source))
	for key, value := range source {
		result[key] = value
	}
	return result
}
