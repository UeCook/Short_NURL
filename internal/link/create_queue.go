package link

import (
	"context"
	"errors"
	"log/slog"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/UeCook/Short_NURL/internal/auth"
	"github.com/UeCook/Short_NURL/internal/config"
)

type createRequest struct {
	ctx          context.Context
	authCtx      *auth.Context
	params       map[string]any
	validatedURL string
	done         chan createResult
	complete     func(bool) bool
	state        *requestState
}

// requestState 是提交方与等待方共享的引用状态；批次按值传递时保持同一实例。
// 状态只能沿 等待→提交中 或 等待→已放弃 转换，两者互斥，由 CAS 决定归属。
type requestState struct {
	status atomic.Int32
}

const (
	requestWaiting    int32 = 0
	requestCommitting int32 = 1
	requestAbandoned  int32 = 2
)

func (state *requestState) beginCommit() bool {
	return state.status.CompareAndSwap(requestWaiting, requestCommitting)
}

func (state *requestState) abandon() bool {
	return state.status.CompareAndSwap(requestWaiting, requestAbandoned)
}

func (state *requestState) isAbandoned() bool {
	return state.status.Load() == requestAbandoned
}

func (state *requestState) isCommitting() bool {
	return state.status.Load() == requestCommitting
}

type createResult struct {
	response  BizResponse
	committed bool
	// keyConfirmed 表示一次性预约已消费；仅对需要消费的成功结果有意义。
	keyConfirmed bool
}

type createQueue struct {
	requests        chan *createRequest
	inflight        sync.WaitGroup
	mu              sync.RWMutex
	commit          func(context.Context, []createRequest) []createResult
	settings        config.Batch
	stopped         atomic.Bool
	workers         sync.WaitGroup
	once            sync.Once
	shutdownTimeout time.Duration
	draining        atomic.Bool
}

func newCreateQueue(settings config.Batch, commit func(context.Context, []createRequest) []createResult, shutdownTimeoutSec int) *createQueue {
	if shutdownTimeoutSec < 1 {
		shutdownTimeoutSec = 10
	}
	queue := &createQueue{
		requests:        make(chan *createRequest, settings.QueueCapacity),
		commit:          commit,
		settings:        settings,
		shutdownTimeout: time.Duration(shutdownTimeoutSec) * time.Second,
	}
	queue.workers.Add(1)
	go queue.run()
	return queue
}

func (queue *createQueue) Submit(ctx context.Context, request createRequest) createResult {
	request.done = make(chan createResult, 1)
	request.state = new(requestState)
	request.ctx = ctx
	if request.complete != nil {
		var settleMu sync.Mutex
		var settled bool
		complete := request.complete
		request.complete = func(success bool) bool {
			settleMu.Lock()
			defer settleMu.Unlock()
			if settled {
				return true
			}
			settled = complete(success)
			return settled
		}
	}
	// fail 只用于请求尚未入队的失败；入队后的结算由工作线程完成。
	fail := func(result createResult) createResult {
		request.state.abandon()
		if request.complete != nil {
			request.complete(false)
		}
		return result
	}
	if queue.stopped.Load() {
		return fail(createResult{response: Error("service_stopping", "服务正在停止", 503)})
	}
	if err := ctx.Err(); err != nil {
		return fail(cancelledCreate(ctx, err))
	}
	queue.mu.RLock()
	if queue.stopped.Load() {
		queue.mu.RUnlock()
		return fail(createResult{response: Error("service_stopping", "服务正在停止", 503)})
	}
	queue.inflight.Add(1)
	queued := &request
	select {
	case queue.requests <- queued:
		queue.mu.RUnlock()
	case <-ctx.Done():
		queue.inflight.Done()
		queue.mu.RUnlock()
		return fail(cancelledCreate(ctx, ctx.Err()))
	default:
		queue.inflight.Done()
		queue.mu.RUnlock()
		return fail(createResult{response: queueBusy()})
	}
	timer := time.NewTimer(commitGrace)
	defer timer.Stop()
	for {
		select {
		case result := <-request.done:
			return result
		case <-ctx.Done():
			if request.state.abandon() {
				queue.releaseAbandoned(&request)
				return cancelledCreate(ctx, ctx.Err())
			}
			select {
			case result := <-request.done:
				return result
			case <-timer.C:
				return cancelledCreate(ctx, ctx.Err())
			}
		case <-timer.C:
			if request.state.abandon() {
				queue.releaseAbandoned(&request)
				response := Error("api_busy", "创建请求排队超时，请稍后重试", 429)
				response.RetryAfter = 1
				return createResult{response: response}
			}
			timer.Reset(commitGrace)
		}
	}
}

