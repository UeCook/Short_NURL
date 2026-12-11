package link

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/UeCook/Short_NURL/internal/apikey"
	"github.com/UeCook/Short_NURL/internal/auth"
	"github.com/UeCook/Short_NURL/internal/config"
	"github.com/UeCook/Short_NURL/internal/hot"
	"github.com/UeCook/Short_NURL/internal/store"
)

// onetimeBatchServices 构造带真实密钥库的批量服务，用于验证预约结算。
func onetimeBatchServices(t *testing.T, options config.Batch) (*Services, *batchHot, *apikey.KeyStore, string) {
	t.Helper()
	service, backend := batchServices(t, options)
	keys := apikey.New(filepath.Join(t.TempDir(), "keys.json"), "+08:00", 30, 4)
	onetime, err := keys.FillPool()
	if err != nil || len(onetime) == 0 {
		t.Fatalf("fill pool: %v %v", onetime, err)
	}
	service.Auth = auth.New(keys)
	return service, backend, keys, onetime[0]
}

func onetimeSlot(t *testing.T, keys *apikey.KeyStore, credential string) apikey.StatusItem {
	t.Helper()
	status, err := keys.Status()
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range status.OnetimePool {
		if item.Prefix == credential[:8] {
			return item
		}
	}
	t.Fatalf("key slot missing: %s", credential[:8])
	return apikey.StatusItem{}
}

func authenticateOnetime(t *testing.T, service *Services, credential string) *auth.Context {
	t.Helper()
	result := service.Auth.AuthenticateContext(context.Background(), credential, []string{"onetime"})
	if !result.Success {
		t.Fatalf("authenticate: %+v", result)
	}
	return result.Ctx
}

