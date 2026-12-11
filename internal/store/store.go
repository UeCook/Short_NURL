// Package store 实现 JSON 冷存储（perm.json / temp.json）与 keys.json 的安全写入。
//
// 数据格式：{"v":1, "at":"ISO8601", "d":{"code": {entry}, ...}}
// 写入协议：记录快照与 .bak → 写唯一临时文件 → fsync → rename → 回读 → 失败恢复本次快照。
package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"sync"

	"github.com/UeCook/Short_NURL/internal/fslock"
	"github.com/UeCook/Short_NURL/internal/isoutil"
)

// Data 是 `d` 字段的内容：code → entry。
type Data map[string]any

type envelope struct {
	V  int    `json:"v"`
	At string `json:"at"`
	D  Data   `json:"d"`
}

// Store 单个 JSON 数据文件。
type Store struct {
	path             string
	tz               string
	operation        chan struct{} // 串行化同一 Store 的完整持锁操作
	stateMu          sync.Mutex    // 保护 lock，包含未持锁时的状态检查
	lock             *locked
	snapshotMu       sync.Mutex
	snapshot         *Snapshot
	snapshotInfo     os.FileInfo
	snapshotKind     storeKind
	snapshotRevision uint64
}

// Snapshot 中的数据与短码顺序仅供查询，写事务始终独立解析可修改的数据。
type Snapshot struct {
	Data     Data
	Codes    []string
	urls     *urlIndex
	revision uint64
}

type storeKind int

const (
	permanentStore storeKind = iota
	temporaryStore
)

type locked struct {
	unlock fslock.Unlock
}

// New 构造 Store；目录在获取写锁时创建。
func New(path, tz string) *Store {
	if path != "" {
		path = filepath.Clean(path)
	}
	return &Store{path: path, tz: tz, operation: make(chan struct{}, 1)}
}

func NewTemporary(path, tz string) *Store {
	storage := New(path, tz)
	storage.snapshotKind = temporaryStore
	return storage
}

// Path 返回数据文件路径。
func (s *Store) Path() string { return s.path }

// Read 读取 `d`（不加锁）。
func (s *Store) Read() (Data, error) {
	data, _, err := s.read()
	return data, err
}

func (s *Store) read() (Data, os.FileInfo, error) {
	file, err := openFileWithRetry(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return Data{}, nil, nil
		}
		return nil, nil, fmt.Errorf("数据文件读取失败: %s: %w", s.path, err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > MaxDataBytes {
		return nil, nil, fmt.Errorf("数据文件必须为不超过 %d 字节的普通文件: %s", MaxDataBytes, s.path)
	}
	data, err := decodeData(file, s.path)
	return data, info, err
}

// Snapshot 在文件替换或修改后刷新，同一版本只解析一次。
func (s *Store) Snapshot() (*Snapshot, error) {
	s.snapshotMu.Lock()
	defer s.snapshotMu.Unlock()
	info, err := os.Stat(s.path)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	previous := s.snapshotInfo
	if s.snapshot != nil && ((info == nil && previous == nil) ||
		(info != nil && previous != nil && os.SameFile(info, previous) &&
			info.Size() == previous.Size() && info.ModTime().Equal(previous.ModTime()))) {
		return s.snapshot, nil
	}
	data, loadedInfo, err := s.read()
	if err != nil {
		s.snapshot, s.snapshotInfo = nil, nil
		return nil, err
	}
	s.snapshot = newSnapshot(data, s.snapshotKind)
	s.snapshotRevision++
	s.snapshot.revision = s.snapshotRevision
	s.snapshotInfo = loadedInfo
	return s.snapshot, nil
}

func newSnapshot(data Data, kind storeKind) *Snapshot {
	snapshot := &Snapshot{Data: data, Codes: SortedCodes(data)}
	if kind == permanentStore {
		snapshot.urls = newURLIndex(data)
	}
	return snapshot
}

func (snapshot *Snapshot) LookupURL(url string) (string, bool) {
	if snapshot.urls == nil {
		return "", false
	}
	return snapshot.urls.lookup(url)
}

// LockBegin 获取存储排他锁（阻塞）。
func (s *Store) LockBegin() error {
	return s.lockBegin(context.Background())
}

func (s *Store) lockBegin(ctx context.Context) error {
	select {
	case s.operation <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		<-s.operation
		return err
	}
	dir := filepath.Dir(s.path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			<-s.operation
			return fmt.Errorf("无法创建目录 %s: %w", dir, err)
		}
	}
	unlock, err := fslock.AcquireContext(ctx, s.path+".lock")
	if err != nil {
		<-s.operation
		return fmt.Errorf("无法获取排他锁 %s.lock: %w", s.path, err)
	}
	s.stateMu.Lock()
	s.lock = &locked{unlock: unlock}
	s.stateMu.Unlock()
	return nil
}

