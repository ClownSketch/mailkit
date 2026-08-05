package mailkit

import (
	"bytes"
	"fmt"
	"io"
	"mime"
	"net/mail"
	"net/textproto"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Address 表示一个邮件地址及其可选显示名称。
type Address struct {
	Name  string // Name 是收发件人的显示名称。
	Email string // Email 是完整邮箱地址。
}

// String 返回符合 RFC 5322 格式的邮件地址。
func (a Address) String() string {
	return (&mail.Address{Name: a.Name, Address: a.Email}).String()
}

// Validate 检查邮箱地址是否合法。
func (a Address) Validate() error {
	parsed, err := mail.ParseAddress(a.String())
	if err != nil || !strings.EqualFold(parsed.Address, strings.TrimSpace(a.Email)) {
		return fmt.Errorf("%w: invalid email address %q", ErrInvalidConfig, a.Email)
	}
	return nil
}

// AttachmentSource 为每次发送尝试重新打开附件内容。
//
// 重试可能多次读取同一个附件，因此 Source 不能只返回已经消费过的 Reader。
// 同一个消息被并发发送时，Source 也必须能安全地返回彼此独立的 Reader。
type AttachmentSource func() (io.ReadCloser, error)

// Attachment 描述一份待发送附件或内嵌资源。
type Attachment struct {
	Filename    string           // Filename 是收件人看到的文件名称。
	ContentType string           // ContentType 是可选 MIME 类型。
	ContentID   string           // ContentID 用于 HTML 内嵌资源引用。
	Inline      bool             // Inline 标记附件是否为内嵌资源。
	Source      AttachmentSource // Source 为每次发送打开独立内容流。
}

// BytesAttachment 使用内存数据创建可重复读取的附件。
func BytesAttachment(filename string, data []byte) Attachment {
	content := append([]byte(nil), data...)
	return Attachment{
		Filename: filename,
		Source: func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(content)), nil
		},
	}
}

// FileAttachment 使用本地文件创建可重复读取的附件。
func FileAttachment(path string) Attachment {
	return Attachment{
		Filename: filepath.Base(path),
		Source: func() (io.ReadCloser, error) {
			return os.Open(path)
		},
	}
}

// OutgoingMessage 描述一封待发送邮件。
type OutgoingMessage struct {
	MessageID   string              // MessageID 是可选的邮件唯一标识。
	From        Address             // From 是发件人。
	To          []Address           // To 是主收件人列表。
	CC          []Address           // CC 是抄送人列表。
	BCC         []Address           // BCC 是密送人列表。
	ReplyTo     []Address           // ReplyTo 是回复地址列表。
	Subject     string              // Subject 是邮件主题。
	Text        string              // Text 是纯文本正文。
	HTML        string              // HTML 是 HTML 正文。
	Headers     map[string][]string // Headers 保存调用方自定义邮件头。
	Attachments []Attachment        // Attachments 是附件和内嵌资源列表。
}

