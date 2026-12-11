package link

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/UeCook/Short_NURL/internal/auth"
	"github.com/UeCook/Short_NURL/internal/config"
	"github.com/UeCook/Short_NURL/internal/fslock"
	"github.com/UeCook/Short_NURL/internal/hot"
	"github.com/UeCook/Short_NURL/internal/store"
)

type batchHot struct {
	mu      sync.Mutex
	codes   map[string]bool
	writes  atomic.Int64
	onSet   func()
	onCheck func()
	url     string
	sets    chan struct{}
}

func (backend *batchHot) handler() http.Handler {
	return http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(request.Body)
		var parameters map[string]any
		_ = json.Unmarshal(body, &parameters)
		backend.mu.Lock()
		if request.URL.Path == "/internal/mutation" && parameters["action"] == "check" && backend.onCheck != nil {
			hook := backend.onCheck
			backend.mu.Unlock()
			hook()
			backend.mu.Lock()
		}
		if request.URL.Path == "/internal/set" {
			backend.writes.Add(1)
			backend.codes[parameters["code"].(string)] = true
			hook := backend.onSet
			sets := backend.sets
			backend.mu.Unlock()
			if hook != nil {
				hook()
			}
			if sets != nil {
				select {
				case sets <- struct{}{}:
				default:
				}
			}
			backend.mu.Lock()
		}
		if request.URL.Path == "/internal/delete" {
			delete(backend.codes, parameters["code"].(string))
		}
		backend.mu.Unlock()
		response.Header().Set("Content-Type", "application/json")
		_, _ = response.Write([]byte(`{"ok":true,"perm_count":0,"temp_count":0}`))
	})
}

func batchServices(t *testing.T, options config.Batch) (*Services, *batchHot) {
	t.Helper()
	backend := &batchHot{codes: map[string]bool{}}
	server := httptest.NewServer(backend.handler())
	backend.url = server.URL
	t.Cleanup(server.Close)
	dir := t.TempDir()
	cfg := config.Default()
	cfg.PermPath = filepath.Join(dir, "perm.json")
	cfg.TempPath = filepath.Join(dir, "temp.json")
	cfg.Site.Domain = "https://example.com"
	cfg.InternalTokenPath = filepath.Join(dir, "token")
	cfg.Batch = options
	if err := store.WriteFileAtomic(cfg.InternalTokenPath, []byte("token"), 0o600, false); err != nil {
		t.Fatal(err)
	}
	service := NewServices(cfg, hot.New(server.URL, cfg.InternalTokenPath, time.Second, 1, 10), nil)
	t.Cleanup(func() { _ = service.Shutdown(context.Background()) })
	return service, backend
}

func TestBatchWritesEachChangedFileOnce(t *testing.T) {
	service, backend := batchServices(t, config.Batch{Enabled: true, QueueCapacity: 16, MaxBatch: 8, WindowMS: 30, PublishConcurrency: 2})
	var group sync.WaitGroup
	for index := 0; index < 8; index++ {
		group.Add(1)
		go func(index int) {
			defer group.Done()
			response := service.CreateContext(context.Background(), &auth.Context{KeyType: "service"}, map[string]any{"url": "https://example.com/" + string(rune('a'+index)), "code": string(rune('a'+index)) + "aaa"})
			if !response.OK {
				t.Errorf("create %d: %+v", index, response)
			}
		}(index)
	}
	group.Wait()
	snapshot, err := service.Perm.Snapshot()
	if err != nil || len(snapshot.Data) != 8 {
		t.Fatalf("records=%d err=%v", len(snapshot.Data), err)
	}
	if writes := backend.writes.Load(); writes != 8 {
		t.Fatalf("hot writes=%d", writes)
	}
}

func TestBatchDuplicateURL(t *testing.T) {
	service, backend := batchServices(t, config.Batch{Enabled: true, QueueCapacity: 16, MaxBatch: 8, WindowMS: 30, PublishConcurrency: 2})
	var group sync.WaitGroup
	results := make(chan BizResponse, 8)
	for index := 0; index < 8; index++ {
		group.Add(1)
		go func() {
			defer group.Done()
			results <- service.CreateContext(context.Background(), &auth.Context{KeyType: "service"}, map[string]any{"url": "https://example.com/same"})
		}()
	}
	group.Wait()
	close(results)
	var first string
	for result := range results {
		if !result.OK {
			t.Fatalf("result=%+v", result)
		}
		created := result.Data.(CreateOK)
		if first == "" {
			first = created.ShortURL
		}
		if created.ShortURL != first {
			t.Fatalf("different URLs: %q %q", first, created.ShortURL)
		}
	}
	if writes := backend.writes.Load(); writes != 1 {
		t.Fatalf("duplicate hot writes=%d", writes)
	}
}

