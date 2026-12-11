package link

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/UeCook/Short_NURL/internal/auth"
	"github.com/UeCook/Short_NURL/internal/fslock"
	"github.com/UeCook/Short_NURL/internal/isoutil"
	"github.com/UeCook/Short_NURL/internal/store"
	"github.com/UeCook/Short_NURL/internal/urlguard"
)

type preparedCreate struct {
	url        string
	ttl        int64
	code       string
	custom     bool
	temporary  bool
	service    bool
	codeLength int
	authCtx    *auth.Context
	urlLock    *opLock
	codeLock   *opLock
	codeLocked bool
	codeFromTx bool
	entry      map[string]any
	dedup      bool
	newRecord  bool
	expiresAt  int64
	exp        string
	rejected   BizResponse
}

func prepareCreateContext(ctx context.Context, s *Services, authCtx *auth.Context, params map[string]any, validatedURL string) (*preparedCreate, BizResponse) {
	cfg := s.Cfg
	if err := cfg.ValidateLinkSettings(); err != nil {
		return nil, Error("config_error", err.Error(), 500)
	}
	raw, ok := params["url"].(string)
	if !ok {
		return nil, Error("missing_url", "目标链接必须为字符串", 400)
	}
	raw = trimSpace(raw)
	if raw == "" {
		return nil, Error("missing_url", "缺少目标链接", 400)
	}
	if raw != validatedURL {
		if err := urlguard.CheckContext(ctx, raw); err != nil {
			if ctx.Err() != nil {
				return nil, cancelledCreate(ctx, ctx.Err()).response
			}
			return nil, Error(err.Code, err.Message, 400)
		}
	}
	var ttl int64
	if value, exists := params["ttl"]; exists {
		number, valid := isPHPInt(value)
		if !valid {
			return nil, Error("invalid_ttl", "TTL 必须为整数", 400)
		}
		ttl = number
	}
	if ttl < 0 || ttl > int64(cfg.Codes.TTLMax) {
		return nil, Error("ttl_exceeded", "TTL 超限", 400)
	}
	request := &preparedCreate{url: raw, ttl: ttl, temporary: ttl > 0, service: authCtx.KeyType == "service", authCtx: authCtx, codeLength: 4, exp: "0"}
	if request.service {
		request.codeLength = cfg.Codes.SvcCodeLength
		if value, exists := params["len"]; exists {
			if number := phpIntval(value); number == 4 || number == 5 {
				request.codeLength = int(number)
			}
		}
	}
	if value, exists := params["code"]; exists {
		if code, ok := value.(string); ok {
			request.code = trimSpace(code)
		}
	}
	request.custom = !isEmptyPHP(request.code)
	if request.custom {
		request.code = lower(request.code)
		maxLength := 4
		if request.service {
			maxLength = 5
		}
		if !validCustomCode(request.code, maxLength) {
			return nil, Error("invalid_code", "后缀格式错误", 400)
		}
		if isReserved(cfg.Codes.ReservedCodes, request.code) {
			return nil, Error("reserved_code", "保留字", 400)
		}
	}
	return request, BizResponse{}
}

