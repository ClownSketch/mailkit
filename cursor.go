package mailkit

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// CursorKey 唯一标识一个账号下的邮箱目录。
type CursorKey struct {
	AccountID string // AccountID 是调用方定义的账号标识。
	Mailbox   string // Mailbox 是 IMAP 邮箱目录。
}

// Cursor 保存一个邮箱目录已经完成业务处理的进度。
type Cursor struct {
	Key         CursorKey // Key 是游标所属账号和邮箱目录。
	UIDValidity uint32    // UIDValidity 标识当前 UID 命名空间。
	LastUID     uint32    // LastUID 是最后已经提交的邮件 UID。
	UpdatedAt   time.Time // UpdatedAt 是游标更新时间。
}

// CursorStore 保存 Hub 的邮件消费进度。
//
// 自定义实现必须保证同一 UIDValidity 下的 LastUID 只能向前推进。
type CursorStore interface {
	// Load 读取指定账号和邮箱目录的游标。
	Load(ctx context.Context, key CursorKey) (Cursor, bool, error)
	// Save 保存游标，并拒绝同一 UIDValidity 下的倒退更新。
	Save(ctx context.Context, cursor Cursor) error
	// Delete 删除指定账号和邮箱目录的游标。
	Delete(ctx context.Context, key CursorKey) error
}

// MemoryCursorStore 提供线程安全的进程内游标存储。
//
// 它适合测试和单进程临时任务。生产环境多节点部署应由应用实现 MySQL
// 或 Redis CursorStore，并同时负责账号的分布式归属。
type MemoryCursorStore struct {
	mu      sync.RWMutex
	cursors map[CursorKey]Cursor
}

// NewMemoryCursorStore 创建进程内游标存储。
func NewMemoryCursorStore() *MemoryCursorStore {
	return &MemoryCursorStore{cursors: make(map[CursorKey]Cursor)}
}

// Load 读取指定游标。
func (s *MemoryCursorStore) Load(ctx context.Context, key CursorKey) (Cursor, bool, error) {
	if err := ctx.Err(); err != nil {
		return Cursor{}, false, err
	}
	if err := validateCursorKey(key); err != nil {
		return Cursor{}, false, err
	}
	s.mu.RLock()
	cursor, ok := s.cursors[key]
	s.mu.RUnlock()
	return cursor, ok, nil
}

// Save 保存游标，并阻止旧会话覆盖较新的处理进度。
func (s *MemoryCursorStore) Save(ctx context.Context, cursor Cursor) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validateCursorKey(cursor.Key); err != nil {
		return err
	}
	if cursor.UIDValidity == 0 {
		return fmt.Errorf("%w: UIDValidity must be greater than zero", ErrInvalidConfig)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	current, ok := s.cursors[cursor.Key]
	if ok && current.UIDValidity == cursor.UIDValidity && cursor.LastUID < current.LastUID {
		return ErrCursorConflict
	}
	if cursor.UpdatedAt.IsZero() {
		cursor.UpdatedAt = time.Now()
	}
	s.cursors[cursor.Key] = cursor
	return nil
}

// Delete 删除指定游标。
func (s *MemoryCursorStore) Delete(ctx context.Context, key CursorKey) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validateCursorKey(key); err != nil {
		return err
	}
	s.mu.Lock()
	delete(s.cursors, key)
	s.mu.Unlock()
	return nil
}

// validateCursorKey 检查游标主键是否完整。
func validateCursorKey(key CursorKey) error {
	if key.AccountID == "" || key.Mailbox == "" {
		return fmt.Errorf("%w: cursor account ID and mailbox are required", ErrInvalidConfig)
	}
	return nil
}
