package link

import (
	"context"
	"errors"
	"log/slog"
	"math/rand"
	"sync"
	"time"

	"github.com/UeCook/Short_NURL/internal/auth"
	"github.com/UeCook/Short_NURL/internal/config"
	"github.com/UeCook/Short_NURL/internal/fslock"
	"github.com/UeCook/Short_NURL/internal/isoutil"
	"github.com/UeCook/Short_NURL/internal/store"
	"github.com/UeCook/Short_NURL/internal/urlguard"
)

// 自动短码排除单字符歧义 0/1/i/l/o，相邻字形另由 confusableCodePair 约束。
const genAlphabet = "23456789abcdefghjkmnpqrstuvwxyz"

// Create 执行创建短链（对齐 CreateLinkService::execute）。
func (s *Services) Create(authCtx *auth.Context, params map[string]any) BizResponse {
	return s.CreateContext(context.Background(), authCtx, params)
}

// CreateContext 允许请求取消等待或中止尚未提交的创建。
func (s *Services) CreateContext(ctx context.Context, authCtx *auth.Context, params map[string]any) BizResponse {
	complete := s.reservationCompleter(authCtx)
	var settleMu sync.Mutex
	decided := false
	decision := false
	confirmed := false
	settle := func(success bool) bool {
		if complete == nil {
			return true
		}
		settleMu.Lock()
		defer settleMu.Unlock()
		if !decided {
			decided, decision = true, success
		}
		if confirmed {
			return true
		}
		// 结算决定只确定一次；持久化遇到暂时性失败时允许后续调用按同一决定重试。
		for attempt := 0; attempt < 2 && !confirmed; attempt++ {
			confirmed = complete(decision)
		}
		if !confirmed {
			if decision {
				slog.Warn("[create] 无法确认一次性密钥消费", "prefix", authCtx.KeyPrefix)
			} else {
				slog.Warn("[create] 无法释放一次性密钥预约", "prefix", authCtx.KeyPrefix)
			}
		}
		return confirmed
	}
	if s.queue != nil && s.Cfg.Batch.Enabled {
		validated, response := validateCreateTarget(ctx, params)
		if response.Code != "" {
			settle(false)
			return response
		}
		result := s.queue.Submit(ctx, createRequest{ctx: ctx, authCtx: authCtx, params: params, validatedURL: validated, complete: settle})
		response = result.response
		response.Committed = result.committed
		return reportKeyConsumption(response, authCtx, result.keyConfirmed)
	}
	response, committed := s.createDirectResult(ctx, authCtx, params)
	response.Committed = committed
	consumptionConfirmed := settle(response.OK || committed)
	return reportKeyConsumption(response, authCtx, consumptionConfirmed)
}

// reportKeyConsumption 在成功创建但密钥消费未确认时补充响应警示。
func reportKeyConsumption(response BizResponse, authCtx *auth.Context, confirmed bool) BizResponse {
	if confirmed || authCtx == nil || !authCtx.Consumed || !response.OK {
		return response
	}
	created, ok := response.Data.(CreateOK)
	if !ok {
		return response
	}
	created.KeyConsumed = false
	created.KeyConsumptionUnconfirmed = true
	warning := "一次性密钥消费未确认，请勿重复使用该密钥。"
	if created.Warning != nil {
		warning = *created.Warning + warning
	}
	created.Warning = &warning
	response.Data = created
	return response
}

// validateCreateTarget 在入队前完成含 DNS 解析的目标校验，使用请求期限。
// 返回通过校验的目标链接，供批处理复用，避免重复 DNS 查询。
func validateCreateTarget(ctx context.Context, params map[string]any) (string, BizResponse) {
	raw, ok := params["url"].(string)
	if !ok {
		return "", Error("missing_url", "目标链接必须为字符串", 400)
	}
	raw = trimSpace(raw)
	if raw == "" {
		return "", Error("missing_url", "缺少目标链接", 400)
	}
	if err := urlguard.CheckContext(ctx, raw); err != nil {
		if ctx.Err() != nil {
			return "", cancelledCreate(ctx, ctx.Err()).response
		}
		return "", Error(err.Code, err.Message, 400)
	}
	return raw, BizResponse{}
}