// LockEnd 释放存储锁。
func (s *Store) LockEnd() error {
	s.stateMu.Lock()
	held := s.lock
	s.lock = nil
	s.stateMu.Unlock()
	if held == nil {
		return nil
	}
	err := held.unlock()
	<-s.operation
	return err
}

// ReadLocked 在持锁状态下读取 `d`。
func (s *Store) ReadLocked() (Data, error) {
	s.stateMu.Lock()
	held := s.lock != nil
	s.stateMu.Unlock()
	if !held {
		return nil, errors.New("未持有锁，请先调用 LockBegin()")
	}
	return s.Read()
}

// WriteLocked 在持锁状态下安全写入 `d`。
func (s *Store) WriteLocked(data Data) error {
	s.stateMu.Lock()
	held := s.lock != nil
	s.stateMu.Unlock()
	if !held {
		return errors.New("未持有锁，请先调用 LockBegin()")
	}
	write, err := s.dataWrite(data)
	if err != nil {
		return err
	}
	if err := writeFilesAtomic(context.Background(), []fileWrite{write}); err != nil {
		return err
	}
	return s.publish(cloneTransactionData(&Snapshot{Data: data}), nil)
}

func (s *Store) publish(data Data, index *urlIndex) error {
	info, err := os.Stat(s.path)
	if err != nil {
		info = nil
	}
	s.snapshotMu.Lock()
	s.snapshot = &Snapshot{Data: data, Codes: SortedCodes(data), urls: index}
	if s.snapshotKind == permanentStore && s.snapshot.urls == nil {
		s.snapshot.urls = newURLIndex(data)
	}
	s.snapshotRevision++
	s.snapshot.revision = s.snapshotRevision
	s.snapshotInfo = info
	s.snapshotMu.Unlock()
	return nil
}

func (s *Store) dataWrite(data Data) (fileWrite, error) {
	at, err := isoutil.Format(nowUnix(), s.tz)
	if err != nil {
		return fileWrite{}, err
	}
	return fileWrite{path: s.path, encode: func(w io.Writer) error {
		return encodeEnvelope(w, envelope{V: 1, At: at, D: data})
	}}, nil
}

// ReadWrite 读-改-写的便捷封装（自带存储锁）。
func (s *Store) ReadWrite(fn func(Data) error) error {
	if err := s.LockBegin(); err != nil {
		return err
	}
	defer s.LockEnd()
	data, err := s.ReadLocked()
	if err != nil {
		return err
	}
	if err := fn(data); err != nil {
		return err
	}
	return s.WriteLocked(data)
}

// TxResult 双 Store 事务回调的返回值。
type TxResult struct {
	Write  []string
	Result any
}

// WithBothLocks 同时锁定两个 Store，按绝对路径升序加锁后执行回调。
// 回调只声明需要写入的路径，由本函数统一提交。
func WithBothLocks(first, second *Store, fn func(map[string]Data) (*TxResult, error)) (any, error) {
	return WithBothLocksContext(context.Background(), context.Background(), first, second, fn)
}

