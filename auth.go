package mailkit

import (
	"context"
	"fmt"
	"strings"
)

// AuthMode 表示邮箱服务器使用的认证方式。
type AuthMode string

const (
	// AuthModePassword 使用邮箱密码或应用专用密码认证。
	AuthModePassword AuthMode = "password"
	// AuthModeXOAUTH2 使用 OAuth2 Access Token 通过 XOAUTH2 认证。
	AuthModeXOAUTH2 AuthMode = "xoauth2"
)

// TokenSource 按需提供可用的 OAuth2 Access Token。
//
// MailKit 不保存 Refresh Token，也不负责刷新凭证。应用可以在 Token
// 方法中完成缓存读取或刷新，并把最新 Access Token 返回给 MailKit。
// Sender 可能通过多个连接并发调用 Token，具体实现必须保证并发安全。
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

// TokenSourceFunc 将普通函数适配为 TokenSource。
type TokenSourceFunc func(ctx context.Context) (string, error)

// Token 调用函数并返回当前 Access Token。
func (f TokenSourceFunc) Token(ctx context.Context) (string, error) {
	return f(ctx)
}

// Auth 保存连接邮箱服务器所需的认证信息。
//
// Auth 只能通过 PasswordAuth 或 OAuth2Auth 创建，避免调用方构造出模式
// 与凭证不匹配的状态。
type Auth struct {
	mode        AuthMode
	username    string
	password    string
	tokenSource TokenSource
}

// PasswordAuth 创建密码或应用专用密码认证。
// @param username string 邮箱登录账号
// @param password string 邮箱密码或应用专用密码
// @return Auth 认证配置
func PasswordAuth(username, password string) Auth {
	return Auth{
		mode:     AuthModePassword,
		username: strings.TrimSpace(username),
		password: password,
	}
}

// OAuth2Auth 创建 XOAUTH2 认证。
// @param username string 邮箱登录账号
// @param source TokenSource Access Token 提供器
// @return Auth 认证配置
func OAuth2Auth(username string, source TokenSource) Auth {
	return Auth{
		mode:        AuthModeXOAUTH2,
		username:    strings.TrimSpace(username),
		tokenSource: source,
	}
}

// Mode 返回认证方式。
func (a Auth) Mode() AuthMode {
	return a.mode
}

// Username 返回邮箱登录账号。
func (a Auth) Username() string {
	return a.username
}

// String 返回不包含密码和 TokenSource 内容的认证摘要。
func (a Auth) String() string {
	return fmt.Sprintf("Auth{mode:%s username:%q}", a.mode, a.username)
}

// GoString 返回适用于 %#v 的脱敏认证摘要。
func (a Auth) GoString() string {
	return a.String()
}

// validate 检查认证配置是否完整。
func (a Auth) validate() error {
	if a.username == "" {
		return fmt.Errorf("%w: auth username is required", ErrInvalidConfig)
	}
	switch a.mode {
	case AuthModePassword:
		if a.password == "" {
			return fmt.Errorf("%w: auth password is required", ErrInvalidConfig)
		}
	case AuthModeXOAUTH2:
		if a.tokenSource == nil {
			return fmt.Errorf("%w: OAuth2 token source is required", ErrInvalidConfig)
		}
	default:
		return fmt.Errorf("%w: unsupported auth mode %q", ErrInvalidConfig, a.mode)
	}
	return nil
}

// token 获取 XOAUTH2 Access Token。
func (a Auth) token(ctx context.Context) (string, error) {
	if a.mode != AuthModeXOAUTH2 || a.tokenSource == nil {
		return "", fmt.Errorf("%w: XOAUTH2 is not configured", ErrInvalidConfig)
	}
	token, err := a.tokenSource.Token(ctx)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(token) == "" {
		return "", fmt.Errorf("%w: OAuth2 token is empty", ErrInvalidConfig)
	}
	return token, nil
}
