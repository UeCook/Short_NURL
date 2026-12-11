package performance

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/UeCook/Short_NURL/internal/auth"
	"github.com/UeCook/Short_NURL/internal/config"
	"github.com/UeCook/Short_NURL/internal/hot"
	"github.com/UeCook/Short_NURL/internal/link"
	"github.com/UeCook/Short_NURL/internal/store"
)

func newPerformanceServices(t testing.TB, batch config.Batch, stock int) (*link.Services, func()) {
	t.Helper()
	backend := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		_, _ = io.Copy(io.Discard, request.Body)
		response.Header().Set("Content-Type", "application/json")
		_, _ = response.Write([]byte(`{"ok":true,"perm_count":0,"temp_count":0}`))
	}))
	dir := t.TempDir()
	cfg := config.Default()
	cfg.PermPath = filepath.Join(dir, "perm.json")
	cfg.TempPath = filepath.Join(dir, "temp.json")
	cfg.InternalTokenPath = filepath.Join(dir, "token")
	cfg.Site.Domain = "https://example.com"
	cfg.Batch = batch
	cfg.Quota.SvcPermLimit = 30000
	cfg.Quota.PermLimit = 30000
	cfg.Quota.SvcTempLimit = 0
	cfg.Quota.TempLimit = 0
	if err := store.WriteFileAtomic(cfg.InternalTokenPath, []byte("token"), 0o600, false); err != nil {
		t.Fatal(err)
	}
	if stock > 0 {
		data := store.Data{}
		for index := 0; index < stock; index++ {
			code := fmt.Sprintf("s%04d", index)
			data[code] = map[string]any{"id": code, "url": fmt.Sprintf("https://example.com/stock/%d", index), "lurl": "https://example.com/" + code}
		}
		payload, err := json.Marshal(map[string]any{"v": 1, "d": data})
		if err != nil {
			t.Fatal(err)
		}
		if err := store.WriteFileAtomic(cfg.PermPath, payload, 0o600, true); err != nil {
			t.Fatal(err)
		}
	}
	service := link.NewServices(cfg, hot.New(backend.URL, cfg.InternalTokenPath, time.Second, 1, 1), nil)
	return service, func() {
		_ = service.Shutdown(context.Background())
		backend.Close()
	}
}

func runCreateLoad(t testing.TB, service *link.Services, requests, concurrency int, customCodes bool) time.Duration {
	t.Helper()
	work := make(chan int)
	var failed atomic.Bool
	var group sync.WaitGroup
	start := time.Now()
	for worker := 0; worker < concurrency; worker++ {
		group.Add(1)
		go func() {
			defer group.Done()
			for index := range work {
				if failed.Load() {
					continue
				}
				params := map[string]any{"url": fmt.Sprintf("https://example.com/load/%d", index)}
				if customCodes {
					params["code"] = fmt.Sprintf("n%04d", index)
				}
				response := service.CreateContext(context.Background(), &auth.Context{KeyType: "service"}, params)
				if !response.OK {
					if failed.CompareAndSwap(false, true) {
						t.Errorf("request %d: %+v", index, response)
					}
				}
			}
		}()
	}
	for index := 0; index < requests; index++ {
		work <- index
	}
	close(work)
	group.Wait()
	return time.Since(start)
}

func TestCreateBatchReducesCommitWork(t *testing.T) {
	if testing.Short() {
		t.Skip("performance comparison skipped in short mode")
	}
	settings := config.Batch{Enabled: true, QueueCapacity: 64, MaxBatch: 16, WindowMS: 3, PublishConcurrency: 4}
	direct := settings
	direct.Enabled = false
	const requests, concurrency, stock = 128, 8, 4000
	for _, mode := range []struct {
		name    string
		options config.Batch
	}{{"direct", direct}, {"batch", settings}} {
		service, cleanup := newPerformanceServices(t, mode.options, stock)
		elapsed := runCreateLoad(t, service, requests, concurrency, false)
		t.Logf("%s: %d requests, %d stock records, %s total, %s per request", mode.name, requests, stock, elapsed, elapsed/requests)
		cleanup()
	}
}

func BenchmarkDuplicateURLWithStock(b *testing.B) {
	settings := config.Batch{Enabled: true, QueueCapacity: 64, MaxBatch: 16, WindowMS: 3, PublishConcurrency: 4}
	service, cleanup := newPerformanceServices(b, settings, 10000)
	defer cleanup()
	authCtx := &auth.Context{KeyType: "service"}
	params := map[string]any{"url": "https://example.com/repeated"}
	b.ReportAllocs()
	b.ResetTimer()
	for iteration := 0; iteration < b.N; iteration++ {
		response := service.CreateContext(context.Background(), authCtx, params)
		if !response.OK {
			b.Fatalf("request: %+v", response)
		}
	}
}
