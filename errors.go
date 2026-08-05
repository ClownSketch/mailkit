package mailkit

import (
	"errors"
	"fmt"
	"net"
)

var (
	// ErrInvalidConfig 表示调用方提交的配置不完整或不合法。
	ErrInvalidConfig = errors.New("mailkit: invalid config")
	// ErrClosed 表示目标组件已经关闭，不能继续处理新操作。
	ErrClosed = errors.New("mailkit: closed")
	// ErrAccountNotFound 表示 Hub 中不存在指定邮箱账号。
	ErrAccountNotFound = errors.New("mailkit: account not found")
	// ErrAccountExists 表示 Hub 中已经注册相同账号。
	ErrAccountExists = errors.New("mailkit: account already exists")
	// ErrCursorConflict 表示游标更新落后于当前已经提交的进度。
	ErrCursorConflict = errors.New("mailkit: cursor conflict")
	// ErrMessageTooLarge 表示邮件超过调用方允许的读取上限。
	ErrMessageTooLarge = errors.New("mailkit: message too large")
)

// ErrorKind 描述邮件操作失败的稳定分类。
type ErrorKind string

const (
	// ErrorKindConfig 表示配置错误。
	ErrorKindConfig ErrorKind = "config"
	// ErrorKindConnection 表示网络连接错误。
	ErrorKindConnection ErrorKind = "connection"
	// ErrorKindAuthentication 表示认证错误。
	ErrorKindAuthentication ErrorKind = "authentication"
	// ErrorKindProtocol 表示 SMTP 或 IMAP 协议错误。
	ErrorKindProtocol ErrorKind = "protocol"
	// ErrorKindMessage 表示邮件构建或解析错误。
	ErrorKindMessage ErrorKind = "message"
	// ErrorKindLifecycle 表示账号生命周期操作错误。
	ErrorKindLifecycle ErrorKind = "lifecycle"
)

// Error 保存 MailKit 操作失败时可用于判断和审计的信息。
type Error struct {
	Op        string    // Op 记录失败的操作名称。
	Kind      ErrorKind // Kind 记录稳定错误分类。
	Temporary bool      // Temporary 标记错误是否适合稍后重试。
	Err       error     // Err 保存原始错误。
}

// Error 返回带操作上下文的错误文本。
func (e *Error) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Op == "" {
		return fmt.Sprintf("mailkit: %s: %v", e.Kind, e.Err)
	}
	return fmt.Sprintf("mailkit: %s: %s: %v", e.Op, e.Kind, e.Err)
}

// Unwrap 返回原始错误，支持 errors.Is 和 errors.As。
func (e *Error) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// IsTemporary 判断错误是否适合稍后重试。
func IsTemporary(err error) bool {
	var mailErr *Error
	return errors.As(err, &mailErr) && mailErr.Temporary
}

// wrapError 创建包含统一错误分类的 MailKit 错误。
func wrapError(op string, kind ErrorKind, temporary bool, err error) error {
	if err == nil {
		return nil
	}
	return &Error{Op: op, Kind: kind, Temporary: temporary, Err: err}
}

// temporaryDependencyError 判断外部凭证等依赖错误是否适合自动重试。
func temporaryDependencyError(err error) bool {
	if IsTemporary(err) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr)
}