// WithBothLocksContext 使用 waitCtx 等待两个锁，使用 ctx 读取、准备并提交事务。
func WithBothLocksContext(ctx, waitCtx context.Context, first, second *Store, fn func(map[string]Data) (*TxResult, error)) (any, error) {
	if first.path == second.path {
		return nil, errors.New("双 Store 必须使用不同的数据路径")
	}
	stores := []*Store{first, second}
	if stores[0].path > stores[1].path {
		stores[0], stores[1] = stores[1], stores[0]
	}
	if err := stores[0].lockBegin(waitCtx); err != nil {
		return nil, err
	}
	defer stores[0].LockEnd()
	if err := stores[1].lockBegin(waitCtx); err != nil {
		return nil, err
	}
	defer stores[1].LockEnd()

	data := make(map[string]Data, 2)
	entryCount := 0
	for _, st := range stores {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		snapshot, err := st.Snapshot()
		if err != nil {
			return nil, err
		}
		data[st.path] = cloneTransactionData(snapshot)
		entryCount += len(snapshot.Data)
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	res, err := fn(data)
	if err != nil {
		return nil, err
	}
	if res == nil {
		return nil, errors.New("双 Store 事务回调必须返回写入路径")
	}
	updatedCount := len(data[first.path]) + len(data[second.path])
	if len(res.Write) > 0 && updatedCount > maxDataEntries && updatedCount > entryCount {
		return nil, fmt.Errorf("两库记录合计超过 %d 条", maxDataEntries)
	}

	writes := make([]fileWrite, 0, len(res.Write))
	for _, path := range res.Write {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var st *Store
		switch path {
		case stores[0].path:
			st = stores[0]
		case stores[1].path:
			st = stores[1]
		default:
			return nil, errors.New("双 Store 事务返回了未知路径")
		}
		write, ferr := st.dataWrite(data[path])
		if ferr != nil {
			return nil, ferr
		}
		writes = append(writes, write)
	}
	if err := writeFilesAtomic(ctx, writes); err != nil {
		return nil, err
	}
	for _, storage := range stores {
		changed := false
		for _, path := range res.Write {
			if path == storage.path {
				changed = true
			}
		}
		if changed {
			if err := storage.publish(cloneTransactionData(&Snapshot{Data: data[storage.path]}), nil); err != nil {
				return nil, err
			}
		}
	}
	return res.Result, nil
}

func cloneTransactionData(snapshot *Snapshot) Data {
	result := maps.Clone(snapshot.Data)
	for code, value := range result {
		result[code] = cloneJSON(value)
	}
	return result
}

func cloneJSON(value any) any {
	switch item := value.(type) {
	case map[string]any:
		result := maps.Clone(item)
		for key, child := range result {
			result[key] = cloneJSON(child)
		}
		return result
	case []any:
		result := make([]any, len(item))
		for index, child := range item {
			result[index] = cloneJSON(child)
		}
		return result
	case map[string]string:
		result := make(map[string]any, len(item))
		for key, child := range item {
			result[key] = child
		}
		return result
	case []string:
		result := make([]any, len(item))
		for index, child := range item {
			result[index] = child
		}
		return result
	default:
		return value
	}
}

// 写事务复用不可变的字符串，只复制回调可能修改的 JSON 对象和数组。

// Entry 取出 code 对应的条目对象（PHP 的 is_array 判定）。
func (d Data) Entry(code string) (map[string]any, bool) {
	v, ok := d[code]
	if !ok || v == nil {
		return nil, false
	}
	m, ok := v.(map[string]any)
	return m, ok
}

// Has 报告 code 是否存在有效条目（PHP isset 语义：null 视为不存在）。
func (d Data) Has(code string) bool {
	v, ok := d[code]
	return ok && v != nil
}

// CleanExpired 原地移除过期条目，返回移除数。
func CleanExpired(d Data) int {
	removed := 0
	for k, v := range d {
		if m, ok := v.(map[string]any); ok {
			if isoutil.IsExpired(m["t"]) {
				delete(d, k)
				removed++
			}
		}
	}
	return removed
}

// CountActive 统计未过期条目数。
func CountActive(d Data) int {
	count := 0
	for _, v := range d {
		if m, ok := v.(map[string]any); ok {
			if isoutil.IsExpired(m["t"]) {
				continue
			}
		}
		count++
	}
	return count
}

// SortedCodes 返回升序短码列表（偏差 P1：确定性输出）。
func SortedCodes(d Data) []string {
	codes := make([]string, 0, len(d))
	for k := range d {
		codes = append(codes, k)
	}
	sort.Strings(codes)
	return codes
}

// FieldString 读取条目里的字符串字段。
func FieldString(m map[string]any, key string) (string, bool) {
	if m == nil {
		return "", false
	}
	v, ok := m[key]
	if !ok || v == nil {
		return "", false
	}
	s, ok := v.(string)
	return s, ok
}