// releaseAbandoned 及时释放已放弃请求的一次性预约；若工作线程随后取得提交权，
// 提交前钩子会删除该请求的新建记录，结算保持单次生效。
func (queue *createQueue) releaseAbandoned(request *createRequest) {
	if request.complete == nil {
		return
	}
	go request.complete(false)
}

func (queue *createQueue) run() {
	defer queue.workers.Done()
	for request := range queue.requests {
		queue.processBatch(request)
	}
}

func (queue *createQueue) processBatch(first *createRequest) {
	batch := []*createRequest{first}
	timer := time.NewTimer(time.Duration(queue.settings.WindowMS) * time.Millisecond)
	collecting := true
	for collecting && len(batch) < queue.settings.MaxBatch {
		select {
		case next, open := <-queue.requests:
			if !open {
				collecting = false
				break
			}
			batch = append(batch, next)
		case <-timer.C:
			collecting = false
		}
	}
	timer.Stop()
	remaining := batch[:0]
	for _, request := range batch {
		if request.state.isAbandoned() {
			request.done <- settleCreate(*request, abandonedCreate(*request))
			queue.inflight.Done()
			continue
		}
		remaining = append(remaining, request)
	}
	batch = remaining
	if len(batch) == 0 {
		return
	}
	if queue.draining.Load() {
		for _, request := range batch {
			request.done <- settleCreate(*request, createResult{response: Error("service_stopping", "服务正在停止", 503)})
			queue.inflight.Done()
		}
		return
	}
	timeout := mutationTimeout
	if queue.shutdownTimeout < timeout {
		timeout = queue.shutdownTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	requests := make([]createRequest, len(batch))
	for index, item := range batch {
		requests[index] = *item
	}
	results := queue.commitSafe(ctx, requests)
	cancel()
	for index, result := range results {
		batch[index].done <- settleCreate(*batch[index], result)
		queue.inflight.Done()
	}
}

func (queue *createQueue) commitSafe(ctx context.Context, batch []createRequest) (results []createResult) {
	results = make([]createResult, len(batch))
	for index := range results {
		results[index] = createResult{response: Error("write_failed", "服务器内部错误", 500)}
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			slog.Error("[create] 批处理异常", "panic", recovered, "stack", string(debug.Stack()))
		}
	}()
	committed := queue.commit(ctx, batch)
	if len(committed) == len(batch) {
		results = committed
	} else {
		slog.Error("[create] 批处理结果数量不符", "batch", len(batch), "results", len(committed))
		copy(results, committed)
	}
	return results
}

func (queue *createQueue) Shutdown(ctx context.Context) error {
	queue.mu.Lock()
	queue.stopped.Store(true)
	queue.draining.Store(true)
	queue.once.Do(func() { close(queue.requests) })
	queue.mu.Unlock()
	finished := make(chan struct{})
	go func() { queue.workers.Wait(); queue.inflight.Wait(); close(finished) }()
	select {
	case <-finished:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func queueBusy() BizResponse {
	response := Error("queue_full", "创建队列已满，请稍后查询或重试", 429)
	response.RetryAfter = 1
	return response
}

func cancelledCreate(ctx context.Context, err error) createResult {
	if errors.Is(err, context.Canceled) {
		return createResult{response: Error("create_cancelled", "创建请求已取消", 408)}
	}
	return createResult{response: Error("create_timeout", "创建请求超时", 504)}
}

var errServiceStopping = errors.New("服务正在停止")

// createAbandoned 表示请求方已放弃等待；提交中的请求不视为放弃。
func createAbandoned(request createRequest) bool {
	if request.state != nil {
		return request.state.isAbandoned()
	}
	return request.ctx != nil && request.ctx.Err() != nil
}

func abandonedCreate(request createRequest) createResult {
	if request.ctx != nil {
		if err := request.ctx.Err(); err != nil {
			return cancelledCreate(request.ctx, err)
		}
		return cancelledCreate(request.ctx, context.Canceled)
	}
	return createResult{response: Error("create_cancelled", "创建请求已取消", 408)}
}

// settleCreate 由工作线程结算一次性预约：成功结果消费密钥，失败结果释放预约。
// 结算只执行一次；已放弃等待的成功结果仍会消费密钥，确认状态随结果返回。
func settleCreate(request createRequest, result createResult) createResult {
	success := result.committed || result.response.OK
	if request.state != nil && !success {
		request.state.abandon()
	}
	if request.complete != nil {
		result.keyConfirmed = request.complete(success)
	}
	return result
}