// reservationCompleter 返回结算一次性预约的函数：success 为 true 时消费密钥，否则释放预约。
// 非一次性凭证返回 nil。
func (s *Services) reservationCompleter(authCtx *auth.Context) func(bool) bool {
	if authCtx == nil || !authCtx.Consumed || s.Auth == nil {
		return nil
	}
	return func(success bool) bool {
		ctx, cancel := context.WithTimeout(context.Background(), coldLockWait)
		defer cancel()
		return s.Auth.CompleteContext(ctx, authCtx, success)
	}
}

func (s *Services) createDirectResult(ctx context.Context, authCtx *auth.Context, params map[string]any) (BizResponse, bool) {
	requestCtx, cancelRequest := context.WithTimeout(ctx, mutationTimeout)
	defer cancelRequest()
	commitCtx := context.WithoutCancel(requestCtx)
	cfg := s.Cfg
	if err := cfg.ValidateLinkSettings(); err != nil {
		return Error("config_error", err.Error(), 500), false
	}

	// 目标链接
	rawURL, ok := params["url"]
	if !ok {
		return Error("missing_url", "目标链接必须为字符串", 400), false
	}
	urlStr, isStr := rawURL.(string)
	if !isStr {
		return Error("missing_url", "目标链接必须为字符串", 400), false
	}
	urlStr = trimSpace(urlStr)
	if urlStr == "" {
		return Error("missing_url", "缺少目标链接", 400), false
	}
	if verr := urlguard.CheckContext(requestCtx, urlStr); verr != nil {
		return Error(verr.Code, verr.Message, 400), false
	}

	// TTL
	var ttl int64
	if v, exists := params["ttl"]; exists {
		n, isInt := isPHPInt(v)
		if !isInt {
			return Error("invalid_ttl", "TTL 必须为整数", 400), false
		}
		ttl = n
	}
	if ttl < 0 || ttl > int64(cfg.Codes.TTLMax) {
		return Error("ttl_exceeded", "TTL 超限", 400), false
	}
	isTemp := ttl > 0

	// 短码
	code := ""
	if v, exists := params["code"]; exists {
		if sv, ok := v.(string); ok {
			code = trimSpace(sv)
		}
	}
	isCustom := !isEmptyPHP(code)

	isServiceKey := authCtx.KeyType == "service"
	svcCodeLength := 4
	if isServiceKey {
		svcCodeLength = cfg.Codes.SvcCodeLength
		if v, exists := params["len"]; exists {
			if n := phpIntval(v); n == 4 || n == 5 {
				svcCodeLength = int(n)
			}
		}
	}
	maxCodeLen := 4
	if isServiceKey {
		maxCodeLen = 5
	}

	if isCustom {
		code = lower(code)
		if !validCustomCode(code, maxCodeLen) {
			return Error("invalid_code", "后缀格式错误", 400), false
		}
		if isReserved(cfg.Codes.ReservedCodes, code) {
			return Error("reserved_code", "保留字", 400), false
		}
	}

	// 冷库是创建的提交点。热存储检查和发布都在双库锁之外。
	var urlLock, codeLock *opLock
	defer func() {
		codeLock.release()
		urlLock.release()
	}()
	if !isTemp && !isCustom {
		var err error
		urlLock, err = acquireOpLock(cfg.PermPath, "url:"+urlStr)
		if err != nil {
			return lockFailure(err), false
		}
	}

	hotReady := true
	if !cfg.Policy.ColdFallback {
		hotReady = s.Hot.CheckCreate(requestCtx) == nil
	}

	target, other := s.Perm, s.Temp
	if isTemp {
		target, other = s.Temp, s.Perm
	}
	var rejected BizResponse
	newRecord := false
	var dedupEntry map[string]any
	var expiresAt int64
	expStr := "0"
	waitCtx, cancelWait := context.WithTimeout(requestCtx, coldLockWait)
	defer cancelWait()
	var txRef *store.Tx
	dropCancelled := func(tx *store.Tx) (bool, error) {
		if tx == nil || !newRecord || requestCtx.Err() == nil {
			return false, nil
		}
		if err := tx.Delete(target.Path(), code); err != nil {
			return false, err
		}
		newRecord = false
		rejected = cancelledCreate(requestCtx, requestCtx.Err()).response
		return true, nil
	}
	_, err := store.WithTransactionHook(commitCtx, waitCtx, s.Perm, s.Temp, func(tx *store.Tx) (any, error) {
		txRef = tx

		if !isTemp && !isCustom {
			// 同 URL 的历史记录可能有多个短码，沿用字典序最小的结果。
			if existingCode, found := tx.LookupURL(urlStr); found {
				code, dedupEntry = existingCode, cloneEntry(tx, target.Path(), existingCode)
			}
		}

		if dedupEntry == nil {
			// 无论创建永久还是临时短链，均清理临时库中的已过期条目，
			// 避免过期临时短码阻塞永久短链或造成双库同码脏状态。
			if _, err := tx.CleanExpired(s.Temp.Path()); err != nil {
				return nil, err
			}
			if isCustom && (tx.Has(target.Path(), code) || tx.Has(other.Path(), code)) {
				rejected = Error("conflict", "已占用", 409)
				return nil, nil
			}
			if tx.Active(target.Path()) >= quotaLimit(cfg, isServiceKey, isTemp) {
				rejected = Error("quota_exceeded", "已达上限", 429)
				return nil, nil
			}
		}

		if !hotReady {
			rejected = Error("hot_store_unavailable", "热存储暂不可用，请稍后重试", 503)
			return nil, nil
		}
		if dedupEntry != nil || isCustom {
			var lockErr error
			codeLock, lockErr = acquireOpLock(cfg.PermPath, "code:"+code)
			if lockErr != nil {
				rejected = lockFailure(lockErr)
				return nil, nil
			}
		} else {
			for i := 0; i < 8; i++ {
				candidate := randomCode(svcCodeLength)
				if isReserved(cfg.Codes.ReservedCodes, candidate) || tx.Has(target.Path(), candidate) || tx.Has(other.Path(), candidate) {
					continue
				}
				var lockErr error
				codeLock, lockErr = acquireOpLock(cfg.PermPath, "code:"+candidate)
				if errors.Is(lockErr, fslock.ErrNotAcquired) {
					continue
				}
				if lockErr != nil {
					rejected = lockFailure(lockErr)
					return nil, nil
				}
				code = candidate
				break
			}
			if codeLock == nil {
				rejected = Error("gen_failed", "无法生成后缀", 500)
				return nil, nil
			}
		}

		if dedupEntry != nil {
			return nil, nil
		}
		entry := map[string]any{"id": code, "url": urlStr, "lurl": cfg.Site.Domain + "/" + code}
		if isTemp {
			expiresAt = time.Now().Unix() + ttl
			formatted, formatErr := isoutil.Format(expiresAt, cfg.Site.TzOffset)
			if formatErr != nil {
				slog.Error("[create] 时区配置无效", "err", formatErr)
				rejected = Error("config_error", "时区配置无效", 500)
				return nil, nil
			}
			expStr = formatted
			entry["t"] = expStr
		}
		if err := tx.Put(target.Path(), code, entry); err != nil {
			return nil, err
		}
		newRecord = true
		if _, err := dropCancelled(tx); err != nil {
			return nil, err
		}
		return nil, nil
	}, func() (bool, error) {
		if s.queue != nil && s.queue.draining.Load() {
			if rejected.Code == "" {
				rejected = Error("service_stopping", "服务正在停止", 503)
			}
			return false, errServiceStopping
		}
		return dropCancelled(txRef)
	})
	if err != nil {
		if errors.Is(err, errServiceStopping) {
			return rejected, false
		}
		if errors.Is(err, store.ErrCommitUnconfirmed) {
			slog.Error("[create] 冷存储回滚失败，按已提交处理", "err", err, "code", code)
			return Error("write_unconfirmed", "存储写入状态未确认，请稍后查询该短链", 500), newRecord
		}
		switch {
		case errors.Is(err, context.Canceled):
			return Error("create_cancelled", "创建请求已取消", 408), false
		case errors.Is(err, context.DeadlineExceeded):
			if requestCtx.Err() == nil {
				return Error("api_busy", "创建请求排队超时，请稍后重试", 429), false
			}
			return Error("create_timeout", "创建请求超时，请稍后重试", 504), false
		default:
			slog.Error("[create] 冷存储事务失败", "err", err)
			return Error("write_failed", "服务器内部错误", 500), false
		}
	}
	if rejected.Code != "" {
		return rejected, false
	}

	// 冷库已经提交。即使这时请求取消或 OpenResty 不可用，后台也能从冷库恢复。
	remainingTTL := int64(0)
	if isTemp {
		remainingTTL = expiresAt - time.Now().Unix()
	}
	publishCtx, cancelPublish := context.WithTimeout(commitCtx, mutationTimeout)
	defer cancelPublish()
	synced := false
	if !isTemp || remainingTTL > 0 {
		synced = s.Hot.SetWithRetryContext(publishCtx, code, urlStr, int(remainingTTL), expStr) == nil
	}
	if !synced && dedupEntry != nil && !cfg.Policy.ColdFallback {
		return Error("hot_store_unavailable", "热存储暂不可用，请稍后重试", 503), newRecord
	}
	var warning *string
	if !synced {
		slog.Warn("[create] 冷存储记录已保留，热同步未确认", "code", code)
		w := "短链已保存到冷存储，但未确认热存储同步，可能暂时无法访问，等待后台对账恢复。"
		warning = &w
	}
	shortURL := cfg.Site.Domain + "/" + code
	if dedupEntry != nil {
		shortURL, _ = store.FieldString(dedupEntry, "lurl")
	}
	var expOut *string
	if isTemp {
		expOut = &expStr
	}
	return Success(CreateOK{
		ShortURL:    shortURL,
		Exp:         expOut,
		Dedup:       dedupEntry != nil,
		Synced:      synced,
		Warning:     warning,
		KeyConsumed: authCtx.Consumed,
	}), newRecord
}

