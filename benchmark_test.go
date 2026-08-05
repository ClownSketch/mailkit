package mailkit

import (
	"bytes"
	"context"
	"fmt"
	"testing"
)

// BenchmarkMemoryCursorStoreLoadParallel 测量高并发游标读取开销。
func BenchmarkMemoryCursorStoreLoadParallel(b *testing.B) {
	store := NewMemoryCursorStore()
	key := CursorKey{AccountID: "benchmark", Mailbox: "INBOX"}
	if err := store.Save(context.Background(), Cursor{Key: key, UIDValidity: 1, LastUID: 100}); err != nil {
		b.Fatalf("seed cursor: %v", err)
	}
	b.ReportAllocs()
	b.RunParallel(func(parallel *testing.PB) {
		for parallel.Next() {
			_, _, _ = store.Load(context.Background(), key)
		}
	})
}

// BenchmarkHubStatusParallel 测量多调用方并发读取账号状态的开销。
func BenchmarkHubStatusParallel(b *testing.B) {
	hub, err := newHub(HubConfig{
		Handler: MessageHandlerFunc(func(context.Context, ReceivedMessage) ProcessResult { return CommitMessage() }),
	}, &fakeMailboxFactory{openFunc: func(MailboxConfig) (monitoredMailbox, error) {
		return newFakeMonitoredMailbox(1), nil
	}})
	if err != nil {
		b.Fatalf("new hub: %v", err)
	}
	if err := hub.Register(testAccountConfig("benchmark")); err != nil {
		b.Fatalf("register account: %v", err)
	}
	b.Cleanup(func() { _ = hub.Close(context.Background()) })
	b.ReportAllocs()
	b.RunParallel(func(parallel *testing.PB) {
		for parallel.Next() {
			_, _ = hub.Status("benchmark")
		}
	})
}

// BenchmarkParseMIMEMessage 测量普通文本邮件的 MIME 标准化开销。
func BenchmarkParseMIMEMessage(b *testing.B) {
	raw := []byte(fmt.Sprintf(
		"From: sender@example.com\r\nTo: receiver@example.com\r\nSubject: benchmark\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n%s",
		bytes.Repeat([]byte("x"), 4<<10),
	))
	options := FetchOptions{IncludeBody: true, MaxMessageBytes: 1 << 20, MaxAttachmentBytes: 1 << 20}
	b.ReportAllocs()
	b.SetBytes(int64(len(raw)))
	for index := 0; index < b.N; index++ {
		message := ReceivedMessage{}
		parseMIMEMessage(&message, bytes.NewReader(raw), options)
		if message.ParseError != nil {
			b.Fatalf("parse MIME: %v", message.ParseError)
		}
	}
}