// Validate 检查待发送邮件是否具备最小发送条件。
func (m OutgoingMessage) Validate() error {
	if err := m.From.Validate(); err != nil {
		return fmt.Errorf("message From: %w", err)
	}
	if len(m.To)+len(m.CC)+len(m.BCC) == 0 {
		return fmt.Errorf("%w: at least one recipient is required", ErrInvalidConfig)
	}
	for _, group := range [][]Address{m.To, m.CC, m.BCC, m.ReplyTo} {
		for _, address := range group {
			if err := address.Validate(); err != nil {
				return err
			}
		}
	}
	if m.Text == "" && m.HTML == "" {
		return fmt.Errorf("%w: message text or HTML body is required", ErrInvalidConfig)
	}
	if strings.ContainsAny(m.Subject, "\r\n") {
		return fmt.Errorf("%w: message subject cannot contain line breaks", ErrInvalidConfig)
	}
	if strings.ContainsAny(m.MessageID, "\r\n") {
		return fmt.Errorf("%w: message ID cannot contain line breaks", ErrInvalidConfig)
	}
	for key, values := range m.Headers {
		if !validHeaderName(key) {
			return fmt.Errorf("%w: invalid custom header %q", ErrInvalidConfig, key)
		}
		canonicalKey := textproto.CanonicalMIMEHeaderKey(strings.TrimSpace(key))
		if reservedSMTPHeaders[canonicalKey] {
			return fmt.Errorf("%w: custom header %q is reserved", ErrInvalidConfig, key)
		}
		for _, value := range values {
			if strings.ContainsAny(value, "\r\n") {
				return fmt.Errorf("%w: custom header %q contains line breaks", ErrInvalidConfig, key)
			}
		}
	}
	for _, attachment := range m.Attachments {
		if strings.TrimSpace(attachment.Filename) == "" || attachment.Source == nil {
			return fmt.Errorf("%w: attachment filename and source are required", ErrInvalidConfig)
		}
		if strings.ContainsAny(attachment.Filename, "\r\n\x00") {
			return fmt.Errorf("%w: attachment filename contains control characters", ErrInvalidConfig)
		}
		if strings.ContainsAny(attachment.ContentID, "\r\n\x00") {
			return fmt.Errorf("%w: attachment content ID contains control characters", ErrInvalidConfig)
		}
		if attachment.ContentType != "" {
			if _, _, err := mime.ParseMediaType(attachment.ContentType); err != nil {
				return fmt.Errorf("%w: invalid attachment content type: %v", ErrInvalidConfig, err)
			}
		}
	}
	return nil
}

// validHeaderName 检查邮件头名称是否只包含 RFC 5322 field-name 字符。
func validHeaderName(value string) bool {
	value = strings.TrimSpace(value)
	if value == "" {
		return false
	}
	for index := 0; index < len(value); index++ {
		character := value[index]
		if character < 33 || character > 126 || character == ':' {
			return false
		}
	}
	return true
}

// ReceivedAttachment 保存一份已接收附件的标准化信息。
type ReceivedAttachment struct {
	Filename    string // Filename 是附件名称。
	ContentType string // ContentType 是附件 MIME 类型。
	ContentID   string // ContentID 是内嵌资源标识。
	Inline      bool   // Inline 标记是否为内嵌资源。
	Size        int64  // Size 是原始附件字节数。
	Data        []byte // Data 是按 FetchOptions 限制读取的附件内容。
}

// ReceivedMessage 保存一封从 IMAP 获取并标准化后的邮件。
type ReceivedMessage struct {
	AccountID   string               // AccountID 是 MailKit 邮箱账号标识。
	Mailbox     string               // Mailbox 是邮件所在邮箱目录。
	UIDValidity uint32               // UIDValidity 标识当前 UID 命名空间。
	UID         uint32               // UID 是当前邮箱目录中的稳定邮件编号。
	MessageID   string               // MessageID 是邮件头中的 Message-ID。
	InReplyTo   string               // InReplyTo 是被回复邮件的 Message-ID。
	From        []Address            // From 是发件人列表。
	To          []Address            // To 是主收件人列表。
	CC          []Address            // CC 是抄送人列表。
	ReplyTo     []Address            // ReplyTo 是回复地址列表。
	Subject     string               // Subject 是邮件主题。
	Date        time.Time            // Date 是邮件头声明的发送时间。
	ReceivedAt  time.Time            // ReceivedAt 是 IMAP 服务器内部接收时间。
	Flags       []string             // Flags 是 IMAP 邮件标记。
	Headers     map[string][]string  // Headers 保存标准化后的邮件头。
	Text        string               // Text 是纯文本正文。
	HTML        string               // HTML 是 HTML 正文。
	Attachments []ReceivedAttachment // Attachments 是附件和内嵌资源。
	Size        uint32               // Size 是服务端报告的整封邮件大小。
	ParseError  error                // ParseError 是单封邮件的 MIME 解析错误。
}
