package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

type fileWrite struct {
	path       string
	payload    []byte
	mode       os.FileMode // 0 表示保留原文件权限，新文件使用 0644。
	verifyJSON bool
	encode     func(io.Writer) error
}

// pending 保留本次写入前的快照，回滚不依赖可能来自历史操作的 .bak。
type pending struct {
	fileWrite
	tmp        string
	before     string
	existed    bool
	size       int64
	committed  bool
	restoreErr bool
	readback   func(pending) error
}

// ErrCommitUnconfirmed 表示文件已替换但回滚失败，磁盘可能保留新数据。
// 调用方必须按已提交处理，不能释放与写入关联的一次性凭证。
var ErrCommitUnconfirmed = errors.New("写入回滚失败，磁盘可能保留新数据")

// errRewritePrepared 表示提交前钩子修改了数据，调用方需要重新准备写入。
var errRewritePrepared = errors.New("提交前数据已变化，需要重新准备写入")

func nowUnix() int64 { return time.Now().Unix() }

// EncodePretty 生成 PHP JSON_PRETTY_PRINT|UNESCAPED_SLASHES|UNESCAPED_UNICODE 的等价输出：
// 4 空格缩进、不转义 `/` 与 `<>&`、末尾无换行。
func EncodePretty(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "    ")
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// EncodeCompact 生成 HTTP 响应用的紧凑 JSON（不转义 `/` 与 HTML 字符）。
func EncodeCompact(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// WriteFileAtomic 是单文件安全写入入口；调用方负责持有该文件的操作锁。
// mode 为 0 时保留权限；verifyJSON 为 true 时拒绝非法或 null JSON。
func WriteFileAtomic(path string, payload []byte, mode os.FileMode, verifyJSON bool) error {
	return writeFilesAtomic(context.Background(), []fileWrite{{path: path, payload: payload, mode: mode, verifyJSON: verifyJSON}})
}

func writeFilesAtomic(ctx context.Context, writes []fileWrite) error {
	return writeFilesAtomicHook(ctx, writes, nil)
}

// writeFilesAtomicHook 在全部临时文件与备份就绪后、首次替换前调用一次 beforeCommit。
// 钩子返回错误则放弃提交；返回 true 则清理已准备文件并返回 errRewritePrepared。
func writeFilesAtomicHook(ctx context.Context, writes []fileWrite, beforeCommit func() (bool, error)) error {
	prepared, err := prepareWrites(ctx, writes)
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			cleanupPrepared(prepared)
		}
	}()
	if beforeCommit != nil {
		changed, hookErr := beforeCommit()
		if hookErr != nil {
			return hookErr
		}
		if changed {
			return errRewritePrepared
		}
	}
	cleanup = false
	return commitWrites(ctx, prepared)
}

// prepareWrites 在替换任何目标前完成快照、备份和临时文件的落盘。
func prepareWrites(ctx context.Context, writes []fileWrite) (prepared []pending, err error) {
	defer func() {
		if err != nil {
			cleanupPrepared(prepared)
		}
	}()
	seen := make(map[string]bool, len(writes))
	for _, write := range writes {
		if err := ctx.Err(); err != nil {
			return prepared, err
		}
		if seen[write.path] {
			return prepared, fmt.Errorf("重复的写入路径: %s", write.path)
		}
		seen[write.path] = true
		if write.verifyJSON && (!json.Valid(write.payload) || bytes.Equal(bytes.TrimSpace(write.payload), []byte("null"))) {
			return prepared, fmt.Errorf("待写入 JSON 无效: %s", write.path)
		}
		if err := os.MkdirAll(filepath.Dir(write.path), 0o755); err != nil {
			return prepared, fmt.Errorf("无法创建数据目录: %w", err)
		}
		p := pending{fileWrite: write, readback: verifyFile}
		originalMode := os.FileMode(0o644)
		info, statErr := os.Stat(write.path)
		if statErr == nil {
			p.existed = true
			originalMode = info.Mode().Perm()
		} else if !os.IsNotExist(statErr) {
			return prepared, statErr
		}
		if p.mode == 0 {
			p.mode = originalMode
		}
		staged := &stageWriter{ctx: ctx}
		if err := writeTempFile(p.path+".go.tmp-pending", p.mode, func(file io.Writer) error {
			staged.dst = file
			if write.encode != nil {
				return write.encode(staged)
			}
			_, err := staged.Write(write.payload)
			return err
		}); err != nil {
			return prepared, err
		}
		p.tmp, p.size = p.path+".go.tmp-pending", staged.size
		prepared = append(prepared, p)
		if p.existed {
			before := p.path + ".go.tmp-before"
			if err := writeTempFile(before, originalMode, copyFile(ctx, p.path)); err != nil {
				return prepared, fmt.Errorf("写入事务快照失败: %w", err)
			}
			prepared[len(prepared)-1].before = before
			backupTmp := p.path + ".bak.go.tmp-pending"
			err := writeTempFile(backupTmp, 0o600, copyFile(ctx, before))
			if err != nil {
				return prepared, err
			}
			if err := renameTemp(ctx, backupTmp, p.path+".bak"); err != nil {
				_ = os.Remove(backupTmp)
				return prepared, fmt.Errorf("备份失败: %w", err)
			}
			if err := syncParent(p.path); err != nil {
				return prepared, fmt.Errorf("同步备份目录失败: %w", err)
			}
		}
	}
	return prepared, nil
}