func (s *Services) createBatch(parent context.Context, requests []createRequest) []createResult {
	results := make([]createResult, len(requests))
	for index := range results {
		results[index] = createResult{response: Error("write_failed", "服务器内部错误", 500)}
	}
	prepared := make([]*preparedCreate, len(requests))
	pending := []int{}
	urlLocks := map[string]*opLock{}
	codeLocks := map[string]*opLock{}
	defer func() {
		for _, lock := range codeLocks {
			lock.release()
		}
		for _, lock := range urlLocks {
			lock.release()
		}
	}()
	for index, request := range requests {
		if request.state == nil {
			requests[index].state = new(requestState)
		}
		request = requests[index]
		if createAbandoned(request) {
			results[index] = abandonedCreate(request)
			continue
		}
		requestCtx := request.ctx
		if requestCtx == nil {
			requestCtx = parent
		}
		value, rejection := prepareCreateContext(context.WithoutCancel(requestCtx), s, request.authCtx, request.params, request.validatedURL)
		if rejection.Code != "" {
			results[index] = createResult{response: rejection}
			continue
		}
		if !value.temporary && !value.custom {
			lockName := opLockName("url:" + value.url)
			if lock, exists := urlLocks[lockName]; exists {
				value.urlLock = lock
			} else {
				lock, lockErr := acquireOpLock(s.Cfg.PermPath, "url:"+value.url)
				if lockErr != nil {
					results[index] = createResult{response: lockFailure(lockErr)}
					continue
				}
				urlLocks[lockName] = lock
				value.urlLock = lock
			}
		}
		prepared[index] = value
		pending = append(pending, index)
	}
	if len(pending) == 0 {
		return results
	}
	ctx, cancelCommit := context.WithTimeout(context.WithoutCancel(parent), mutationTimeout)
	defer cancelCommit()
	hotReady := true
	if !s.Cfg.Policy.ColdFallback {
		hotReady = s.Hot.CheckCreate(ctx) == nil
	}
	waitCtx, cancelWait := context.WithTimeout(ctx, coldLockWait)
	defer cancelWait()
	var txRef *store.Tx
	var commitMu sync.Mutex
	// markCommitting 返回是否修改了事务数据；修改后调用方必须重新准备写入。
	markCommitting := func() (bool, error) {
		commitMu.Lock()
		defer commitMu.Unlock()
		changed := false
		for _, index := range pending {
			request := prepared[index]
			if (!request.newRecord && !request.dedup) || request.rejected.Code != "" {
				continue
			}
			if requests[index].state == nil || requests[index].state.isCommitting() {
				continue
			}
			if !requests[index].state.beginCommit() {
				request.rejected = abandonedCreate(requests[index]).response
				if request.newRecord {
					if err := transferOrDropAbandoned(s, txRef, prepared, pending, requests, index); err != nil {
						return changed, err
					}
					changed = true
				}
				continue
			}
		}
		return changed, nil
	}
	_, err := store.WithTransactionHook(ctx, waitCtx, s.Perm, s.Temp, func(tx *store.Tx) (any, error) {
		txRef = tx
		if _, cleanErr := tx.CleanExpired(s.Temp.Path()); cleanErr != nil {
			return nil, cleanErr
		}
		for _, index := range pending {
			request := prepared[index]
			if request.rejected.Code != "" {
				continue
			}
			if createAbandoned(requests[index]) {
				request.rejected = abandonedCreate(requests[index]).response
				continue
			}
			target, other := s.Perm, s.Temp
			if request.temporary {
				target, other = s.Temp, s.Perm
			}
			if !request.temporary && !request.custom {
				code, found := tx.LookupURL(request.url)
				if found {
					request.code = code
					request.dedup = true
					request.codeFromTx = true
					request.entry, _ = tx.Lookup(target.Path(), code)
				}
			}
			if !request.dedup {
				if request.custom && (tx.Has(target.Path(), request.code) || tx.Has(other.Path(), request.code)) {
					request.rejected = Error("conflict", "已占用", 409)
					continue
				}
				if tx.Active(target.Path()) >= quotaLimit(s.Cfg, request.service, request.temporary) {
					request.rejected = Error("quota_exceeded", "已达上限", 429)
					continue
				}
			}
			if !hotReady {
				request.rejected = Error("hot_store_unavailable", "热存储暂不可用，请稍后重试", 503)
				continue
			}
			if request.custom || request.codeFromTx {
				lockName := opLockName("code:" + request.code)
				if lock, exists := codeLocks[lockName]; exists {
					request.codeLock = lock
					request.codeLocked = true
				} else {
					lock, lockErr := acquireOpLock(s.Cfg.PermPath, "code:"+request.code)
					if lockErr != nil {
						request.rejected = lockFailure(lockErr)
						continue
					}
					codeLocks[lockName] = lock
					request.codeLock = lock
					request.codeLocked = true
				}
			} else {
				for attempt := 0; attempt < 8; attempt++ {
					candidate := randomCode(request.codeLength)
					if isReserved(s.Cfg.Codes.ReservedCodes, candidate) || tx.Has(target.Path(), candidate) || tx.Has(other.Path(), candidate) {
						continue
					}
					lockName := opLockName("code:" + candidate)
					if lock, exists := codeLocks[lockName]; exists {
						request.code = candidate
						request.codeLock = lock
						request.codeLocked = true
						break
					}
					lock, lockErr := acquireOpLock(s.Cfg.PermPath, "code:"+candidate)
					if errors.Is(lockErr, fslock.ErrNotAcquired) {
						continue
					}
					if lockErr != nil {
						request.rejected = lockFailure(lockErr)
						break
					}
					codeLocks[lockName] = lock
					request.code = candidate
					request.codeLock = lock
					request.codeLocked = true
					break
				}
				if request.codeLock == nil {
					request.rejected = Error("gen_failed", "无法生成后缀", 500)
					continue
				}
			}
			if request.dedup {
				continue
			}
			entry := map[string]any{"id": request.code, "url": request.url, "lurl": s.Cfg.Site.Domain + "/" + request.code}
			if request.temporary {
				request.expiresAt = time.Now().Unix() + request.ttl
				formatted, formatErr := isoutil.Format(request.expiresAt, s.Cfg.Site.TzOffset)
				if formatErr != nil {
					request.rejected = Error("config_error", "时区配置无效", 500)
					continue
				}
				request.exp = formatted
				entry["t"] = formatted
			}
			request.entry = entry
			if err := tx.Put(target.Path(), request.code, entry); err != nil {
				return nil, err
			}
			request.newRecord = true
		}
		if _, err := dropCancelledCreates(s, tx, prepared, pending, requests); err != nil {
			return nil, err
		}
		return nil, nil
	}, func() (bool, error) {
		if s.queue != nil && s.queue.draining.Load() {
			for _, index := range pending {
				request := prepared[index]
				if request.rejected.Code == "" {
					request.rejected = Error("service_stopping", "服务正在停止", 503)
				}
			}
			return false, errServiceStopping
		}
		for {
			changed, err := dropCancelledCreates(s, txRef, prepared, pending, requests)
			if err != nil {
				return false, err
			}
			if changed {
				return true, nil
			}
			marked, err := markCommitting()
			if err != nil {
				return false, err
			}
			dropped, err := dropCancelledCreates(s, txRef, prepared, pending, requests)
			if err != nil {
				return false, err
			}
			if !marked && !dropped {
				return false, nil
			}
			return true, nil
		}
	})
	if err == nil {
		// 去重命中不产生文件写入，提交前钩子不会执行；事务成功后在此标记。
		if _, markErr := markCommitting(); markErr != nil {
			slog.Error("[create] 提交标记失败", "err", markErr)
		}
		for _, index := range pending {
			request := prepared[index]
			if request.dedup && request.rejected.Code == "" && createAbandoned(requests[index]) {
				request.rejected = abandonedCreate(requests[index]).response
			}
		}
	}
	if errors.Is(err, store.ErrCommitUnconfirmed) {
		// 磁盘可能保留新数据：凡写入过记录的请求都按已提交结算，不释放一次性预约。
		for _, index := range pending {
			results[index] = createResult{
				response:  Error("write_unconfirmed", "存储写入状态未确认，请稍后查询该短链", 500),
				committed: prepared[index].newRecord,
			}
		}
		return results
	}
	for _, index := range pending {
		request := prepared[index]
		if request.rejected.Code != "" {
			results[index] = createResult{response: request.rejected}
			continue
		}
		if err != nil {
			results[index] = createResult{response: createStoreError(parent, err)}
			continue
		}
		results[index] = createResult{committed: request.newRecord}
	}
	if err != nil {
		return results
	}
	publishRequests(ctx, s, prepared, pending, results)
	return results
}

