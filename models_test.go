package mailkit

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
)

// TestTemporaryDependencyError 验证网络型凭证依赖错误会保留重试语义。
func TestTemporaryDependencyError(t *testing.T) {
	networkErr := &net.DNSError{Err: "temporary resolver failure", IsTemporary: true}
	if !temporaryDependencyError(networkErr) {
		t.Fatal("network dependency error was not classified as temporary")
	}
	if temporaryDependencyError(errors.New("invalid refresh token")) {
		t.Fatal("ordinary dependency error was classified as temporary")
	}
}

// TestTLSConfigForEndpoint 验证 TLS 默认值完整且不会修改调用方配置。
func TestTLSConfigForEndpoint(t *testing.T) {
	source := &tls.Config{}
	result := tlsConfigForEndpoint(Endpoint{Host: "mail.example.com"}, source)
	if result == source {
		t.Fatal("TLS config was not cloned")
	}
	if result.ServerName != "mail.example.com" || result.MinVersion != tls.VersionTLS12 {
		t.Fatalf("unexpected TLS defaults: server=%q min=%d", result.ServerName, result.MinVersion)
	}
	if source.ServerName != "" || source.MinVersion != 0 {
		t.Fatalf("source TLS config was mutated: %+v", source)
	}
}

// TestAccountConfigValidateDefaults 验证公开校验方法接受由库补齐的零值运行参数。
func TestAccountConfigValidateDefaults(t *testing.T) {
	config := AccountConfig{
		ID:       "mail-account-01",
		Endpoint: Endpoint{Host: "imap.example.com", Port: 993, TLSMode: TLSModeImplicit},
		Auth:     PasswordAuth("user@example.com", "password"),
	}
	if err := config.Validate(); err != nil {
		t.Fatalf("validate account defaults: %v", err)
	}
}

// TestBuiltinProviderReturnsCopy 验证调用方不能修改内置服务商配置。
func TestBuiltinProviderReturnsCopy(t *testing.T) {
	first, err := BuiltinProvider(ProviderGmail)
	if err != nil {
		t.Fatalf("load Gmail profile: %v", err)
	}
	first.AuthModes[0] = AuthModePassword
	second, err := BuiltinProvider(ProviderGmail)
	if err != nil {
		t.Fatalf("reload Gmail profile: %v", err)
	}
	if second.AuthModes[0] != AuthModeXOAUTH2 {
		t.Fatalf("built-in profile was mutated: %+v", second.AuthModes)
	}
}

// TestAuthValidation 验证密码和 XOAUTH2 认证的必要参数。
func TestAuthValidation(t *testing.T) {
	if err := PasswordAuth("user@example.com", "secret").validate(); err != nil {
		t.Fatalf("valid password auth: %v", err)
	}
	if err := OAuth2Auth("user@example.com", TokenSourceFunc(func(context.Context) (string, error) {
		return "token", nil
	})).validate(); err != nil {
		t.Fatalf("valid OAuth2 auth: %v", err)
	}
	if err := PasswordAuth("", "secret").validate(); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected invalid config, got %v", err)
	}
}

// TestOAuth2TokenSource 验证 OAuth2 认证按需读取并校验 Access Token。
func TestOAuth2TokenSource(t *testing.T) {
	var calls int
	auth := OAuth2Auth("user@example.com", TokenSourceFunc(func(context.Context) (string, error) {
		calls++
		return "access-token", nil
	}))
	token, err := auth.token(context.Background())
	if err != nil || token != "access-token" || calls != 1 {
		t.Fatalf("token=%q calls=%d err=%v", token, calls, err)
	}
	emptyAuth := OAuth2Auth("user@example.com", TokenSourceFunc(func(context.Context) (string, error) {
		return "", nil
	}))
	if _, err := emptyAuth.token(context.Background()); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("empty token error = %v, want invalid config", err)
	}
}

// TestAuthFormattingDoesNotExposeSecrets 验证常用格式化方式不会输出邮箱密码。
func TestAuthFormattingDoesNotExposeSecrets(t *testing.T) {
	auth := PasswordAuth("user@example.com", "top-secret-password")
	for _, formatted := range []string{
		fmt.Sprintf("%v", auth),
		fmt.Sprintf("%+v", auth),
		fmt.Sprintf("%#v", auth),
		fmt.Sprintf("%v", SenderConfig{Auth: auth}),
		fmt.Sprintf("%+v", SenderConfig{Auth: auth}),
		fmt.Sprintf("%#v", SenderConfig{Auth: auth}),
	} {
		if strings.Contains(formatted, "top-secret-password") {
			t.Fatalf("formatted auth exposed password: %s", formatted)
		}
	}
}