func TestCancelDuringPreparationDropsRecord(t *testing.T) {
	service, backend, keys, credential := onetimeBatchServices(t, config.Batch{Enabled: true, QueueCapacity: 4, MaxBatch: 1, WindowMS: 0, PublishConcurrency: 1})
	preparing := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	backend.mu.Lock()
	backend.onCheck = func() {
		once.Do(func() { close(preparing) })
		<-release
	}
	backend.mu.Unlock()
	authCtx := authenticateOnetime(t, service, credential)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	finished := make(chan BizResponse, 1)
	go func() {
		finished <- service.CreateContext(ctx, authCtx, map[string]any{"url": "https://8.8.8.8/preparing", "code": "pr01"})
	}()
	select {
	case <-preparing:
	case <-time.After(5 * time.Second):
		t.Fatal("request did not reach preparation")
	}
	cancel()
	response := <-finished
	if response.Code != "create_cancelled" || response.Committed {
		t.Fatalf("cancelled response: %+v", response)
	}
	close(release)
	deadline := time.Now().Add(5 * time.Second)
	for {
		snapshot, err := service.Perm.Snapshot()
		if err != nil {
			t.Fatal(err)
		}
		slot := onetimeSlot(t, keys, credential)
		if !snapshot.Data.Has("pr01") && !slot.Consumed && !slot.Reserved {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("cancelled record was committed or the reservation was kept: %v %+v", snapshot.Data, slot)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestHotPublishBeyondGraceKeepsReservation(t *testing.T) {
	service, backend, keys, credential := onetimeBatchServices(t, config.Batch{Enabled: true, QueueCapacity: 4, MaxBatch: 1, WindowMS: 0, PublishConcurrency: 1})
	service.Hot = hot.New(backend.url, service.Cfg.InternalTokenPath, 10*time.Second, 1, 10)
	backend.sets = make(chan struct{}, 8)
	publishing := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock)
	backend.mu.Lock()
	backend.onSet = func() {
		once.Do(func() { close(publishing) })
		<-release
	}
	backend.mu.Unlock()
	authCtx := authenticateOnetime(t, service, credential)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	finished := make(chan BizResponse, 1)
	go func() {
		finished <- service.CreateContext(ctx, authCtx, map[string]any{"url": "https://8.8.8.8/slow-hot", "code": "sl01"})
	}()
	select {
	case <-publishing:
	case <-time.After(5 * time.Second):
		t.Fatal("request did not reach hot publication")
	}
	time.Sleep(commitGrace + 300*time.Millisecond)
	cancel()
	select {
	case response := <-finished:
		if response.Code != "create_cancelled" {
			t.Fatalf("response after grace: %+v", response)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("submit did not return after the grace period")
	}
	slot := onetimeSlot(t, keys, credential)
	if slot.Consumed || !slot.Reserved {
		t.Fatalf("committed record released the reservation: %+v", slot)
	}
	unblock()
	select {
	case <-backend.sets:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not complete hot publication")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		slot = onetimeSlot(t, keys, credential)
		if slot.Consumed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("worker did not consume the reservation: %+v", slot)
		}
		time.Sleep(10 * time.Millisecond)
	}
	snapshot, err := service.Perm.Snapshot()
	if err != nil || !snapshot.Data.Has("sl01") {
		t.Fatalf("committed record missing: %v %v", snapshot, err)
	}
}

func TestCancelledDedupWaiterKeepsReservation(t *testing.T) {
	service, backend, keys, credential := onetimeBatchServices(t, config.Batch{Enabled: true, QueueCapacity: 4, MaxBatch: 2, WindowMS: 50, PublishConcurrency: 1})
	service.Hot = hot.New(backend.url, service.Cfg.InternalTokenPath, 10*time.Second, 1, 10)
	backend.sets = make(chan struct{}, 8)
	publishing := make(chan struct{})
	dedupPublishing := make(chan struct{})
	release := make(chan struct{})
	dedupEntered := make(chan struct{})
	var seedSet, dedupSet bool
	backend.mu.Lock()
	backend.onSet = func() {
		if !seedSet {
			seedSet = true
			close(publishing)
			<-release
			return
		}
		if !dedupSet {
			dedupSet = true
			close(dedupPublishing)
			<-dedupEntered
		}
		<-release
	}
	backend.mu.Unlock()
	var unblockOnce sync.Once
	unblock := func() { unblockOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock)
	authCtx := authenticateOnetime(t, service, credential)
	seedDone := make(chan BizResponse, 1)
	go func() {
		seedDone <- service.CreateContext(context.Background(), &auth.Context{KeyType: "service"}, map[string]any{"url": "https://8.8.8.8/shared"})
	}()
	var creator BizResponse
	select {
	case creator = <-seedDone:
		if !creator.OK {
			t.Fatalf("creator response: %+v", creator)
		}
	case <-publishing:
		unblock()
		creator = <-seedDone
		if !creator.OK {
			t.Fatalf("creator response: %+v", creator)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dedupDone := make(chan BizResponse, 1)
	go func() {
		dedupDone <- service.CreateContext(ctx, authCtx, map[string]any{"url": "https://8.8.8.8/shared"})
	}()
	select {
	case <-dedupPublishing:
	case <-time.After(15 * time.Second):
		t.Fatal("dedup request did not reach hot publication")
	}
	time.Sleep(100 * time.Millisecond)
	graceDone := make(chan struct{})
	go func() {
		time.Sleep(commitGrace + 300*time.Millisecond)
		close(graceDone)
	}()
	cancel()
	select {
	case dedup := <-dedupDone:
		if dedup.Code != "create_cancelled" {
			t.Fatalf("dedup response after grace: %+v", dedup)
		}
	case <-graceDone:
		t.Fatal("dedup waiter did not return after the grace period")
	}
	slot := onetimeSlot(t, keys, credential)
	if slot.Consumed || !slot.Reserved {
		t.Fatalf("committed dedup released the reservation: %+v", slot)
	}
	unblock()
	close(dedupEntered)
	select {
	case <-backend.sets:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not complete hot publication")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		slot = onetimeSlot(t, keys, credential)
		if slot.Consumed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("worker did not consume the reservation: %+v", slot)
		}
		time.Sleep(10 * time.Millisecond)
	}
	data, ok := creator.Data.(CreateOK)
	if !ok {
		t.Fatalf("creator result: %+v", creator.Data)
	}
	code := data.ShortURL[len(service.Cfg.Site.Domain)+1:]
	snapshot, err := service.Perm.Snapshot()
	if err != nil || !snapshot.Data.Has(code) {
		t.Fatalf("shared record missing: %v %v", snapshot, err)
	}
}

func TestShutdownDuringPreparationRejectsBatch(t *testing.T) {
	service, backend := batchServices(t, config.Batch{Enabled: true, QueueCapacity: 4, MaxBatch: 1, WindowMS: 0, PublishConcurrency: 1})
	preparing := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	backend.mu.Lock()
	backend.onCheck = func() {
		once.Do(func() { close(preparing) })
		<-release
	}
	backend.mu.Unlock()
	finished := make(chan BizResponse, 1)
	go func() {
		finished <- service.CreateContext(context.Background(), &auth.Context{KeyType: "service"}, map[string]any{"url": "https://8.8.8.8/shutdown", "code": "sd01"})
	}()
	select {
	case <-preparing:
	case <-time.After(5 * time.Second):
		t.Fatal("request did not reach preparation")
	}
	shutdownDone := make(chan error, 1)
	go func() { shutdownDone <- service.Shutdown(context.Background()) }()
	time.Sleep(20 * time.Millisecond)
	close(release)
	if err := <-shutdownDone; err != nil {
		t.Fatal(err)
	}
	response := <-finished
	if response.Code != "service_stopping" || response.Committed {
		t.Fatalf("shutdown response: %+v", response)
	}
	snapshot, err := service.Perm.Snapshot()
	if err != nil || snapshot.Data.Has("sd01") {
		t.Fatalf("record committed during shutdown: %v %v", snapshot, err)
	}
}

func TestCancelledCreatorAndDedupDoNotPublish(t *testing.T) {
	service, backend, keys, credential := onetimeBatchServices(t, config.Batch{Enabled: true, QueueCapacity: 4, MaxBatch: 2, WindowMS: 300, PublishConcurrency: 1})
	commitEntered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	realCommit := service.queue.commit
	service.queue.commit = func(ctx context.Context, batch []createRequest) []createResult {
		once.Do(func() { close(commitEntered) })
		<-release
		return realCommit(ctx, batch)
	}
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock)
	authCtx := authenticateOnetime(t, service, credential)
	creatorCtx, cancelCreator := context.WithCancel(context.Background())
	defer cancelCreator()
	dedupCtx, cancelDedup := context.WithCancel(context.Background())
	defer cancelDedup()
	creatorDone := make(chan BizResponse, 1)
	dedupDone := make(chan BizResponse, 1)
	go func() {
		creatorDone <- service.CreateContext(creatorCtx, &auth.Context{KeyType: "service"}, map[string]any{"url": "https://8.8.8.8/both-cancelled"})
	}()
	go func() {
		dedupDone <- service.CreateContext(dedupCtx, authCtx, map[string]any{"url": "https://8.8.8.8/both-cancelled"})
	}()
	select {
	case <-commitEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("batch did not reach commit")
	}
	cancelCreator()
	cancelDedup()
	creator := <-creatorDone
	dedup := <-dedupDone
	if creator.Code != "create_cancelled" || dedup.Code != "create_cancelled" {
		t.Fatalf("cancelled responses: creator=%+v dedup=%+v", creator, dedup)
	}
	unblock()
	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelShutdown()
	if err := service.Shutdown(shutdownCtx); err != nil {
		t.Fatal(err)
	}
	snapshot, err := service.Perm.Snapshot()
	if err != nil || len(snapshot.Data) != 0 {
		t.Fatalf("cancelled batch committed records: %v %v", snapshot, err)
	}
	if writes := backend.writes.Load(); writes != 0 {
		t.Fatalf("cancelled batch published %d records to the hot store", writes)
	}
	slot := onetimeSlot(t, keys, credential)
	if slot.Consumed || slot.Reserved {
		t.Fatalf("cancelled dedup kept the reservation: %+v", slot)
	}
}

func TestExistingRecordKeptForLiveDedupDespiteCancelledCreator(t *testing.T) {
	service, backend, _, credential := onetimeBatchServices(t, config.Batch{Enabled: true, QueueCapacity: 4, MaxBatch: 2, WindowMS: 300, PublishConcurrency: 1})
	service.Hot = hot.New(backend.url, service.Cfg.InternalTokenPath, 10*time.Second, 1, 10)
	if err := store.WriteFileAtomic(service.Cfg.PermPath, []byte(`{"v":1,"d":{"ld01":{"id":"ld01","url":"https://8.8.8.8/live-dependent","lurl":"https://example.com/ld01"}}}`), 0o640, true); err != nil {
		t.Fatal(err)
	}
	if err := store.WriteFileAtomic(service.Cfg.TempPath, []byte(`{"v":1,"d":{"xt01":{"id":"xt01","url":"https://8.8.8.8/expired","lurl":"https://example.com/xt01","t":"2000-01-01T00:00:00+08:00"}}}`), 0o640, true); err != nil {
		t.Fatal(err)
	}
	backend.writes.Store(0)
	tempPerm := service.Cfg.TempPath + ".go.tmp-pending"
	prepared := make(chan struct{})
	var signalOnce sync.Once
	realCommit := service.queue.commit
	service.queue.commit = func(ctx context.Context, batch []createRequest) []createResult {
		hasCreator, hasDedup := false, false
		for _, request := range batch {
			if request.authCtx.KeyType == "service" {
				hasCreator = true
			} else {
				hasDedup = true
			}
		}
		if !hasCreator || !hasDedup {
			results := make([]createResult, len(batch))
			for index := range results {
				results[index] = createResult{response: Error("api_busy", "创建请求排队超时，请稍后重试", 429)}
			}
			return results
		}
		return realCommit(ctx, batch)
	}
	go func() {
		deadline := time.Now().Add(2 * time.Second)
		for {
			if _, err := os.Stat(tempPerm); err == nil {
				signalOnce.Do(func() { close(prepared) })
				return
			}
			if time.Now().After(deadline) {
				return
			}
		}
	}()
	published := make(chan struct{})
	var publishOnce sync.Once
	var republished atomic.Bool
	backend.mu.Lock()
	backend.onSet = func() {
		republished.Store(true)
		publishOnce.Do(func() { close(published) })
	}
	backend.mu.Unlock()
	authCtx := authenticateOnetime(t, service, credential)
	creatorCtx, cancelCreator := context.WithCancel(context.Background())
	defer cancelCreator()
	creatorDone := make(chan BizResponse, 1)
	dedupDone := make(chan BizResponse, 1)
	go func() {
		for {
			response := service.CreateContext(creatorCtx, &auth.Context{KeyType: "service"}, map[string]any{"url": "https://8.8.8.8/live-dependent"})
			if response.Code == "api_busy" && creatorCtx.Err() == nil {
				time.Sleep(50 * time.Millisecond)
				continue
			}
			creatorDone <- response
			return
		}
	}()
	go func() {
		for {
			response := service.CreateContext(context.Background(), authCtx, map[string]any{"url": "https://8.8.8.8/live-dependent"})
			if response.Code == "api_busy" {
				time.Sleep(100 * time.Millisecond)
				continue
			}
			dedupDone <- response
			return
		}
	}()
	select {
	case <-prepared:
	case <-time.After(5 * time.Second):
		t.Fatal("batch did not stage the temporary-store file")
	}
	cancelCreator()
	creator := <-creatorDone
	if creator.Code != "create_cancelled" {
		t.Fatalf("creator response: %+v", creator)
	}
	dedup := <-dedupDone
	deadlinePublish := time.Now().Add(5 * time.Second)
	for !republished.Load() {
		if time.Now().After(deadlinePublish) {
			t.Fatal("dedup did not republish the record")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !dedup.OK {
		t.Fatalf("live dedup response: %+v", dedup)
	}
	created, ok := dedup.Data.(CreateOK)
	if !ok || !created.Dedup {
		t.Fatalf("dedup result: %+v", dedup.Data)
	}
	snapshot, err := service.Perm.Snapshot()
	if err != nil || !snapshot.Data.Has("ld01") {
		t.Fatalf("record dropped despite a live dependent: %v %v", snapshot, err)
	}
	if writes := backend.writes.Load(); writes != 1 {
		t.Fatalf("hot writes=%d", writes)
	}
	if !created.KeyConsumed {
		t.Fatalf("live dedup did not consume its reservation: %+v", created)
	}
}

// TestSameBatchAbandonedCreatorTransfersToLiveDedup 在冷库临时文件写好之后取消批内创建者：
// 依赖该新记录的存活去重请求接管创建，事务按最新数据重新准备，其他批内创建不受影响。
func TestSameBatchAbandonedCreatorTransfersToLiveDedup(t *testing.T) {
	service, backend, _, credential := onetimeBatchServices(t, config.Batch{Enabled: true, QueueCapacity: 8, MaxBatch: 3, WindowMS: 300, PublishConcurrency: 2})
	service.Hot = hot.New(backend.url, service.Cfg.InternalTokenPath, 10*time.Second, 1, 10)
	permPath := service.Cfg.PermPath
	if err := store.WriteFileAtomic(service.Cfg.TempPath, []byte(`{"v":1,"d":{"xt02":{"id":"xt02","url":"https://8.8.8.8/expired","lurl":"https://example.com/xt02","t":"2000-01-01T00:00:00+08:00"}}}`), 0o640, true); err != nil {
		t.Fatal(err)
	}
	tempPerm := service.Cfg.TempPath + ".go.tmp-pending"
	prepared := make(chan struct{})
	var signalOnce sync.Once
	realCommit := service.queue.commit
	service.queue.commit = func(ctx context.Context, batch []createRequest) []createResult {
		hasCreator, hasDedup := false, false
		ordered := make([]createRequest, 0, len(batch))
		for _, request := range batch {
			url, _ := request.params["url"].(string)
			if url != "https://8.8.8.8/transferred" {
				continue
			}
			if request.authCtx.KeyType == "service" {
				hasCreator = true
				ordered = append(ordered, request)
			} else {
				hasDedup = true
			}
		}
		bystanders := make([]createRequest, 0, len(batch))
		dedups := make([]createRequest, 0, len(batch))
		for _, request := range batch {
			url, _ := request.params["url"].(string)
			if url == "https://8.8.8.8/transferred" && request.authCtx.KeyType != "service" {
				dedups = append(dedups, request)
			} else if url != "https://8.8.8.8/transferred" {
				bystanders = append(bystanders, request)
			}
		}
		if !hasCreator || !hasDedup || len(batch) != len(ordered)+len(dedups)+len(bystanders) {
			// 创建者与去重依赖必须进入同一批。
			results := make([]createResult, len(batch))
			for index := range results {
				results[index] = createResult{response: Error("api_busy", "创建请求排队超时，请稍后重试", 429)}
			}
			return results
		}
		// 创建者先于去重依赖进入事务，保证去重命中批内新记录。
		reordered := append(append(ordered, dedups...), bystanders...)
		committed := realCommit(ctx, reordered)
		byDone := make(map[chan createResult]createResult, len(reordered))
		for index, request := range reordered {
			byDone[request.done] = committed[index]
		}
		results := make([]createResult, len(batch))
		for index, request := range batch {
			results[index] = byDone[request.done]
		}
		return results
	}
	go func() {
		deadline := time.Now().Add(5 * time.Second)
		for {
			if _, err := os.Stat(tempPerm); err == nil {
				signalOnce.Do(func() { close(prepared) })
				return
			}
			if time.Now().After(deadline) {
				return
			}
		}
	}()
	authCtx := authenticateOnetime(t, service, credential)
	creatorCtx, cancelCreator := context.WithCancel(context.Background())
	defer cancelCreator()
	creatorDone := make(chan BizResponse, 1)
	dedupDone := make(chan BizResponse, 1)
	bystanderDone := make(chan BizResponse, 1)
	retryDeadline := time.Now().Add(10 * time.Second)
	go func() {
		for {
			response := service.CreateContext(creatorCtx, &auth.Context{KeyType: "service"}, map[string]any{"url": "https://8.8.8.8/transferred", "code": "tr01"})
			if response.Code == "api_busy" && creatorCtx.Err() == nil && time.Now().Before(retryDeadline) {
				time.Sleep(50 * time.Millisecond)
				continue
			}
			creatorDone <- response
			return
		}
	}()
	go func() {
		for {
			response := service.CreateContext(context.Background(), authCtx, map[string]any{"url": "https://8.8.8.8/transferred"})
			if response.Code == "api_busy" && time.Now().Before(retryDeadline) {
				time.Sleep(100 * time.Millisecond)
				continue
			}
			dedupDone <- response
			return
		}
	}()
	go func() {
		for {
			response := service.CreateContext(context.Background(), &auth.Context{KeyType: "service"}, map[string]any{"url": "https://8.8.8.8/bystander", "code": "by01"})
			if response.Code == "api_busy" && time.Now().Before(retryDeadline) {
				time.Sleep(50 * time.Millisecond)
				continue
			}
			bystanderDone <- response
			return
		}
	}()
	select {
	case <-prepared:
	case <-time.After(5 * time.Second):
		t.Fatal("batch did not stage the temporary-store file")
	}
	cancelCreator()
	creator := <-creatorDone
	if creator.Code != "create_cancelled" {
		t.Fatalf("creator response: %+v", creator)
	}
	dedup := <-dedupDone
	bystander := <-bystanderDone
	if !dedup.OK {
		t.Fatalf("live dedup response: %+v", dedup)
	}
	created, ok := dedup.Data.(CreateOK)
	if !ok || created.Dedup {
		t.Fatalf("transferred record was not reported as a new creation: %+v", dedup.Data)
	}
	if !bystander.OK {
		t.Fatalf("bystander response: %+v", bystander)
	}
	code := created.ShortURL[len(service.Cfg.Site.Domain)+1:]
	if code != "tr01" {
		t.Fatalf("transferred record changed its code: %s", code)
	}
	raw, err := os.ReadFile(permPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte(code)) || !bytes.Contains(raw, []byte("by01")) {
		t.Fatalf("committed file lost records: %s", raw)
	}
	snapshot, err := service.Perm.Snapshot()
	if err != nil || len(snapshot.Data) != 2 || !snapshot.Data.Has(code) || !snapshot.Data.Has("by01") {
		t.Fatalf("committed snapshot: %v %v", snapshot, err)
	}
	if !created.KeyConsumed {
		t.Fatalf("transferred creation did not consume its reservation: %+v", created)
	}
	if writes := backend.writes.Load(); writes != 2 {
		t.Fatalf("hot writes=%d", writes)
	}
}

// TestSameBatchAbandonedCreatorWithoutDependentDropsRecord 在临时文件写好之后取消
// 没有批内依赖的创建者：记录删除后事务重新准备，同批其他创建正常提交。
func TestSameBatchAbandonedCreatorWithoutDependentDropsRecord(t *testing.T) {
	service, backend, _, _ := onetimeBatchServices(t, config.Batch{Enabled: true, QueueCapacity: 8, MaxBatch: 2, WindowMS: 300, PublishConcurrency: 2})
	service.Hot = hot.New(backend.url, service.Cfg.InternalTokenPath, 10*time.Second, 1, 10)
	permPath := service.Cfg.PermPath
	tempPerm := service.Cfg.TempPath + ".go.tmp-pending"
	if err := store.WriteFileAtomic(service.Cfg.TempPath, []byte(`{"v":1,"d":{"xt03":{"id":"xt03","url":"https://8.8.8.8/expired","lurl":"https://example.com/xt03","t":"2000-01-01T00:00:00+08:00"}}}`), 0o640, true); err != nil {
		t.Fatal(err)
	}
	prepared := make(chan struct{})
	var signalOnce sync.Once
	realCommit := service.queue.commit
	service.queue.commit = func(ctx context.Context, batch []createRequest) []createResult {
		hasCreator, hasBystander := false, false
		for _, request := range batch {
			switch request.params["code"] {
			case "dp01":
				hasCreator = true
			case "by02":
				hasBystander = true
			}
		}
		if !hasCreator || !hasBystander {
			results := make([]createResult, len(batch))
			for index := range results {
				results[index] = createResult{response: Error("api_busy", "创建请求排队超时，请稍后重试", 429)}
			}
			return results
		}
		return realCommit(ctx, batch)
	}
	go func() {
		deadline := time.Now().Add(5 * time.Second)
		for {
			if _, err := os.Stat(tempPerm); err == nil {
				signalOnce.Do(func() { close(prepared) })
				return
			}
			if time.Now().After(deadline) {
				return
			}
		}
	}()
	creatorCtx, cancelCreator := context.WithCancel(context.Background())
	defer cancelCreator()
	creatorDone := make(chan BizResponse, 1)
	bystanderDone := make(chan BizResponse, 1)
	go func() {
		for {
			response := service.CreateContext(creatorCtx, &auth.Context{KeyType: "service"}, map[string]any{"url": "https://8.8.8.8/dropped", "code": "dp01"})
			if response.Code == "api_busy" && creatorCtx.Err() == nil {
				time.Sleep(50 * time.Millisecond)
				continue
			}
			creatorDone <- response
			return
		}
	}()
	go func() {
		for {
			response := service.CreateContext(context.Background(), &auth.Context{KeyType: "service"}, map[string]any{"url": "https://8.8.8.8/bystander", "code": "by02"})
			if response.Code == "api_busy" {
				time.Sleep(50 * time.Millisecond)
				continue
			}
			bystanderDone <- response
			return
		}
	}()
	select {
	case <-prepared:
	case <-time.After(5 * time.Second):
		t.Fatal("batch did not stage the temporary-store file")
	}
	cancelCreator()
	creator := <-creatorDone
	if creator.Code != "create_cancelled" {
		t.Fatalf("creator response: %+v", creator)
	}
	bystander := <-bystanderDone
	if !bystander.OK {
		t.Fatalf("bystander response: %+v", bystander)
	}
	snapshot, err := service.Perm.Snapshot()
	if err != nil || len(snapshot.Data) != 1 || !snapshot.Data.Has("by02") || snapshot.Data.Has("dp01") {
		t.Fatalf("committed snapshot kept the abandoned record: %v %v", snapshot, err)
	}
	raw, err := os.ReadFile(permPath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("dp01")) {
		t.Fatalf("staged file kept the abandoned record: %s", raw)
	}
	if writes := backend.writes.Load(); writes != 1 {
		t.Fatalf("hot writes=%d", writes)
	}
}

// TestSameBatchAllDependentsAbandonedDropsRecord 在临时文件写好之后取消创建者与
// 全部去重依赖：没有请求取得提交权，记录删除后事务重新准备，旁观者正常提交。
func TestSameBatchAllDependentsAbandonedDropsRecord(t *testing.T) {
	service, backend, _, credential := onetimeBatchServices(t, config.Batch{Enabled: true, QueueCapacity: 8, MaxBatch: 3, WindowMS: 300, PublishConcurrency: 2})
	service.Hot = hot.New(backend.url, service.Cfg.InternalTokenPath, 10*time.Second, 1, 10)
	permPath := service.Cfg.PermPath
	tempPerm := service.Cfg.TempPath + ".go.tmp-pending"
	if err := store.WriteFileAtomic(service.Cfg.TempPath, []byte(`{"v":1,"d":{"xt04":{"id":"xt04","url":"https://8.8.8.8/expired","lurl":"https://example.com/xt04","t":"2000-01-01T00:00:00+08:00"}}}`), 0o640, true); err != nil {
		t.Fatal(err)
	}
	prepared := make(chan struct{})
	var signalOnce sync.Once
	realCommit := service.queue.commit
	service.queue.commit = func(ctx context.Context, batch []createRequest) []createResult {
		creators := make([]createRequest, 0, 1)
		dedups := make([]createRequest, 0, 1)
		bystanders := make([]createRequest, 0, 1)
		for _, request := range batch {
			url, _ := request.params["url"].(string)
			switch {
			case url == "https://8.8.8.8/orphaned" && request.authCtx.KeyType == "service":
				creators = append(creators, request)
			case url == "https://8.8.8.8/orphaned":
				dedups = append(dedups, request)
			default:
				bystanders = append(bystanders, request)
			}
		}
		if len(creators) != 1 || len(dedups) != 1 {
			results := make([]createResult, len(batch))
			for index := range results {
				results[index] = createResult{response: Error("api_busy", "创建请求排队超时，请稍后重试", 429)}
			}
			return results
		}
		reordered := append(append(creators, dedups...), bystanders...)
		committed := realCommit(ctx, reordered)
		byDone := make(map[chan createResult]createResult, len(reordered))
		for index, request := range reordered {
			byDone[request.done] = committed[index]
		}
		results := make([]createResult, len(batch))
		for index, request := range batch {
			results[index] = byDone[request.done]
		}
		return results
	}
	go func() {
		deadline := time.Now().Add(5 * time.Second)
		for {
			if _, err := os.Stat(tempPerm); err == nil {
				signalOnce.Do(func() { close(prepared) })
				return
			}
			if time.Now().After(deadline) {
				return
			}
		}
	}()
	authCtx := authenticateOnetime(t, service, credential)
	creatorCtx, cancelCreator := context.WithCancel(context.Background())
	defer cancelCreator()
	dedupCtx, cancelDedup := context.WithCancel(context.Background())
	defer cancelDedup()
	creatorDone := make(chan BizResponse, 1)
	dedupDone := make(chan BizResponse, 1)
	bystanderDone := make(chan BizResponse, 1)
	retryDeadline := time.Now().Add(10 * time.Second)
	go func() {
		for {
			response := service.CreateContext(creatorCtx, &auth.Context{KeyType: "service"}, map[string]any{"url": "https://8.8.8.8/orphaned", "code": "or01"})
			if response.Code == "api_busy" && creatorCtx.Err() == nil && time.Now().Before(retryDeadline) {
				time.Sleep(50 * time.Millisecond)
				continue
			}
			creatorDone <- response
			return
		}
	}()
	go func() {
		for {
			response := service.CreateContext(dedupCtx, authCtx, map[string]any{"url": "https://8.8.8.8/orphaned"})
			if response.Code == "api_busy" && dedupCtx.Err() == nil && time.Now().Before(retryDeadline) {
				time.Sleep(100 * time.Millisecond)
				continue
			}
			dedupDone <- response
			return
		}
	}()
	go func() {
		for {
			response := service.CreateContext(context.Background(), &auth.Context{KeyType: "service"}, map[string]any{"url": "https://8.8.8.8/bystander", "code": "by03"})
			if response.Code == "api_busy" && time.Now().Before(retryDeadline) {
				time.Sleep(50 * time.Millisecond)
				continue
			}
			bystanderDone <- response
			return
		}
	}()
	select {
	case <-prepared:
	case <-time.After(5 * time.Second):
		t.Fatal("batch did not stage the temporary-store file")
	}
	cancelCreator()
	cancelDedup()
	creator := <-creatorDone
	if creator.Code != "create_cancelled" {
		t.Fatalf("creator response: %+v", creator)
	}
	dedup := <-dedupDone
	if dedup.Code != "create_cancelled" {
		t.Fatalf("dedup response: %+v", dedup)
	}
	bystander := <-bystanderDone
	if !bystander.OK {
		t.Fatalf("bystander response: %+v", bystander)
	}
	snapshot, err := service.Perm.Snapshot()
	if err != nil || len(snapshot.Data) != 1 || !snapshot.Data.Has("by03") || snapshot.Data.Has("or01") {
		t.Fatalf("committed snapshot kept the orphaned record: %v %v", snapshot, err)
	}
	raw, err := os.ReadFile(permPath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("or01")) {
		t.Fatalf("staged file kept the orphaned record: %s", raw)
	}
	if writes := backend.writes.Load(); writes != 1 {
		t.Fatalf("hot writes=%d", writes)
	}
}
