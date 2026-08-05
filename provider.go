package mailkit

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"strings"
)

// DialContextFunc 建立到目标邮件服务器的原始网络连接。
//
// 调用方可以在这里接入 HTTP CONNECT、SOCKS5、专线或自定义网络出口。
// 隐式 TLS 由 MailKit 在原始连接建立后完成，函数本身不要提前包装 TLS。
type DialContextFunc func(ctx context.Context, network, address string) (net.Conn, error)

// TLSMode 表示邮箱服务器的传输加密方式。
type TLSMode string

const (
	// TLSModePlain 使用明文连接，仅适合受信任的内网或测试环境。
	TLSModePlain TLSMode = "plain"
	// TLSModeSTARTTLS 先建立明文连接，再升级为 TLS。
	TLSModeSTARTTLS TLSMode = "starttls"
	// TLSModeImplicit 建立连接时立即使用 TLS。
	TLSModeImplicit TLSMode = "implicit_tls"
)

// Endpoint 描述一个 SMTP 或 IMAP 服务端点。
type Endpoint struct {
	Host    string  // Host 是邮箱服务器域名或 IP。
	Port    int     // Port 是邮箱服务器端口。
	TLSMode TLSMode // TLSMode 是连接加密方式。
}

// tlsConfigForEndpoint 构建带端点主机和安全默认版本的独立 TLS 配置。
func tlsConfigForEndpoint(endpoint Endpoint, source *tls.Config) *tls.Config {
	config := source
	if config == nil {
		config = &tls.Config{}
	} else {
		config = config.Clone()
	}
	if config.ServerName == "" {
		config.ServerName = endpoint.Host
	}
	if config.MinVersion == 0 {
		config.MinVersion = tls.VersionTLS12
	}
	return config
}

// Validate 检查服务端点是否可用于建立连接。
func (e Endpoint) Validate() error {
	if strings.TrimSpace(e.Host) == "" {
		return fmt.Errorf("%w: endpoint host is required", ErrInvalidConfig)
	}
	if e.Port < 1 || e.Port > 65535 {
		return fmt.Errorf("%w: endpoint port must be between 1 and 65535", ErrInvalidConfig)
	}
	switch e.TLSMode {
	case TLSModePlain, TLSModeSTARTTLS, TLSModeImplicit:
		return nil
	default:
		return fmt.Errorf("%w: unsupported TLS mode %q", ErrInvalidConfig, e.TLSMode)
	}
}

// ProviderName 表示 MailKit 内置邮箱服务商。
type ProviderName string

const (
	// ProviderGmail 表示 Gmail 或 Google Workspace。
	ProviderGmail ProviderName = "gmail"
	// ProviderMicrosoft 表示 Outlook.com 或 Microsoft 365。
	ProviderMicrosoft ProviderName = "microsoft"
	// ProviderQQ 表示 QQ 邮箱。
	ProviderQQ ProviderName = "qq"
	// ProviderTencentExmail 表示腾讯企业邮箱。
	ProviderTencentExmail ProviderName = "tencent_exmail"
	// ProviderNetEase163 表示网易 163 邮箱。
	ProviderNetEase163 ProviderName = "netease_163"
	// ProviderNetEase126 表示网易 126 邮箱。
	ProviderNetEase126 ProviderName = "netease_126"
)

// ProviderProfile 描述服务商的 SMTP、IMAP 和能力默认值。
type ProviderProfile struct {
	Name           string     // Name 是服务商配置名称。
	SMTP           Endpoint   // SMTP 是邮件发送端点。
	IMAP           Endpoint   // IMAP 是邮件接收端点。
	AuthModes      []AuthMode // AuthModes 是服务商支持的认证方式。
	PreferIMAPIdle bool       // PreferIMAPIdle 表示优先使用 IMAP IDLE。
}

