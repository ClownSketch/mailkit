package mailkit

import (
	"context"
	"errors"
	"sync"
	"testing"
)

// TestMemoryCursorStoreMonotonic 验证同一 UID 命名空间的游标不能倒退。
func TestMemoryCursorStoreMonotonic(t *testing.T) {
	store := NewMemoryCursorStore()
	key := CursorKey{AccountID: "mail-1", Mailbox: "INBOX"}
	if err := store.Save(context.Background(), Cursor{Key: key, UIDValidity: 10, LastUID: 20}); err != nil {
		t.Fatalf("save initial cursor: %v", err)
	}
	if err := store.Save(context.Background(), Cursor{Key: key, UIDValidity: 10, LastUID: 19}); !errors.Is(err, ErrCursorConflict) {
		t.Fatalf("expected cursor conflict, got %v", err)
	}
	if err := store.Save(context.Background(), Cursor{Key: key, UIDValidity: 11, LastUID: 1}); err != nil {
		t.Fatalf("replace cursor after UIDValidity change: %v", err)
	}
}

// TestMemoryCursorStoreConcurrentSave 验证并发保存不会产生数据竞争或进度倒退。
func TestMemoryCursorStoreConcurrentSave(t *testing.T) {
	store := NewMemoryCursorStore()
	key := CursorKey{AccountID: "mail-1", Mailbox: "INBOX"}
	var wait sync.WaitGroup
	for uid := uint32(1); uid <= 100; uid++ {
		wait.Add(1)
		go func(value uint32) {
			defer wait.Done()
			_ = store.Save(context.Background(), Cursor{Key: key, UIDValidity: 1, LastUID: value})
		}(uid)
	}
	wait.Wait()
	cursor, ok, err := store.Load(context.Background(), key)
	if err != nil {
		t.Fatalf("load cursor: %v", err)
	}
	if !ok || cursor.LastUID != 100 {
		t.Fatalf("expected UID 100, got %+v, found=%v", cursor, ok)
	}
}