func cloneEntry(tx *store.Tx, path, code string) map[string]any {
	entry, _ := tx.Lookup(path, code)
	if entry == nil {
		return map[string]any{}
	}
	return entry
}

func quotaLimit(cfg *config.Config, isServiceKey, isTemp bool) int {
	if isServiceKey {
		if isTemp {
			return cfg.Quota.SvcTempLimit
		}
		return cfg.Quota.SvcPermLimit
	}
	if isTemp {
		return cfg.Quota.TempLimit
	}
	return cfg.Quota.PermLimit
}

func randomCode(n int) string {
	b := make([]byte, n)
	var allowed [len(genAlphabet)]byte
	for i := range b {
		count := 0
		for j := range genAlphabet {
			c := genAlphabet[j]
			if i > 0 && confusableCodePair(b[i-1], c) {
				continue
			}
			allowed[count] = c
			count++
		}
		// 直接从可用字符中选择，不占用外层的占用/保留字重试次数。
		b[i] = allowed[rand.Intn(count)]
	}
	return string(b)
}

// confusableCodePair 避免连续重复字符和容易粘连误读的字形组。
// m/n/r 可能拼成相似的竖笔画，u/v/w 可能拼成相似的谷形笔画。
// 仅限制自动生成，不改变自定义短码和已有短链的合法性。
func confusableCodePair(left, right byte) bool {
	if left == right {
		return true
	}
	switch left {
	case 'm', 'n', 'r':
		return right == 'm' || right == 'n' || right == 'r'
	case 'u', 'v', 'w':
		return right == 'u' || right == 'v' || right == 'w'
	default:
		return false
	}
}

func validCustomCode(code string, maxLen int) bool {
	if len(code) == 0 || len(code) > maxLen {
		return false
	}
	for i := 0; i < len(code); i++ {
		c := code[i]
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || c == '-' {
			continue
		}
		return false
	}
	return true
}

func isReserved(list []string, code string) bool {
	for _, r := range list {
		if r == code {
			return true
		}
	}
	return false
}

func trimSpace(s string) string {
	start, end := 0, len(s)
	for start < end && (s[start] == ' ' || s[start] == '\t' || s[start] == '\n' || s[start] == '\r' || s[start] == '\v' || s[start] == '\f') {
		start++
	}
	for end > start && (s[end-1] == ' ' || s[end-1] == '\t' || s[end-1] == '\n' || s[end-1] == '\r' || s[end-1] == '\v' || s[end-1] == '\f') {
		end--
	}
	return s[start:end]
}

func lower(s string) string {
	b := []byte(s)
	for i := range b {
		if b[i] >= 'A' && b[i] <= 'Z' {
			b[i] += 'a' - 'A'
		}
	}
	return string(b)
}
