package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestTransactionDoesNotMutateSnapshot(t *testing.T) {
	dir := t.TempDir()
	perm := New(filepath.Join(dir, "perm.json"), "+08:00")
	temp := New(filepath.Join(dir, "temp.json"), "+08:00")
	if err := perm.ReadWrite(func(data Data) error {
		data["aa"] = map[string]any{"url": "https://example.com", "nested": []any{map[string]any{"value": "old"}}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	old, err := perm.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	_, err = WithTransaction(context.Background(), context.Background(), perm, temp, func(tx *Tx) (any, error) {
		tx.Put(perm.Path(), "bb", map[string]any{"url": "https://example.org"})
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	current, err := perm.Snapshot()
	if err != nil || current == old || !current.Data.Has("bb") || !old.Data.Has("aa") || old.Data.Has("bb") {
		t.Fatalf("snapshots not immutable: old=%v current=%v err=%v", old.Data, current.Data, err)
	}
}

func TestTransactionHookRunsAfterPreparation(t *testing.T) {
	dir := t.TempDir()
	perm := New(filepath.Join(dir, "perm.json"), "+08:00")
	temp := NewTemporary(filepath.Join(dir, "temp.json"), "+08:00")
	calls := 0
	_, err := WithTransactionHook(context.Background(), context.Background(), perm, temp, func(tx *Tx) (any, error) {
		return nil, tx.Put(perm.Path(), "aa", map[string]any{"url": "https://example.com", "lurl": "https://s.example.com/aa"})
	}, func() (bool, error) {
		calls++
		if _, statErr := os.Stat(perm.Path() + ".go.tmp-pending"); statErr != nil {
			t.Errorf("hook ran before the temporary file was prepared: %v", statErr)
		}
		return false, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("hook calls=%d", calls)
	}
}

func TestTransactionHookChangeRebuildsPreparedFiles(t *testing.T) {
	dir := t.TempDir()
	perm := New(filepath.Join(dir, "perm.json"), "+08:00")
	temp := NewTemporary(filepath.Join(dir, "temp.json"), "+08:00")
	var txRef *Tx
	calls := 0
	_, err := WithTransactionHook(context.Background(), context.Background(), perm, temp, func(tx *Tx) (any, error) {
		txRef = tx
		return nil, tx.Put(perm.Path(), "aa", map[string]any{"url": "https://example.com/a", "lurl": "https://s.example.com/aa"})
	}, func() (bool, error) {
		calls++
		if calls == 1 {
			if err := txRef.Put(perm.Path(), "bb", map[string]any{"url": "https://example.com/b", "lurl": "https://s.example.com/bb"}); err != nil {
				return false, err
			}
			return true, nil
		}
		return false, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("hook calls=%d", calls)
	}
	snapshot, err := perm.Snapshot()
	if err != nil || !snapshot.Data.Has("aa") || !snapshot.Data.Has("bb") {
		t.Fatalf("rebuilt commit lost records: %v %v", snapshot, err)
	}
	if _, statErr := os.Stat(perm.Path() + ".go.tmp-pending"); !os.IsNotExist(statErr) {
		t.Fatalf("temporary file left behind: %v", statErr)
	}
}

func TestTransactionHookRunsOnceForBothStores(t *testing.T) {
	dir := t.TempDir()
	perm := New(filepath.Join(dir, "perm.json"), "+08:00")
	temp := NewTemporary(filepath.Join(dir, "temp.json"), "+08:00")
	calls := 0
	_, err := WithTransactionHook(context.Background(), context.Background(), perm, temp, func(tx *Tx) (any, error) {
		if err := tx.Put(perm.Path(), "aa", map[string]any{"url": "https://example.com/a", "lurl": "https://s.example.com/aa"}); err != nil {
			return nil, err
		}
		return nil, tx.Put(temp.Path(), "bb", map[string]any{"url": "https://example.com/b", "lurl": "https://s.example.com/bb", "t": "2999-01-01T00:00:00+08:00"})
	}, func() (bool, error) {
		calls++
		for _, path := range []string{perm.Path(), temp.Path()} {
			if _, statErr := os.Stat(path + ".go.tmp-pending"); statErr != nil {
				t.Errorf("hook ran before %s was prepared: %v", path, statErr)
			}
		}
		return false, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("hook calls=%d, want exactly one per preparation round", calls)
	}
}

func TestLegacyTransactionCopiesModifiedNestedRecord(t *testing.T) {
	dir := t.TempDir()
	perm, temp := New(filepath.Join(dir, "perm.json"), "+08:00"), New(filepath.Join(dir, "temp.json"), "+08:00")
	if err := perm.ReadWrite(func(data Data) error {
		data["aa"] = map[string]any{"nested": map[string]any{"value": "old"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	old, _ := perm.Snapshot()
	_, err := WithBothLocks(perm, temp, func(data map[string]Data) (*TxResult, error) {
		data[perm.Path()]["aa"].(map[string]any)["nested"].(map[string]any)["value"] = "new"
		return &TxResult{Write: []string{perm.Path()}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if old.Data["aa"].(map[string]any)["nested"].(map[string]any)["value"] != "old" {
		t.Fatal("legacy transaction mutated published nested record")
	}
}

func TestTransactionRollbackPreservesSnapshot(t *testing.T) {
	dir := t.TempDir()
	perm, temp := New(filepath.Join(dir, "perm.json"), "+08:00"), New(filepath.Join(dir, "temp.json"), "+08:00")
	old, _ := perm.Snapshot()
	wantErr := errors.New("reject")
	_, err := WithTransaction(context.Background(), context.Background(), perm, temp, func(tx *Tx) (any, error) {
		tx.Put(perm.Path(), "aa", map[string]any{"url": "https://example.com"})
		return nil, wantErr
	})
	if !errors.Is(err, wantErr) {
		t.Fatal(err)
	}
	current, err := perm.Snapshot()
	if err != nil || current != old {
		t.Fatal("failed transaction published snapshot")
	}
}

func TestCommittedSnapshotReused(t *testing.T) {
	dir := t.TempDir()
	perm, temp := New(filepath.Join(dir, "perm.json"), "+08:00"), New(filepath.Join(dir, "temp.json"), "+08:00")
	if _, err := WithTransaction(context.Background(), context.Background(), perm, temp, func(tx *Tx) (any, error) {
		tx.Put(perm.Path(), "aa", map[string]any{"url": "https://example.com"})
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	first, err := perm.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	second, err := perm.Snapshot()
	if err != nil || first != second {
		t.Fatalf("committed snapshot parsed twice: %v", err)
	}
}

func TestExternalFileChangeReloadsSnapshot(t *testing.T) {
	dir := t.TempDir()
	perm, temp := New(filepath.Join(dir, "perm.json"), "+08:00"), New(filepath.Join(dir, "temp.json"), "+08:00")
	if _, err := WithTransaction(context.Background(), context.Background(), perm, temp, func(tx *Tx) (any, error) {
		tx.Put(perm.Path(), "aa", map[string]any{"url": "https://example.com"})
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(perm.Path(), []byte(`{"v":1,"d":{"bb":{"url":"https://example.org"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	current, err := perm.Snapshot()
	if err != nil || !current.Data.Has("bb") || current.Data.Has("aa") {
		t.Fatalf("external update not loaded: %v %v", current.Data, err)
	}
}

func TestURLIndexSmallestCode(t *testing.T) {
	perm, temp := New(filepath.Join(t.TempDir(), "perm.json"), "+08:00"), New(filepath.Join(t.TempDir(), "temp.json"), "+08:00")
	_, err := WithTransaction(context.Background(), context.Background(), perm, temp, func(tx *Tx) (any, error) {
		for _, code := range []string{"cc", "bb", "aa"} {
			tx.Put(perm.Path(), code, map[string]any{"url": "https://example.com", "lurl": "https://s/" + code})
		}
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	current, _ := perm.Snapshot()
	if code, ok := current.LookupURL("https://example.com"); !ok || code != "aa" {
		t.Fatalf("smallest=%q ok=%v", code, ok)
	}
}

func TestURLIndexDeleteSelectsNext(t *testing.T) {
	dir := t.TempDir()
	perm, temp := New(filepath.Join(dir, "perm.json"), "+08:00"), New(filepath.Join(dir, "temp.json"), "+08:00")
	write := func(change func(*Tx)) {
		if _, err := WithTransaction(context.Background(), context.Background(), perm, temp, func(tx *Tx) (any, error) { change(tx); return nil, nil }); err != nil {
			t.Fatal(err)
		}
	}
	write(func(tx *Tx) {
		tx.Put(perm.Path(), "aa", map[string]any{"url": "https://example.com", "lurl": "https://s/aa"})
		tx.Put(perm.Path(), "bb", map[string]any{"url": "https://example.com", "lurl": "https://s/bb"})
	})
	write(func(tx *Tx) { tx.Delete(perm.Path(), "aa") })
	current, _ := perm.Snapshot()
	if code, ok := current.LookupURL("https://example.com"); !ok || code != "bb" {
		t.Fatalf("next=%q ok=%v", code, ok)
	}
}

func TestTransactionLookupURLSeesBatchChanges(t *testing.T) {
	dir := t.TempDir()
	perm, temp := New(filepath.Join(dir, "perm.json"), "+08:00"), New(filepath.Join(dir, "temp.json"), "+08:00")
	_, err := WithTransaction(context.Background(), context.Background(), perm, temp, func(tx *Tx) (any, error) {
		for _, code := range []string{"bb", "aa"} {
			if err := tx.Put(perm.Path(), code, map[string]any{"url": "https://example.com", "lurl": "https://s/" + code}); err != nil {
				return nil, err
			}
		}
		code, ok := tx.LookupURL("https://example.com")
		if !ok || code != "aa" {
			return nil, errors.New("new batch records missing from lookup")
		}
		if err := tx.Delete(perm.Path(), "aa"); err != nil {
			return nil, err
		}
		code, ok = tx.LookupURL("https://example.com")
		if !ok || code != "bb" {
			return nil, errors.New("deleted batch record still selected")
		}
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestURLIndexExcludesTemporaryAndLegacyRecords(t *testing.T) {
	dir := t.TempDir()
	perm, temp := New(filepath.Join(dir, "perm.json"), "+08:00"), New(filepath.Join(dir, "temp.json"), "+08:00")
	_, err := WithTransaction(context.Background(), context.Background(), perm, temp, func(tx *Tx) (any, error) {
		tx.Put(temp.Path(), "aa", map[string]any{"url": "https://example.com", "lurl": "https://s/aa"})
		tx.Put(perm.Path(), "bb", map[string]any{"url": "https://example.com"})
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	current, _ := perm.Snapshot()
	if _, ok := current.LookupURL("https://example.com"); ok {
		t.Fatal("temporary or legacy record entered URL index")
	}
}

func TestTransactionLookupReturnsIndependentCopy(t *testing.T) {
	dir := t.TempDir()
	perm, temp := New(filepath.Join(dir, "perm.json"), "+08:00"), New(filepath.Join(dir, "temp.json"), "+08:00")
	_, err := WithTransaction(context.Background(), context.Background(), perm, temp, func(tx *Tx) (any, error) {
		if err := tx.Put(perm.Path(), "aa", map[string]any{"url": "https://example.com", "nested": map[string]any{"value": "old"}}); err != nil {
			return nil, err
		}
		entry, ok := tx.Lookup(perm.Path(), "aa")
		if !ok {
			return nil, errors.New("record missing")
		}
		entry["url"] = "https://example.org"
		entry["nested"].(map[string]any)["value"] = "changed"
		again, _ := tx.Lookup(perm.Path(), "aa")
		if again["url"] != "https://example.com" || again["nested"].(map[string]any)["value"] != "old" {
			return nil, errors.New("lookup exposed transaction data")
		}
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	current, _ := perm.Snapshot()
	entry, _ := current.Data.Entry("aa")
	if entry["url"] != "https://example.com" || entry["nested"].(map[string]any)["value"] != "old" {
		t.Fatalf("lookup mutated published snapshot: %v", entry)
	}
}

func TestTransactionRejectsNilEntry(t *testing.T) {
	dir := t.TempDir()
	perm, temp := New(filepath.Join(dir, "perm.json"), "+08:00"), New(filepath.Join(dir, "temp.json"), "+08:00")
	_, err := WithTransaction(context.Background(), context.Background(), perm, temp, func(tx *Tx) (any, error) {
		return nil, tx.Put(perm.Path(), "aa", nil)
	})
	if err == nil {
		t.Fatal("nil entry was accepted")
	}
}

func TestCleanExpiredWithoutExpiredKeepsSnapshot(t *testing.T) {
	dir := t.TempDir()
	perm, temp := New(filepath.Join(dir, "perm.json"), "+08:00"), NewTemporary(filepath.Join(dir, "temp.json"), "+08:00")
	_, err := WithTransaction(context.Background(), context.Background(), perm, temp, func(tx *Tx) (any, error) {
		return nil, tx.Put(temp.Path(), "aa", map[string]any{"url": "https://example.com", "t": "2999-01-01T00:00:00+08:00"})
	})
	if err != nil {
		t.Fatal(err)
	}
	before, _ := temp.Snapshot()
	_, err = WithTransaction(context.Background(), context.Background(), perm, temp, func(tx *Tx) (any, error) {
		removed, cleanErr := tx.CleanExpired(temp.Path())
		if cleanErr != nil {
			return nil, cleanErr
		}
		if removed != 0 {
			return nil, errors.New("unexpected removal")
		}
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	after, _ := temp.Snapshot()
	if before != after {
		t.Fatal("clean without expired records replaced the snapshot")
	}
}
