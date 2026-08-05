package mailkit

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

// TestParseMIMEMessage 验证多正文、编码主题和附件解析。
func TestParseMIMEMessage(t *testing.T) {
	raw := strings.Join([]string{
		"From: Sender <sender@example.com>",
		"To: receiver@example.com",
		"Subject: =?UTF-8?B?5rWL6K+V6YKu5Lu2?=",
		"Message-ID: <message-1@example.com>",
		"MIME-Version: 1.0",
		"Content-Type: multipart/mixed; boundary=outer",
		"",
		"--outer",
		"Content-Type: multipart/alternative; boundary=inner",
		"",
		"--inner",
		"Content-Type: text/plain; charset=utf-8",
		"",
		"plain body",
		"--inner",
		"Content-Type: text/html; charset=utf-8",
		"",
		"<p>html body</p>",
		"--inner--",
		"--outer",
		"Content-Type: text/plain; name=note.txt",
		"Content-Disposition: attachment; filename=note.txt",
		"",
		"attachment body",
		"--outer--",
		"",
	}, "\r\n")
	message := ReceivedMessage{}
	parseMIMEMessage(&message, bytes.NewBufferString(raw), FetchOptions{
		IncludeBody:        true,
		IncludeAttachments: true,
		MaxMessageBytes:    1 << 20,
		MaxAttachmentBytes: 1 << 20,
	})
	if message.ParseError != nil {
		t.Fatalf("parse MIME message: %v", message.ParseError)
	}
	if message.Text != "plain body" || message.HTML != "<p>html body</p>" {
		t.Fatalf("unexpected body: text=%q html=%q", message.Text, message.HTML)
	}
	if len(message.Attachments) != 1 || string(message.Attachments[0].Data) != "attachment body" {
		t.Fatalf("unexpected attachments: %+v", message.Attachments)
	}
	if message.Headers["Subject"][0] != "测试邮件" {
		t.Fatalf("subject was not decoded: %+v", message.Headers["Subject"])
	}
}

// TestParseMIMEMessageAttachmentLimit 验证超大附件只保留元数据。
func TestParseMIMEMessageAttachmentLimit(t *testing.T) {
	raw := "MIME-Version: 1.0\r\n" +
		"Content-Type: application/octet-stream; name=data.bin\r\n" +
		"Content-Disposition: attachment; filename=data.bin\r\n\r\n" +
		"0123456789"
	message := ReceivedMessage{}
	parseMIMEMessage(&message, bytes.NewBufferString(raw), FetchOptions{
		IncludeAttachments: true,
		MaxAttachmentBytes: 4,
	})
	if !errors.Is(message.ParseError, ErrMessageTooLarge) {
		t.Fatalf("expected attachment limit error, got %v", message.ParseError)
	}
	if len(message.Attachments) != 1 || message.Attachments[0].Data != nil || message.Attachments[0].Size != 10 {
		t.Fatalf("unexpected limited attachment: %+v", message.Attachments)
	}
}

// TestParseMIMEMessageStreamLimit 验证 MIME 流实际大小超过声明上限时仍受内存边界保护。
func TestParseMIMEMessageStreamLimit(t *testing.T) {
	raw := "Content-Type: text/plain; charset=utf-8\r\n\r\n" + strings.Repeat("x", 256)
	message := ReceivedMessage{}
	parseMIMEMessage(&message, bytes.NewBufferString(raw), FetchOptions{
		IncludeBody:     true,
		MaxMessageBytes: 64,
	})
	if !errors.Is(message.ParseError, ErrMessageTooLarge) {
		t.Fatalf("MIME stream limit error = %v, want ErrMessageTooLarge", message.ParseError)
	}
	if len(message.Text) > 65 {
		t.Fatalf("parsed text length = %d, want bounded content", len(message.Text))
	}
}

// TestXOAUTH2SASLClient 验证 XOAUTH2 首次认证载荷。
func TestXOAUTH2SASLClient(t *testing.T) {
	client := &xoauth2SASLClient{username: "user@example.com", token: "token-value"}
	mechanism, payload, err := client.Start()
	if err != nil {
		t.Fatalf("start XOAUTH2: %v", err)
	}
	if mechanism != "XOAUTH2" || string(payload) != "user=user@example.com\x01auth=Bearer token-value\x01\x01" {
		t.Fatalf("unexpected XOAUTH2 payload: %q %q", mechanism, payload)
	}
}

// FuzzParseMIMEMessage 验证畸形 MIME 输入不会触发 panic 或突破配置的读取边界。
func FuzzParseMIMEMessage(f *testing.F) {
	f.Add([]byte("Content-Type: text/plain\r\n\r\nhello"))
	f.Add([]byte("MIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=x\r\n\r\n--x--\r\n"))
	f.Add([]byte{0x00, 0xff, '\r', '\n'})
	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) > 1<<20 {
			t.Skip()
		}
		message := ReceivedMessage{}
		parseMIMEMessage(&message, bytes.NewReader(raw), FetchOptions{
			IncludeBody:        true,
			IncludeAttachments: true,
			MaxMessageBytes:    64 << 10,
			MaxAttachmentBytes: 16 << 10,
		})
		for _, attachment := range message.Attachments {
			if len(attachment.Data) > 16<<10 {
				t.Fatalf("attachment data exceeded limit: %d", len(attachment.Data))
			}
		}
	})
}