// Validate 检查服务商配置是否完整。
func (p ProviderProfile) Validate() error {
	if strings.TrimSpace(p.Name) == "" {
		return fmt.Errorf("%w: provider name is required", ErrInvalidConfig)
	}
	if err := p.SMTP.Validate(); err != nil {
		return fmt.Errorf("provider SMTP: %w", err)
	}
	if err := p.IMAP.Validate(); err != nil {
		return fmt.Errorf("provider IMAP: %w", err)
	}
	if len(p.AuthModes) == 0 {
		return fmt.Errorf("%w: provider auth modes are required", ErrInvalidConfig)
	}
	for _, mode := range p.AuthModes {
		if mode != AuthModePassword && mode != AuthModeXOAUTH2 {
			return fmt.Errorf("%w: unsupported provider auth mode %q", ErrInvalidConfig, mode)
		}
	}
	return nil
}

// SupportsAuth 判断服务商是否声明支持指定认证方式。
func (p ProviderProfile) SupportsAuth(mode AuthMode) bool {
	for _, supported := range p.AuthModes {
		if supported == mode {
			return true
		}
	}
	return false
}

// BuiltinProvider 返回内置邮箱服务商配置的独立副本。
// @param name ProviderName 内置服务商名称
// @return ProviderProfile 服务商配置
// @return error 获取失败信息
func BuiltinProvider(name ProviderName) (ProviderProfile, error) {
	profile, ok := builtinProviders[name]
	if !ok {
		return ProviderProfile{}, fmt.Errorf("%w: unknown provider %q", ErrInvalidConfig, name)
	}
	profile.AuthModes = append([]AuthMode(nil), profile.AuthModes...)
	return profile, nil
}

var builtinProviders = map[ProviderName]ProviderProfile{
	ProviderGmail: {
		Name:           "Gmail",
		SMTP:           Endpoint{Host: "smtp.gmail.com", Port: 465, TLSMode: TLSModeImplicit},
		IMAP:           Endpoint{Host: "imap.gmail.com", Port: 993, TLSMode: TLSModeImplicit},
		AuthModes:      []AuthMode{AuthModeXOAUTH2, AuthModePassword},
		PreferIMAPIdle: true,
	},
	ProviderMicrosoft: {
		Name:           "Microsoft 365 / Outlook",
		SMTP:           Endpoint{Host: "smtp.office365.com", Port: 587, TLSMode: TLSModeSTARTTLS},
		IMAP:           Endpoint{Host: "outlook.office365.com", Port: 993, TLSMode: TLSModeImplicit},
		AuthModes:      []AuthMode{AuthModeXOAUTH2},
		PreferIMAPIdle: true,
	},
	ProviderQQ: {
		Name:           "QQ Mail",
		SMTP:           Endpoint{Host: "smtp.qq.com", Port: 465, TLSMode: TLSModeImplicit},
		IMAP:           Endpoint{Host: "imap.qq.com", Port: 993, TLSMode: TLSModeImplicit},
		AuthModes:      []AuthMode{AuthModePassword},
		PreferIMAPIdle: true,
	},
	ProviderTencentExmail: {
		Name:           "Tencent Exmail",
		SMTP:           Endpoint{Host: "smtp.exmail.qq.com", Port: 465, TLSMode: TLSModeImplicit},
		IMAP:           Endpoint{Host: "imap.exmail.qq.com", Port: 993, TLSMode: TLSModeImplicit},
		AuthModes:      []AuthMode{AuthModePassword},
		PreferIMAPIdle: true,
	},
	ProviderNetEase163: {
		Name:           "NetEase 163 Mail",
		SMTP:           Endpoint{Host: "smtp.163.com", Port: 465, TLSMode: TLSModeImplicit},
		IMAP:           Endpoint{Host: "imap.163.com", Port: 993, TLSMode: TLSModeImplicit},
		AuthModes:      []AuthMode{AuthModePassword},
		PreferIMAPIdle: true,
	},
	ProviderNetEase126: {
		Name:           "NetEase 126 Mail",
		SMTP:           Endpoint{Host: "smtp.126.com", Port: 465, TLSMode: TLSModeImplicit},
		IMAP:           Endpoint{Host: "imap.126.com", Port: 993, TLSMode: TLSModeImplicit},
		AuthModes:      []AuthMode{AuthModePassword},
		PreferIMAPIdle: true,
	},
}