func TestBatchDedupPublishesOnceForExistingRecord(t *testing.T) {
	service, backend := batchServices(t, config.Batch{Enabled: true, QueueCapacity: 16, MaxBatch: 8, WindowMS: 30, PublishConcurrency: 2})
	first := service.CreateContext(context.Background(), &auth.Context{KeyType: "service"}, map[string]any{"url": "https://example.com/existing", "code": "ex01"})
	if !first.OK {
		t.Fatalf("initial create: %+v", first)
	}
	backend.writes.Store(0)
	var group sync.WaitGroup
	results := make(chan BizResponse, 4)
	for index := 0; index < 4; index++ {
		group.Add(1)
		go func() {
			defer group.Done()
			results <- service.CreateContext(context.Background(), &auth.Context{KeyType: "service"}, map[string]any{"url": "https://example.com/existing"})
		}()
	}
	group.Wait()
	close(results)
	for result := range results {
		if !result.OK {
			t.Fatalf("dedup result: %+v", result)
		}
		created := result.Data.(CreateOK)
		if !created.Dedup || created.ShortURL != "https://example.com/ex01" {
			t.Fatalf("dedup response: %+v", created)
		}
		if result.Committed {
			t.Fatalf("dedup result marked as a new commit: %+v", result)
		}
	}
	if writes := backend.writes.Load(); writes != 1 {
		t.Fatalf("dedup hot writes=%d", writes)
	}
	snapshot, err := service.Perm.Snapshot()
	if err != nil || len(snapshot.Data) != 1 {
		t.Fatalf("records=%d err=%v", len(snapshot.Data), err)
	}
}

func TestBatchCodeConflict(t *testing.T) {
	service, _ := batchServices(t, config.Batch{Enabled: true, QueueCapacity: 16, MaxBatch: 8, WindowMS: 30, PublishConcurrency: 2})
	var group sync.WaitGroup
	results := make(chan BizResponse, 8)
	for index := 0; index < 8; index++ {
		group.Add(1)
		go func(index int) {
			defer group.Done()
			results <- service.CreateContext(context.Background(), &auth.Context{KeyType: "service"}, map[string]any{"url": "https://example.com/" + string(rune('a'+index)), "code": "same"})
		}(index)
	}
	group.Wait()
	close(results)
	success, conflicts := 0, 0
	for result := range results {
		if result.OK {
			success++
		} else if result.Code == "conflict" {
			conflicts++
		} else {
			t.Fatalf("unexpected result=%+v", result)
		}
	}
	if success != 1 || conflicts != 7 {
		t.Fatalf("success=%d conflicts=%d", success, conflicts)
	}
}