// TestBuiltinProvidersValidate 验证全部内置服务商端点和认证声明有效。
func TestBuiltinProvidersValidate(t *testing.T) {
	providers := []ProviderName{
		ProviderGmail,
		ProviderMicrosoft,
		ProviderQQ,
		ProviderTencentExmail,
		ProviderNetEase163,
		ProviderNetEase126,
	}
	for _, name := range providers {
		provider, err := BuiltinProvider(name)
		if err != nil {
			t.Fatalf("load provider %s: %v", name, err)
		}
		if err := provider.Validate(); err != nil {
			t.Fatalf("validate provider %s: %v", name, err)
		}
	}
	microsoft, _ := BuiltinProvider(ProviderMicrosoft)
	if !microsoft.SupportsAuth(AuthModeXOAUTH2) || microsoft.SupportsAuth(AuthModePassword) {
		t.Fatalf("unexpected Microsoft auth modes: %+v", microsoft.AuthModes)
	}
}

// TestOutgoingMessageValidation 验证发送邮件的最小字段约束。
func TestOutgoingMessageValidation(t *testing.T) {
	message := OutgoingMessage{
		From: Address{Email: "sender@example.com"},
		To:   []Address{{Email: "receiver@example.com"}},
		Text: "hello",
	}
	if err := message.Validate(); err != nil {
		t.Fatalf("valid message: %v", err)
	}
	message.To = nil
	if err := message.Validate(); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected recipient validation error, got %v", err)
	}
}

// TestOutgoingMessageRejectsHeaderInjection 验证自定义邮件头不能注入新行。
func TestOutgoingMessageRejectsHeaderInjection(t *testing.T) {
	message := OutgoingMessage{
		From:    Address{Email: "sender@example.com"},
		To:      []Address{{Email: "receiver@example.com"}},
		Text:    "hello",
		Headers: map[string][]string{"X-Request-ID": {"safe\r\nBcc: hidden@example.com"}},
	}
	if err := message.Validate(); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("header injection error = %v, want invalid config", err)
	}
	message.Headers = map[string][]string{"Bad:Header": {"value"}}
	if err := message.Validate(); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("invalid header name error = %v, want invalid config", err)
	}
	message.Headers = map[string][]string{"Subject": {"override"}}
	if err := message.Validate(); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("reserved header error = %v, want invalid config", err)
	}
}

// TestOutgoingMessageRejectsUnsafeAttachments 验证附件头字段和内容源不会绕过安全校验。
func TestOutgoingMessageRejectsUnsafeAttachments(t *testing.T) {
	base := OutgoingMessage{
		From: Address{Email: "sender@example.com"},
		To:   []Address{{Email: "receiver@example.com"}},
		Text: "hello",
	}
	tests := []Attachment{
		{Filename: "safe.txt\r\nBcc: hidden@example.com", Source: func() (io.ReadCloser, error) { return nil, nil }},
		{Filename: "safe.txt", ContentID: "image\r\nX-Test: value", Source: func() (io.ReadCloser, error) { return nil, nil }},
		{Filename: "safe.txt", ContentType: "text/plain\r\nX-Test: value", Source: func() (io.ReadCloser, error) { return nil, nil }},
	}
	for index, attachment := range tests {
		message := base
		message.Attachments = []Attachment{attachment}
		if err := message.Validate(); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("unsafe attachment %d error = %v, want invalid config", index, err)
		}
	}
}

// TestBuildSMTPMessageRejectsNilAttachmentReader 验证异常附件源返回明确错误而不是触发 panic。
func TestBuildSMTPMessageRejectsNilAttachmentReader(t *testing.T) {
	message := OutgoingMessage{
		From: Address{Email: "sender@example.com"},
		To:   []Address{{Email: "receiver@example.com"}},
		Text: "hello",
		Attachments: []Attachment{{
			Filename: "empty.txt",
			Source:   func() (io.ReadCloser, error) { return nil, nil },
		}},
	}
	if err := message.Validate(); err != nil {
		t.Fatalf("validate message: %v", err)
	}
	if _, _, err := buildSMTPMessage(message); err == nil {
		t.Fatal("build message accepted a nil attachment reader")
	}
}

// TestSearchQueryRejectsHeaderInjection 验证 IMAP Header 查询拒绝协议换行。
func TestSearchQueryRejectsHeaderInjection(t *testing.T) {
	query := SearchQuery{Headers: map[string]string{"X-Trace": "safe\r\nUID SEARCH ALL"}}
	if err := query.Validate(); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("search header injection error = %v, want invalid config", err)
	}
}
