package link

import (
	"encoding/json"
	"iter"
	"log/slog"
	"slices"
	"strconv"

	"github.com/UeCook/Short_NURL/internal/auth"
	"github.com/UeCook/Short_NURL/internal/isoutil"
	"github.com/UeCook/Short_NURL/internal/store"
)

// ListRows 按种类和短码顺序访问同一次查询取得的只读快照。
type ListRows struct {
	Permanent iter.Seq[ListItem]
	Temporary iter.Seq[ListItem]
}

func (s *Services) ListRows(authCtx *auth.Context) BizResponse {
	if authCtx.KeyType == "onetime" {
		return Error("onetime_forbidden", "一次性密钥无权进行短链管理", 403)
	}

	perm, err := s.Perm.Snapshot()
	if err != nil {
		slog.Error("[list] 冷存储读取失败", "err", err)
		return Error("data_corrupted", "数据文件损坏", 500)
	}
	temp, err := s.Temp.Snapshot()
	if err != nil {
		slog.Error("[list] 冷存储读取失败", "err", err)
		return Error("data_corrupted", "数据文件损坏", 500)
	}

	return Success(ListRows{Permanent: listRows(perm, false), Temporary: listRows(temp, true)})
}

func listRows(snapshot *store.Snapshot, temporary bool) iter.Seq[ListItem] {
	return func(yield func(ListItem) bool) {
		for _, code := range snapshot.Codes {
			item, _ := snapshot.Data.Entry(code)
			var expiration any = "permanent"
			if temporary {
				expiration = item["t"]
				if isoutil.IsExpired(expiration) {
					continue
				}
			}
			if !yield(ListItem{
				ID:   fieldOr(item, "id", code),
				URL:  fieldOr(item, "url", ""),
				LURL: fieldOr(item, "lurl", ""),
				Exp:  expiration,
			}) {
				return
			}
		}
	}
}

// List 返回升序短码的扁平列表。
func (s *Services) List(authCtx *auth.Context) BizResponse {
	result := s.ListRows(authCtx)
	if !result.OK {
		return result
	}
	rows := result.Data.(ListRows)
	items := slices.AppendSeq([]ListItem{}, rows.Permanent)
	return Success(slices.AppendSeq(items, rows.Temporary))
}

// ListGrouped 转换为 v1.11.0 的分组结构。
func (s *Services) ListGrouped(authCtx *auth.Context) BizResponse {
	result := s.ListRows(authCtx)
	if !result.OK {
		return result
	}
	rows := result.Data.(ListRows)
	return Success(GroupedList{
		Permanent: slices.AppendSeq([]ListItem{}, rows.Permanent),
		Temporary: slices.AppendSeq([]ListItem{}, rows.Temporary),
	})
}

// Stat 配额与热存储计数。
func (s *Services) Stat(authCtx *auth.Context) BizResponse {
	cfg := s.Cfg
	if authCtx.KeyType == "onetime" {
		return Error("onetime_forbidden", "一次性密钥无权进行短链管理", 403)
	}

	perm, err := s.Perm.Snapshot()
	if err != nil {
		slog.Error("[stat] 冷存储读取失败", "err", err)
		return Error("data_corrupted", "数据文件损坏", 500)
	}
	temp, err := s.Temp.Snapshot()
	if err != nil {
		slog.Error("[stat] 冷存储读取失败", "err", err)
		return Error("data_corrupted", "数据文件损坏", 500)
	}
	permActive := store.CountActive(perm.Data)
	tempActive := store.CountActive(temp.Data)

	isServiceKey := authCtx.KeyType == "service"
	permLimit := cfg.Quota.PermLimit
	tempLimit := cfg.Quota.TempLimit
	if isServiceKey {
		permLimit = cfg.Quota.SvcPermLimit
		tempLimit = cfg.Quota.SvcTempLimit
	}

	var hotPermCount, hotTempCount any
	hotAvailable := false
	hotCapacityDegraded := false
	if p, t, degraded, ok := s.Hot.StatWithCapacity(); ok {
		hotPermCount, hotTempCount = p, t
		hotAvailable = true
		hotCapacityDegraded = degraded
		if toInt(p) != permActive || toInt(t) != tempActive {
			slog.Warn("[stat] 热冷计数漂移",
				"hot_perm", p, "cold_perm", permActive,
				"hot_temp", t, "cold_temp", tempActive)
		}
	} else {
		slog.Warn("[stat] 热存储不可用，使用冷存储计数",
			"cold_perm", permActive, "cold_temp", tempActive)
	}

	return Success(StatOK{
		PermCount:           permActive,
		PermLimit:           permLimit,
		TempCount:           tempActive,
		TempLimit:           tempLimit,
		HotPermCount:        hotPermCount,
		HotTempCount:        hotTempCount,
		HotAvailable:        hotAvailable,
		HotCapacityDegraded: hotCapacityDegraded,
	})
}

// Get 单条查询。
func (s *Services) Get(authCtx *auth.Context, code string) BizResponse {
	if authCtx.KeyType == "onetime" {
		return Error("onetime_forbidden", "一次性密钥无权进行短链管理", 403)
	}
	code = trimSpace(code)
	if isEmptyPHP(code) {
		return Error("missing_code", "缺少短链后缀", 400)
	}
	code = lower(code)

	perm, err := s.Perm.Snapshot()
	if err != nil {
		slog.Error("[get] 冷存储读取失败", "err", err)
		return Error("data_corrupted", "数据文件损坏", 500)
	}
	if perm.Data.Has(code) {
		item, ok := perm.Data.Entry(code)
		id, hasID := store.FieldString(item, "id")
		u, hasURL := store.FieldString(item, "url")
		l, hasLURL := store.FieldString(item, "lurl")
		if !ok || !hasID || !hasURL || !hasLURL {
			return Error("data_corrupted", "数据条目损坏", 500)
		}
		return Success(GetOK{ID: id, URL: u, LURL: l, Exp: "permanent"})
	}

	temp, err := s.Temp.Snapshot()
	if err != nil {
		slog.Error("[get] 冷存储读取失败", "err", err)
		return Error("data_corrupted", "数据文件损坏", 500)
	}
	if temp.Data.Has(code) {
		item, ok := temp.Data.Entry(code)
		id, hasID := store.FieldString(item, "id")
		u, hasURL := store.FieldString(item, "url")
		l, hasLURL := store.FieldString(item, "lurl")
		if !ok || !hasID || !hasURL || !hasLURL {
			return Error("data_corrupted", "数据条目损坏", 500)
		}
		if isoutil.IsExpired(item["t"]) {
			return Error("expired", "该短链已过期", 404)
		}
		return Success(GetOK{ID: id, URL: u, LURL: l, Exp: item["t"]})
	}

	return Error("not_found", "该短链不存在", 404)
}

func fieldOr(m map[string]any, key, fallback string) string {
	if v, ok := store.FieldString(m, key); ok {
		return v
	}
	return fallback
}

func toInt(v any) int {
	switch t := v.(type) {
	case float64:
		return int(t)
	case int:
		return t
	case int64:
		return int(t)
	case json.Number:
		n, err := strconv.Atoi(t.String())
		if err != nil {
			return -1
		}
		return n
	default:
		return -1
	}
}