func publishRequests(ctx context.Context, s *Services, prepared []*preparedCreate, pending []int, results []createResult) {
	semaphore := make(chan struct{}, s.Cfg.Batch.PublishConcurrency)
	var group sync.WaitGroup
	groups := map[string][]int{}
	snapshot, _ := s.Perm.Snapshot()
	for _, index := range pending {
		if prepared[index].rejected.Code != "" {
			continue
		}
		if !results[index].committed && !prepared[index].dedup {
			continue
		}
		if prepared[index].dedup && !results[index].committed && (snapshot == nil || !snapshot.Data.Has(prepared[index].code)) {
			results[index].response = Error("write_failed", "去重目标记录已不存在，请重试", 500)
			continue
		}
		code := prepared[index].code
		groups[code] = append(groups[code], index)
	}
	for _, indexes := range groups {
		group.Add(1)
		go func(indexes []int) {
			defer group.Done()
			semaphore <- struct{}{}
			defer func() { <-semaphore }()
			leader := indexes[0]
			for _, index := range indexes {
				if !prepared[index].dedup {
					leader = index
					break
				}
			}
			synced := publishHot(ctx, s, prepared[leader])
			for _, index := range indexes {
				results[index].response = createResponse(s, prepared[index], synced)
			}
		}(indexes)
	}
	group.Wait()
}

func publishHot(parent context.Context, s *Services, request *preparedCreate) (synced bool) {
	defer func() {
		if recovered := recover(); recovered != nil {
			slog.Error("[create] 热发布异常", "panic", recovered, "code", request.code)
			synced = false
		}
	}()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), mutationTimeout)
	defer cancel()
	remaining := int64(0)
	if request.temporary {
		remaining = request.expiresAt - time.Now().Unix()
	}
	if !request.temporary || remaining > 0 {
		synced = s.Hot.SetWithRetryContext(ctx, request.code, request.url, int(remaining), request.exp) == nil
	}
	return synced
}