// commitWrites 依次替换并回读，任一步失败都恢复本次已提交文件。
// 多文件替换之间有可见窗口，此处保证的是同步错误回滚。
func commitWrites(ctx context.Context, prepared []pending) error {
	defer cleanupPrepared(prepared)
	if err := ctx.Err(); err != nil {
		return err
	}
	for i, p := range prepared {
		if err := renameTemp(ctx, p.tmp, p.path); err != nil {
			return joinRollback(err, rollbackWrites(prepared[:i]))
		}
		// 首次替换之后，完成提交或回滚，避免取消留下只提交了一半的事务。
		ctx = context.Background()
		prepared[i].committed = true
		if err := p.readback(p); err != nil {
			return joinRollback(fmt.Errorf("写入验证失败: %s: %w", p.path, err), rollbackWrites(prepared[:i+1]))
		}
		if err := syncParent(p.path); err != nil {
			return joinRollback(fmt.Errorf("同步数据目录失败: %s: %w", p.path, err), rollbackWrites(prepared[:i+1]))
		}
	}
	return nil
}

func joinRollback(cause, rollback error) error {
	if rollback != nil {
		return errors.Join(cause, rollback, ErrCommitUnconfirmed)
	}
	return errors.Join(cause, rollback)
}

func rollbackWrites(committed []pending) error {
	var failures []error
	for i := len(committed) - 1; i >= 0; i-- {
		p := committed[i]
		var err error
		if !p.existed {
			err = os.Remove(p.path)
			if os.IsNotExist(err) {
				err = nil
			}
		} else {
			err = renameTemp(context.Background(), p.before, p.path)
		}
		if err == nil {
			err = syncParent(p.path)
		}
		if err != nil {
			committed[i].restoreErr = true
			failures = append(failures, fmt.Errorf("回滚失败: %s（写入前快照保留在 %s）: %w", p.path, p.before, err))
		}
	}
	return errors.Join(failures...)
}

func cleanupPrepared(prepared []pending) {
	for _, p := range prepared {
		if !p.committed {
			_ = os.Remove(p.tmp)
		}
		if p.before != "" && !p.restoreErr {
			_ = os.Remove(p.before)
		}
	}
}

type stageWriter struct {
	dst  io.Writer
	ctx  context.Context
	size int64
}

func (s *stageWriter) Write(buf []byte) (int, error) {
	if err := s.ctx.Err(); err != nil {
		return 0, err
	}
	if int64(len(buf)) > MaxDataBytes-s.size {
		return 0, fmt.Errorf("待写入文件超过 %d 字节", MaxDataBytes)
	}
	n, err := s.dst.Write(buf)
	s.size += int64(n)
	return n, err
}

func copyFile(ctx context.Context, path string) func(io.Writer) error {
	return func(dst io.Writer) error {
		file, err := openFileWithRetry(path)
		if err != nil {
			return err
		}
		defer file.Close()
		_, err = io.Copy(&stageWriter{dst: dst, ctx: ctx}, file)
		return err
	}
}

func verifyFile(p pending) error {
	file, err := openFileWithRetry(p.path)
	if err != nil {
		return err
	}
	defer file.Close()
	var expected io.Reader
	if p.encode != nil {
		reader, writer := io.Pipe()
		defer reader.Close()
		go func() {
			writer.CloseWithError(p.encode(writer))
		}()
		expected = reader
	} else {
		expected = bytes.NewReader(p.payload)
	}
	actual := io.LimitReader(file, MaxDataBytes+1)
	expected = io.LimitReader(expected, MaxDataBytes+1)
	actualBuffer, expectedBuffer := make([]byte, 32*1024), make([]byte, 32*1024)
	for {
		actualCount, actualErr := io.ReadFull(actual, actualBuffer)
		expectedCount, expectedErr := io.ReadFull(expected, expectedBuffer)
		if actualCount != expectedCount || !bytes.Equal(actualBuffer[:actualCount], expectedBuffer[:expectedCount]) {
			return errors.New("回读内容与写入内容不一致")
		}
		if actualErr == io.EOF || actualErr == io.ErrUnexpectedEOF {
			if expectedErr == io.EOF || expectedErr == io.ErrUnexpectedEOF {
				return nil
			}
			return errors.New("回读内容与写入内容不一致")
		}
		if actualErr != nil {
			return actualErr
		}
		if expectedErr != nil && expectedErr != io.EOF && expectedErr != io.ErrUnexpectedEOF {
			return expectedErr
		}
	}
}

// writeTempFile 在调用方持有目标写锁时使用固定的同目录临时名。
// 进程退出后，下一次写入会清理该目标遗留的临时文件。
func writeTempFile(tmp string, mode os.FileMode, write func(io.Writer) error) error {
	flags := os.O_WRONLY | os.O_CREATE | os.O_EXCL
	f, err := os.OpenFile(tmp, flags, 0o600)
	if os.IsExist(err) {
		info, statErr := os.Lstat(tmp)
		if statErr == nil && info.Mode().IsRegular() {
			if removeErr := os.Remove(tmp); removeErr != nil {
				return fmt.Errorf("无法清理遗留临时文件: %w", removeErr)
			}
			f, err = os.OpenFile(tmp, flags, 0o600)
		}
	}
	if err != nil {
		return fmt.Errorf("创建临时文件失败: %w", err)
	}
	if err = write(f); err == nil {
		err = f.Chmod(mode)
	}
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err = errors.Join(err, closeErr); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("写入临时文件失败: %w", err)
	}
	return nil
}

// renameTemp 仅重试操作系统报告的暂时性共享冲突。
func renameTemp(ctx context.Context, tmp, path string) error {
	var err error
	for i := 0; i < 20; i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err = replaceFile(tmp, path); err == nil {
			return nil
		}
		if !retryReplace(err) || i == 19 {
			break
		}
		timer := time.NewTimer(time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return fmt.Errorf("rename 失败: %s → %s: %w", tmp, path, err)
}
