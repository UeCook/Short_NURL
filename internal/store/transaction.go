package store

import (
	"context"
	"errors"
	"fmt"
	"maps"

	"github.com/UeCook/Short_NURL/internal/isoutil"
)

type Tx struct {
	stores    map[string]*Store
	snapshots map[string]*Snapshot
	data      map[string]Data
	dirty     map[string]bool
	revision  map[string]uint64
	urls      map[string]urlIndex
}

// Lookup 返回记录的独立副本；调用方修改副本不会影响事务或已发布快照。
func (tx *Tx) Lookup(path, code string) (map[string]any, bool) {
	entry, exists := tx.data[path].Entry(code)
	if !exists {
		return nil, false
	}
	return cloneJSON(entry).(map[string]any), true
}

func (tx *Tx) Has(path, code string) bool { return tx.data[path].Has(code) }
func (tx *Tx) Count(path string) int      { return len(tx.data[path]) }
func (tx *Tx) Active(path string) int     { return CountActive(tx.data[path]) }
func (tx *Tx) Codes(path string) []string { return SortedCodes(tx.data[path]) }

func (tx *Tx) LookupURL(url string) (string, bool) {
	var result string
	for path := range tx.data {
		if tx.stores[path].snapshotKind != permanentStore {
			continue
		}
		for _, code := range tx.urls[path].all(url) {
			if tx.data[path].Has(code) && (result == "" || code < result) {
				result = code
				break
			}
		}
	}
	return result, result != ""
}

func (tx *Tx) writable(path string) (Data, error) {
	data, exists := tx.data[path]
	if !exists {
		return nil, fmt.Errorf("未知存储路径：%s", path)
	}
	if !tx.dirty[path] {
		data = maps.Clone(data)
		tx.data[path] = data
		tx.dirty[path] = true
		if tx.stores[path].snapshotKind == permanentStore {
			tx.urls[path] = tx.snapshots[path].urls.clone()
		}
	}
	if data == nil {
		data = Data{}
		tx.data[path] = data
	}
	return data, nil
}

func (tx *Tx) Put(path, code string, entry map[string]any) error {
	if entry == nil {
		return fmt.Errorf("记录不能为空：%s", code)
	}
	data, err := tx.writable(path)
	if err != nil {
		return err
	}
	entry = cloneJSON(entry).(map[string]any)
	if index := tx.urls[path]; index != nil {
		if previous, exists := data.Entry(code); exists {
			if url, ok := indexableURL(previous); ok {
				index.remove(url, code)
			}
		}
		if url, ok := indexableURL(entry); ok {
			index.add(url, code)
		}
	}
	data[code] = entry
	return nil
}

func (tx *Tx) Delete(path, code string) error {
	data, err := tx.writable(path)
	if err != nil {
		return err
	}
	if index := tx.urls[path]; index != nil {
		if previous, exists := data.Entry(code); exists {
			if url, ok := indexableURL(previous); ok {
				index.remove(url, code)
			}
		}
	}
	delete(data, code)
	return nil
}

func (tx *Tx) Update(path, code string, change func(map[string]any)) error {
	entry, exists := tx.Lookup(path, code)
	if !exists {
		return fmt.Errorf("记录不存在：%s", code)
	}
	change(entry)
	return tx.Put(path, code, entry)
}

func (tx *Tx) CleanExpired(path string) (int, error) {
	if _, exists := tx.stores[path]; !exists {
		return 0, fmt.Errorf("未知存储路径：%s", path)
	}
	removed := 0
	var expired []string
	for code, value := range tx.data[path] {
		entry, ok := value.(map[string]any)
		if !ok || !isoutil.IsExpired(entry["t"]) {
			continue
		}
		expired = append(expired, code)
	}
	if len(expired) == 0 {
		return 0, nil
	}
	data, err := tx.writable(path)
	if err != nil {
		return 0, err
	}
	for _, code := range expired {
		entry, _ := data.Entry(code)
		if index := tx.urls[path]; index != nil {
			if url, valid := indexableURL(entry); valid {
				index.remove(url, code)
			}
		}
		delete(data, code)
		removed++
	}
	return removed, nil
}

func WithTransaction(ctx, waitCtx context.Context, first, second *Store, fn func(*Tx) (any, error)) (any, error) {
	return WithTransactionHook(ctx, waitCtx, first, second, fn, nil)
}

// WithTransactionHook 在临时文件与备份全部就绪后、首次文件替换前调用 beforeCommit。
// 钩子返回错误时放弃提交，磁盘保持不变；返回 true 时丢弃已准备的文件并按最新事务数据重新准备。
func WithTransactionHook(ctx, waitCtx context.Context, first, second *Store, fn func(*Tx) (any, error), beforeCommit func() (bool, error)) (any, error) {
	if first.path == second.path {
		return nil, errors.New("两个存储路径不能相同")
	}
	stores := []*Store{first, second}
	if first.path > second.path {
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
	tx := &Tx{
		stores: map[string]*Store{}, snapshots: map[string]*Snapshot{},
		data: map[string]Data{}, dirty: map[string]bool{},
		revision: map[string]uint64{}, urls: map[string]urlIndex{},
	}
	total := 0
	for _, storage := range stores {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		snapshot, err := storage.Snapshot()
		if err != nil {
			return nil, err
		}
		tx.stores[storage.path], tx.snapshots[storage.path], tx.data[storage.path] = storage, snapshot, snapshot.Data
		if storage.snapshotKind == permanentStore {
			if snapshot.urls == nil {
				tx.urls[storage.path] = urlIndex{}
			} else {
				tx.urls[storage.path] = *snapshot.urls
			}
		}
		tx.revision[storage.path] = snapshot.revision
		total += len(snapshot.Data)
	}
	result, err := fn(tx)
	if err != nil {
		return nil, err
	}
	updated := len(tx.data[first.path]) + len(tx.data[second.path])
	if updated > maxDataEntries && updated > total {
		return nil, fmt.Errorf("两库记录合计超过 %d 条", maxDataEntries)
	}
	for attempt := 0; ; attempt++ {
		var writes []fileWrite
		for _, storage := range stores {
			if !tx.dirty[storage.path] {
				continue
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			write, err := storage.dataWrite(tx.data[storage.path])
			if err != nil {
				return nil, err
			}
			writes = append(writes, write)
		}
		err := writeFilesAtomicHook(ctx, writes, beforeCommit)
		if errors.Is(err, errRewritePrepared) {
			if attempt >= 8 {
				return nil, errors.New("提交前数据持续变化，放弃本次写入")
			}
			continue
		}
		if err != nil {
			return nil, err
		}
		break
	}
	for _, storage := range stores {
		if !tx.dirty[storage.path] {
			continue
		}
		var index *urlIndex
		if tx.urls[storage.path] != nil {
			value := tx.urls[storage.path]
			index = &value
		}
		if err := storage.publish(tx.data[storage.path], index); err != nil {
			return nil, err
		}
	}
	return result, nil
}