func createResponse(s *Services, request *preparedCreate, synced bool) BizResponse {
	if !synced && request.dedup && !s.Cfg.Policy.ColdFallback {
		return Error("hot_store_unavailable", "热存储暂不可用，请稍后重试", 503)
	}
	var warning *string
	if !synced {
		message := "短链已保存到冷存储，但未确认热存储同步，可能暂时无法访问，等待后台对账恢复。"
		warning = &message
	}
	shortURL := s.Cfg.Site.Domain + "/" + request.code
	if request.dedup {
		shortURL, _ = store.FieldString(request.entry, "lurl")
	}
	var expiration *string
	if request.temporary {
		expiration = &request.exp
	}
	return Success(CreateOK{ShortURL: shortURL, Exp: expiration, Dedup: request.dedup, Synced: synced, Warning: warning, KeyConsumed: request.authCtx.Consumed})
}

func hasLiveDependent(prepared []*preparedCreate, pending []int, requests []createRequest, code string) bool {
	for _, index := range pending {
		request := prepared[index]
		if !request.dedup || !request.codeFromTx || request.code != code || request.rejected.Code != "" {
			continue
		}
		if createAbandoned(requests[index]) {
			continue
		}
		return true
	}
	return false
}

// transferOrDropAbandoned 用一次候选遍历决定已放弃创建者记录的归属：
// 首个取得提交权的存活去重依赖承担该次创建，原创建者随即失去记录归属；
// 没有候选取得提交权时删除记录。两种结果都要求调用方重新准备写入。
func transferOrDropAbandoned(s *Services, tx *store.Tx, prepared []*preparedCreate, pending []int, requests []createRequest, creatorIndex int) error {
	creator := prepared[creatorIndex]
	for _, index := range pending {
		dependent := prepared[index]
		if !dependent.dedup || !dependent.codeFromTx || dependent.code != creator.code || dependent.rejected.Code != "" {
			continue
		}
		if requests[index].state == nil {
			continue
		}
		if createAbandoned(requests[index]) || !requests[index].state.beginCommit() {
			continue
		}
		dependent.dedup = false
		dependent.newRecord = true
		dependent.codeFromTx = false
		dependent.entry = creator.entry
		creator.newRecord = false
		target := s.Perm
		if creator.temporary {
			target = s.Temp
		}
		return tx.Put(target.Path(), creator.code, creator.entry)
	}
	target := s.Perm
	if creator.temporary {
		target = s.Temp
	}
	if err := tx.Delete(target.Path(), creator.code); err != nil {
		return err
	}
	creator.newRecord = false
	for _, index := range pending {
		dependent := prepared[index]
		if dependent.dedup && dependent.codeFromTx && dependent.code == creator.code && dependent.rejected.Code == "" {
			if createAbandoned(requests[index]) {
				dependent.rejected = abandonedCreate(requests[index]).response
			} else {
				dependent.rejected = Error("create_cancelled", "同批创建请求已取消，请重试", 408)
			}
		}
	}
	return nil
}

// dropCancelledCreates 删除已取消且无存活去重依赖的新建记录，并拒绝依赖该记录的批内去重请求；提交前再次执行。
func dropCancelledCreates(s *Services, tx *store.Tx, prepared []*preparedCreate, pending []int, requests []createRequest) (bool, error) {
	if tx == nil {
		return false, nil
	}
	changed := false
	for _, index := range pending {
		request := prepared[index]
		if request.rejected.Code != "" || request.dedup || !request.newRecord {
			continue
		}
		if !createAbandoned(requests[index]) {
			continue
		}
		if hasLiveDependent(prepared, pending, requests, request.code) {
			continue
		}
		target := s.Perm
		if request.temporary {
			target = s.Temp
		}
		if err := tx.Delete(target.Path(), request.code); err != nil {
			return changed, err
		}
		request.newRecord = false
		changed = true
		request.rejected = abandonedCreate(requests[index]).response
		for _, other := range pending {
			dependent := prepared[other]
			if dependent.dedup && dependent.codeFromTx && dependent.code == request.code && dependent.rejected.Code == "" {
				if createAbandoned(requests[other]) {
					dependent.rejected = abandonedCreate(requests[other]).response
				} else {
					dependent.rejected = Error("create_cancelled", "同批创建请求已取消，请重试", 408)
				}
			}
		}
	}
	return changed, nil
}

func createStoreError(ctx context.Context, err error) BizResponse {
	if errors.Is(err, errServiceStopping) {
		return Error("service_stopping", "服务正在停止", 503)
	}
	if errors.Is(err, context.Canceled) {
		return Error("create_cancelled", "创建请求已取消", 408)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return Error("api_busy", "创建请求排队超时，请稍后重试", 429)
	}
	return Error("write_failed", "服务器内部错误", 500)
}
