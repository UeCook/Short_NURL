package apikey_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/UeCook/Short_NURL/internal/apikey"
	"github.com/UeCook/Short_NURL/internal/fslock"
)

func TestKeyStoreGateHonorsCancellation(t *testing.T) {
	k := apikey.New(filepath.Join(t.TempDir(), "keys.json"), "+08:00", 7, 1)
	key, err := k.GenerateResident()
	if err != nil {
		t.Fatal(err)
	}
	// An independent file lock holds the first request inside its process gate.
	unlock, err := fslock.Acquire(k.Path()+".lock", false)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	firstCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	finished := make(chan apikey.VerifyResult, 1)
	go func() { finished <- k.VerifyContext(firstCtx, key, []string{"resident"}) }()
	secondCtx, cancelSecond := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancelSecond()
	start := time.Now()
	result := k.VerifyContext(secondCtx, key, []string{"resident"})
	if result.Error != "backend_error" || time.Since(start) > time.Second {
		t.Fatalf("canceled gate wait: result=%+v elapsed=%v", result, time.Since(start))
	}
	cancel()
	select {
	case <-finished:
	case <-time.After(time.Second):
		t.Fatal("first key operation did not stop after cancel")
	}
	if err := unlock(); err != nil {
		t.Fatal(err)
	}
	if result := k.Verify(key, []string{"resident"}); !result.OK {
		t.Fatalf("gate leaked after cancel: %+v", result)
	}
}

func TestCanceledKeyStoreOperationDoesNotCreateDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "missing")
	k := apikey.New(filepath.Join(dir, "keys.json"), "+08:00", 7, 1)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// Both select cases can be ready when the process gate is idle.
	for range 32 {
		if k.CompleteOnetimeContext(ctx, "reservation", false) {
			t.Fatal("canceled key operation succeeded")
		}
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("canceled key operation must leave the directory absent, stat error = %v", err)
	}
}

func TestStatIOErrorIsNotInvalidCredential(t *testing.T) {
	k := apikey.New(filepath.Join(t.TempDir(), "bad\x00path"), "+08:00", 7, 1)
	result := k.Verify("su_123456789ABCDEFGHJKLMNPQRSTUVWXYZabcd", []string{"resident"})
	if result.Error != "backend_error" {
		t.Fatalf("stat I/O failure classified as %q", result.Error)
	}
}