func TestQueueFullRetryAfter(t *testing.T) {
	service, _ := batchServices(t, config.Batch{Enabled: true, QueueCapacity: 1, MaxBatch: 1, WindowMS: 0, PublishConcurrency: 1})
	release := make(chan struct{})
	started := make(chan struct{})
	var once sync.Once
	service.queue.commit = func(ctx context.Context, batch []createRequest) []createResult {
		once.Do(func() { close(started) })
		<-release
		results := make([]createResult, len(batch))
		for index := range results {
			results[index] = createResult{response: Error("write_failed", "服务器内部错误", 500)}
		}
		return results
	}
	first := make(chan createResult, 1)
	go func() {
		first <- service.queue.Submit(context.Background(), createRequest{authCtx: &auth.Context{KeyType: "service"}, params: map[string]any{"url": "https://example.com/holding"}})
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("holding request did not start")
	}
	filler := make(chan createResult, 1)
	go func() {
		filler <- service.queue.Submit(context.Background(), createRequest{authCtx: &auth.Context{KeyType: "service"}, params: map[string]any{"url": "https://example.com/filler"}})
	}()
	time.Sleep(20 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	response := service.queue.Submit(ctx, createRequest{authCtx: &auth.Context{KeyType: "service"}, params: map[string]any{"url": "https://example.com/overflow"}})
	if response.response.Code != "queue_full" || response.response.HTTPStatus != 429 || response.response.RetryAfter != 1 {
		t.Fatalf("queue response=%+v", response)
	}
	close(release)
	<-first
	<-filler
}

func TestCancelBeforeCommit(t *testing.T) {
	service, _ := batchServices(t, config.Batch{Enabled: true, QueueCapacity: 1, MaxBatch: 1, WindowMS: 0, PublishConcurrency: 1})
	release := make(chan struct{})
	started := make(chan struct{})
	var once sync.Once
	service.queue.commit = func(ctx context.Context, batch []createRequest) []createResult {
		once.Do(func() { close(started) })
		<-release
		results := make([]createResult, len(batch))
		for index := range results {
			results[index] = createResult{response: Error("write_failed", "服务器内部错误", 500)}
		}
		return results
	}
	holding := make(chan createResult, 1)
	go func() {
		holding <- service.queue.Submit(context.Background(), createRequest{authCtx: &auth.Context{KeyType: "service"}, params: map[string]any{"url": "https://example.com/holding"}})
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("holding request did not start")
	}
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan createResult, 1)
	go func() {
		result <- service.queue.Submit(ctx, createRequest{authCtx: &auth.Context{KeyType: "service"}, params: map[string]any{"url": "https://example.com/cancelled"}})
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()
	response := <-result
	if response.response.Code != "create_cancelled" {
		t.Fatalf("cancel=%+v", response)
	}
	close(release)
	<-holding
}

func TestShutdownRejectsNewRequests(t *testing.T) {
	service, _ := batchServices(t, config.Batch{Enabled: true, QueueCapacity: 1, MaxBatch: 1, WindowMS: 0, PublishConcurrency: 1})
	if err := service.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	response := service.CreateContext(context.Background(), &auth.Context{KeyType: "service"}, map[string]any{"url": "https://example.com"})
	if response.Code != "service_stopping" {
		t.Fatalf("shutdown response=%+v", response)
	}
}

func TestBatchQuotaBoundary(t *testing.T) {
	service, backend := batchServices(t, config.Batch{Enabled: true, QueueCapacity: 16, MaxBatch: 8, WindowMS: 50, PublishConcurrency: 2})
	service.Cfg.Quota.SvcPermLimit = 3
	var group sync.WaitGroup
	results := make(chan BizResponse, 6)
	for index := 0; index < 6; index++ {
		group.Add(1)
		go func(index int) {
			defer group.Done()
			results <- service.CreateContext(context.Background(), &auth.Context{KeyType: "service"},
				map[string]any{"url": "https://example.com/quota-" + string(rune('a'+index)), "code": "q" + string(rune('a'+index)) + "aa"})
		}(index)
	}
	group.Wait()
	close(results)
	success, rejected := 0, 0
	for result := range results {
		if result.OK {
			success++
		} else if result.Code == "quota_exceeded" {
			rejected++
		} else {
			t.Fatalf("unexpected result: %+v", result)
		}
	}
	if success != 3 || rejected != 3 {
		t.Fatalf("success=%d rejected=%d", success, rejected)
	}
	snapshot, err := service.Perm.Snapshot()
	if err != nil || len(snapshot.Data) != 3 {
		t.Fatalf("records=%d err=%v", len(snapshot.Data), err)
	}
	if writes := backend.writes.Load(); writes != 3 {
		t.Fatalf("hot writes=%d", writes)
	}
}

func TestDisconnectAfterCommitStillReturnsCommittedResult(t *testing.T) {
	service, backend := batchServices(t, config.Batch{Enabled: true, QueueCapacity: 4, MaxBatch: 4, WindowMS: 20, PublishConcurrency: 1})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var once sync.Once
	backend.mu.Lock()
	backend.onSet = func() { once.Do(cancel) }
	backend.mu.Unlock()
	finished := make(chan createResult, 1)
	go func() {
		finished <- service.queue.Submit(ctx, createRequest{
			authCtx: &auth.Context{KeyType: "service"},
			params:  map[string]any{"url": "https://example.com/disconnect", "code": "dc01"},
		})
	}()
	select {
	case result := <-finished:
		if !result.committed || !result.response.OK {
			t.Fatalf("committed request lost after disconnect: %+v", result)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("committed request did not finish")
	}
	snapshot, err := service.Perm.Snapshot()
	if err != nil || !snapshot.Data.Has("dc01") {
		t.Fatalf("committed record missing: %v %v", snapshot, err)
	}
}

func TestShutdownDrainsCommittedRequests(t *testing.T) {
	service, backend := batchServices(t, config.Batch{Enabled: true, QueueCapacity: 4, MaxBatch: 4, WindowMS: 10, PublishConcurrency: 1})
	publishing := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	backend.mu.Lock()
	backend.onSet = func() {
		once.Do(func() { close(publishing) })
		<-release
	}
	backend.mu.Unlock()
	finished := make(chan createResult, 1)
	go func() {
		finished <- service.queue.Submit(context.Background(), createRequest{
			authCtx: &auth.Context{KeyType: "service"},
			params:  map[string]any{"url": "https://example.com/drain", "code": "dr01"},
		})
	}()
	select {
	case <-publishing:
	case <-time.After(5 * time.Second):
		t.Fatal("request did not reach publication")
	}
	shutdownDone := make(chan error, 1)
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go func() { shutdownDone <- service.Shutdown(shutdownCtx) }()
	time.Sleep(20 * time.Millisecond)
	close(release)
	if err := <-shutdownDone; err != nil {
		t.Fatal(err)
	}
	select {
	case result := <-finished:
		if !result.committed || !result.response.OK {
			t.Fatalf("shutdown lost committed request: %+v", result)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown returned before request completion")
	}
	snapshot, err := service.Perm.Snapshot()
	if err != nil || !snapshot.Data.Has("dr01") {
		t.Fatalf("drained record missing: %v %v", snapshot, err)
	}
}

func TestBatchWriteFailureAffectsWholeBatch(t *testing.T) {
	service, backend := batchServices(t, config.Batch{Enabled: true, QueueCapacity: 8, MaxBatch: 4, WindowMS: 50, PublishConcurrency: 2})
	if err := store.WriteFileAtomic(service.Cfg.PermPath, []byte(`{"v":1,"d":{}}`), 0o600, true); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(service.Cfg.PermPath+".bak", 0o700); err != nil {
		t.Fatal(err)
	}
	var group sync.WaitGroup
	results := make(chan createResult, 3)
	for index := 0; index < 3; index++ {
		group.Add(1)
		go func(index int) {
			defer group.Done()
			results <- service.queue.Submit(context.Background(), createRequest{
				authCtx: &auth.Context{KeyType: "service"},
				params:  map[string]any{"url": "https://example.com/fail-" + string(rune('a'+index)), "code": "f" + string(rune('a'+index)) + "aa"},
			})
		}(index)
	}
	group.Wait()
	close(results)
	for result := range results {
		if result.committed || result.response.Code != "write_failed" {
			t.Fatalf("unexpected failed-batch result: %+v", result)
		}
	}
	if writes := backend.writes.Load(); writes != 0 {
		t.Fatalf("failed batch published %d records", writes)
	}
}

func TestBatchPanicReleasesOperationLocks(t *testing.T) {
	service, backend := batchServices(t, config.Batch{Enabled: true, QueueCapacity: 4, MaxBatch: 1, WindowMS: 0, PublishConcurrency: 1})
	service.Hot = nil
	response := service.CreateContext(context.Background(), &auth.Context{KeyType: "service"},
		map[string]any{"url": "https://example.com/panic"})
	if response.OK || response.Code != "write_failed" {
		t.Fatalf("unexpected panic response: %+v", response)
	}
	assertBatchLocksReleased(t, service.Cfg.PermPath)
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := service.Shutdown(shutdownCtx); err != nil {
		t.Fatalf("queue did not finish after panic: %v", err)
	}
	service.queue = newCreateQueue(service.Cfg.Batch, service.createBatch, service.Cfg.Server.ShutdownTimeoutSec)
	service.Hot = hot.New(backend.url, service.Cfg.InternalTokenPath, time.Second, 1, 10)
	response = service.CreateContext(context.Background(), &auth.Context{KeyType: "service"},
		map[string]any{"url": "https://example.com/panic"})
	if !response.OK {
		t.Fatalf("retry after panic failed: %+v", response)
	}
}

func assertBatchLocksReleased(t *testing.T, storePath string) {
	t.Helper()
	dir := filepath.Join(filepath.Dir(storePath), ".operations")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) == 0 {
		t.Fatal("no operation locks were acquired")
	}
	for _, entry := range entries {
		unlock, lockErr := fslock.Acquire(filepath.Join(dir, entry.Name()), false)
		if lockErr != nil {
			t.Fatalf("operation lock remained held: %s: %v", entry.Name(), lockErr)
		}
		_ = unlock()
	}
}
