package store_test

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/UeCook/Short_NURL/internal/store"
)

func TestReadSurvivesBriefWindowsSharingConflict(t *testing.T) {
	file := filepath.Join(t.TempDir(), "perm.json")
	if err := os.WriteFile(file, []byte(`{"v":1,"d":{}}`), 0600); err != nil {
		t.Fatal(err)
	}
	ptr, err := syscall.UTF16PtrFromString(file)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := syscall.CreateFile(ptr, syscall.GENERIC_READ, 0, nil, syscall.OPEN_EXISTING, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	released := make(chan struct{})
	go func() { time.Sleep(5 * time.Millisecond); _ = syscall.CloseHandle(handle); close(released) }()
	_, readErr := store.New(file, "+08:00").Read()
	<-released
	if readErr != nil {
		t.Fatalf("brief sharing conflict surfaced as permanent read failure: %v", readErr)
	}
}
