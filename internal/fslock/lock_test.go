package fslock_test

import (
	"path/filepath"
	"testing"

	"github.com/UeCook/Short_NURL/internal/fslock"
)

func TestUnlockIsIdempotent(t *testing.T) {
	unlock, err := fslock.Acquire(filepath.Join(t.TempDir(), "a.lock"), false)
	if err != nil {
		t.Fatal(err)
	}
	if err = unlock(); err != nil {
		t.Fatal(err)
	}
	if err = unlock(); err != nil {
		t.Fatalf("second unlock fails: %v", err)
	}
}
