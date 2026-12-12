package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestAtomicWriteByteComparison(t *testing.T) {
	for _, changed := range [][]byte{
		[]byte(`{"after":2}`),
		[]byte(`{"after":true} `),
		[]byte(`{"after":tru}`),
	} {
		t.Run(fmt.Sprintf("length-%d", len(changed)), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "data.json")
			before := []byte(`{"before":true}`)
			if err := os.WriteFile(path, before, 0o600); err != nil {
				t.Fatal(err)
			}
			want := []byte(`{"after":true}`)
			prepared, err := prepareWrites(context.Background(), []fileWrite{{path: path, payload: want}})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { cleanupPrepared(prepared) })
			prepared[0].readback = func(p pending) error {
				if err := os.WriteFile(p.path, changed, 0o600); err != nil {
					return err
				}
				return verifyFile(p)
			}
			if err := commitWrites(context.Background(), prepared); err == nil {
				t.Fatal("changed staged bytes were accepted")
			}
			assertFileBytes(t, path, before)
		})
	}
}

func TestBatchRollbackUsesCurrentSnapshot(t *testing.T) {
	for _, existed := range []bool{true, false} {
		name := "existing-first-file"
		if !existed {
			name = "new-first-file"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			a, b := filepath.Join(dir, "a.json"), filepath.Join(dir, "b.json")
			before := []byte(`{"current":true}`)
			if existed {
				if err := os.WriteFile(a, before, 0o640); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(b, before, 0o640); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(a+".bak", []byte(`{"stale":true}`), 0o600); err != nil {
				t.Fatal(err)
			}
			prepared, err := prepareWrites(context.Background(), []fileWrite{
				{path: a, payload: []byte(`{"new":1}`), verifyJSON: true},
				{path: b, payload: []byte(`{"new":2}`), verifyJSON: true},
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { cleanupPrepared(prepared) })
			if existed {
				assertFileBytes(t, a+".bak", before)
			}
			// Preparation is complete. Block the second replacement after the first can commit.
			if err := os.Remove(b); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(b, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(b, "block"), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := commitWrites(context.Background(), prepared); err == nil || !strings.Contains(err.Error(), b) {
				t.Fatalf("expected the second replacement to fail: %v", err)
			}
			if existed {
				assertFileBytes(t, a, before)
			} else if _, err := os.Stat(a); !os.IsNotExist(err) {
				t.Fatalf("new first file survived rollback: %v", err)
			}
			assertNoTemps(t, dir)
		})
	}
}

func TestReadbackFailureRollsBackAllCommittedFiles(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a.json"), filepath.Join(dir, "b.json")
	before := []byte(`{"before":true}`)
	for _, path := range []string{a, b} {
		if err := os.WriteFile(path, before, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	prepared, err := prepareWrites(context.Background(), []fileWrite{
		{path: a, payload: []byte(`{"after":1}`), verifyJSON: true},
		{path: b, payload: []byte(`{"after":2}`), verifyJSON: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cleanupPrepared(prepared) })
	prepared[1].readback = func(p pending) error {
		if err := os.WriteFile(p.path, []byte(`{"corrupted":true}`), 0o600); err != nil {
			return err
		}
		return verifyFile(p)
	}
	if err := commitWrites(context.Background(), prepared); err == nil || !strings.Contains(err.Error(), "写入验证失败") {
		t.Fatalf("expected readback verification failure: %v", err)
	}
	assertFileBytes(t, a, before)
	assertFileBytes(t, b, before)
	assertNoTemps(t, dir)
}

func TestCancellationBeforeReplacementDiscardsPreparedData(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "perm.json")
	before := []byte(`{"d":{}}`)
	if err := os.WriteFile(path, before, 0o600); err != nil {
		t.Fatal(err)
	}
	// 模拟上次写进程退出后遗留的临时文件。
	if err := os.WriteFile(path+".go.tmp-pending", []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	prepared, err := prepareWrites(ctx, []fileWrite{{path: path, payload: []byte(`{"d":{"new":{}}}`)}})
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := commitWrites(ctx, prepared); !errors.Is(err, context.Canceled) {
		t.Fatalf("commit after cancel: %v", err)
	}
	assertFileBytes(t, path, before)
	assertNoTemps(t, dir)
}

func TestBackupFailurePreventsReplacement(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "keys.json")
	before := []byte(`{"before":true}`)
	if err := os.WriteFile(path, before, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path+".bak", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path+".bak", "block"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WriteFileAtomic(path, []byte(`{"after":true}`), 0o600, true); err == nil {
		t.Fatal("backup failure was ignored")
	}
	assertFileBytes(t, path, before)
	assertNoTemps(t, dir)
}

func TestAtomicWritesValidateJSONAndPermissions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys.json")
	before := []byte(`{"before":true}`)
	if err := os.WriteFile(path, before, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []string{"null", "", "{broken"} {
		if err := WriteFileAtomic(path, []byte(invalid), 0o600, true); err == nil {
			t.Errorf("invalid JSON accepted: %q", invalid)
		}
		assertFileBytes(t, path, before)
	}
	after := []byte(`{"after":true}`)
	if err := WriteFileAtomic(path, after, 0o600, true); err != nil {
		t.Fatal(err)
	}
	assertFileBytes(t, path, after)
	assertFileBytes(t, path+".bak", before)
	if runtime.GOOS != "windows" {
		for _, file := range []string{path, path + ".bak"} {
			info, err := os.Stat(file)
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != 0o600 {
				t.Errorf("mode of %s: %v", file, info.Mode().Perm())
			}
		}
	}
}

func TestSnapshotRefreshesAfterAtomicReplacement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "perm.json")
	st := New(path, "+00:00")
	write := func(code string) {
		t.Helper()
		if err := WriteFileAtomic(path, []byte(`{"d":{"`+code+`":{"url":"https://example.com"}}}`), 0o600, true); err != nil {
			t.Fatal(err)
		}
	}
	write("a")
	old, err := st.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	again, err := st.Snapshot()
	if err != nil || again != old {
		t.Fatalf("unchanged file was parsed again: %v", err)
	}
	write("b")
	current, err := st.Snapshot()
	if err != nil || !current.Data.Has("b") || current.Data.Has("a") || !old.Data.Has("a") {
		t.Fatalf("snapshot refresh failed: %v", err)
	}
}

func TestWriteTransactionDoesNotMutatePublishedSnapshot(t *testing.T) {
	dir := t.TempDir()
	perm := New(filepath.Join(dir, "perm.json"), "+00:00")
	temp := New(filepath.Join(dir, "temp.json"), "+00:00")
	if err := WriteFileAtomic(perm.Path(), []byte(`{"d":{"a":{"labels":[{"name":"old"}]}}}`), 0o600, true); err != nil {
		t.Fatal(err)
	}
	old, err := perm.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	label := func(data Data) map[string]any {
		return data["a"].(map[string]any)["labels"].([]any)[0].(map[string]any)
	}
	_, err = WithBothLocks(perm, temp, func(data map[string]Data) (*TxResult, error) {
		label(data[perm.Path()])["name"] = "new"
		return &TxResult{Write: []string{perm.Path()}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	current, err := perm.Snapshot()
	if err != nil || label(old.Data)["name"] != "old" || label(current.Data)["name"] != "new" {
		t.Fatalf("transaction changed a published snapshot: %v", err)
	}
}

func assertFileBytes(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s: got %s, want %s", path, got, want)
	}
}

func assertNoTemps(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".go.tmp-") {
			t.Errorf("temporary file leaked: %s", entry.Name())
		}
	}
}
