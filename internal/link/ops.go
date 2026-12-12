package link

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/UeCook/Short_NURL/internal/fslock"
)

// opLock 分别为短码和 URL 使用 4096 个固定锁槽，文件保留以避免更换 inode。
type opLock struct {
	unlock fslock.Unlock
}

func acquireOpLock(storePath, identity string) (*opLock, error) {
	dir := filepath.Join(filepath.Dir(storePath), ".operations")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	unlock, err := fslock.Acquire(filepath.Join(dir, opLockName(identity)), false)
	if err != nil {
		return nil, err
	}
	return &opLock{unlock: unlock}, nil
}

// opLockName 返回操作锁的文件名；批次按此名称复用同一把锁。
func opLockName(identity string) string {
	namespace, _, _ := strings.Cut(identity, ":")
	return fmt.Sprintf("%s-%03x.lock", namespace, slotNumber(identity))
}

func slotNumber(identity string) uint32 {
	const offset uint32 = 2166136261
	const prime uint32 = 16777619
	value := offset
	for index := 0; index < len(identity); index++ {
		value ^= uint32(identity[index])
		value *= prime
	}
	return value & 0xfff
}

func lockFailure(err error) BizResponse {
	if errors.Is(err, fslock.ErrNotAcquired) {
		return Error("operation_in_progress", "有其他操作占用存储锁，请稍后重试", 409)
	}
	slog.Error("[link] 无法打开操作锁", "err", err)
	return Error("write_failed", "服务器内部错误", 500)
}

func (l *opLock) release() {
	if l == nil || l.unlock == nil {
		return
	}
	_ = l.unlock()
	l.unlock = nil
}
