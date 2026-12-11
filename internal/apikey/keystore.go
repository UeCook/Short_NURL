// Package apikey 实现 KeyStore（Base58 明文凭证与一次性预约状态机）。
package apikey

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/UeCook/Short_NURL/internal/fslock"
	"github.com/UeCook/Short_NURL/internal/isoutil"
	"github.com/UeCook/Short_NURL/internal/store"
)

// Resident 常驻 Key 槽位。
type Resident struct {
	KeyHash    string `json:"key_hash,omitempty"`
	Credential string `json:"credential,omitempty"`
	KeyPrefix  string `json:"key_prefix"`
	Created    string `json:"created"`
	Expires    string `json:"expires"`
}

// Service 服务 Key 槽位。
type Service struct {
	KeyHash    string `json:"key_hash,omitempty"`
	Credential string `json:"credential,omitempty"`
	KeyPrefix  string `json:"key_prefix"`
	Created    string `json:"created"`
	Label      string `json:"label"`
}

// PoolSlot 一次性 Key 槽位。
type PoolSlot struct {
	KeyHash          *string `json:"key_hash,omitempty"`
	Credential       *string `json:"credential,omitempty"`
	KeyPrefix        string  `json:"key_prefix"`
	Created          string  `json:"created"`
	ReservedAt       *int64  `json:"reserved_at,omitempty"`
	ReservationToken *string `json:"reservation_token,omitempty"`
}

// File keys.json 的根结构。
type File struct {
	Resident    *Resident   `json:"resident"`
	OnetimePool []*PoolSlot `json:"onetime_pool"`
	Service     *Service    `json:"service"`
}

// KeyStore 密钥存储。
type KeyStore struct {
	operation chan struct{} // 同进程操作串行化，等待仍可通过 context 取消。
	path      string
	tz        string
	ttlDays   int
	poolSize  int
	now       func() int64
}

// New 构造 KeyStore。
func New(path, tz string, ttlDays, poolSize int) *KeyStore {
	return &KeyStore{
		operation: make(chan struct{}, 1),
		path:      path,
		tz:        tz,
		ttlDays:   ttlDays,
		poolSize:  poolSize,
		now:       func() int64 { return time.Now().Unix() },
	}
}

// Path 返回 keys.json 路径。
func (k *KeyStore) Path() string { return k.path }

// VerifyResult verify() 的返回值。
type VerifyResult struct {
	OK               bool
	KeyType          string
	Error            string // invalid / wrong_channel / backend_error
	ReservationToken string
}

func invalidResult() VerifyResult      { return VerifyResult{Error: "invalid"} }
func wrongChannelResult() VerifyResult { return VerifyResult{Error: "wrong_channel"} }
func backendErrorResult() VerifyResult { return VerifyResult{Error: "backend_error"} }
func successResult(t string, token string) VerifyResult {
	return VerifyResult{OK: true, KeyType: t, ReservationToken: token}
}

func matchesCredential(current, previous, raw string) bool {
	return current != "" && constantTimeEqual(current, raw) || previous != "" && constantTimeEqual(previous, raw)
}

func dereference(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func slotOccupied(slot *PoolSlot) bool {
	return slot.Credential != nil && *slot.Credential != "" || slot.KeyHash != nil && *slot.KeyHash != "" && *slot.KeyHash != "0"
}

func constantTimeEqual(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func generateRawKey() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return "su_" + Base58Encode(buf), nil
}

func randomHex(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// Verify 校验原始 Key，并在同一把锁内完成类型检查与一次性预约。
func (k *KeyStore) Verify(rawKey string, allowedTypes []string) VerifyResult {
	return k.VerifyContext(context.Background(), rawKey, allowedTypes)
}

// VerifyContext 允许调用方取消等待密钥存储锁。
func (k *KeyStore) VerifyContext(ctx context.Context, rawKey string, allowedTypes []string) VerifyResult {
	if rawKey == "" {
		return invalidResult()
	}
	if _, err := os.Stat(k.path); err != nil {
		if os.IsNotExist(err) {
			return invalidResult()
		}
		return backendErrorResult()
	}

	unlock, err := k.lock(ctx)
	if err != nil {
		return backendErrorResult()
	}
	defer unlock()

	now := k.now() // 获取锁可能等待，预约时限从实际验证时刻计算。
	keys, err := k.readLocked()
	if err != nil {
		return backendErrorResult()
	}
	if reapReservations(keys, now) {
		if err := k.writeLocked(keys); err != nil {
			return backendErrorResult()
		}
	}

	// 常驻 Key
	if keys.Resident != nil && matchesCredential(keys.Resident.Credential, keys.Resident.KeyHash, rawKey) {
		if !contains(allowedTypes, "resident") {
			return wrongChannelResult()
		}
		if keys.Resident.Expires == "" {
			return invalidResult()
		}
		ts, ok := isoutil.Parse(keys.Resident.Expires)
		if ok && ts > now {
			return successResult("resident", "")
		}
		return invalidResult()
	}

	// 服务 Key
	if keys.Service != nil && matchesCredential(keys.Service.Credential, keys.Service.KeyHash, rawKey) {
		if !contains(allowedTypes, "service") {
			return wrongChannelResult()
		}
		return successResult("service", "")
	}

	// 一次性 Key 池
	for _, slot := range keys.OnetimePool {
		if slot == nil || !slotOccupied(slot) {
			continue
		}
		if !matchesCredential(dereference(slot.Credential), dereference(slot.KeyHash), rawKey) {
			continue
		}
		if !contains(allowedTypes, "onetime") {
			return wrongChannelResult()
		}
		if slot.ReservedAt != nil && *slot.ReservedAt > 0 {
			return invalidResult()
		}
		token, err := randomHex(16)
		if err != nil {
			return backendErrorResult()
		}
		at := now
		slot.ReservedAt = &at
		slot.ReservationToken = &token
		if err := k.writeLocked(keys); err != nil {
			return backendErrorResult()
		}
		return successResult("onetime", token)
	}

	return invalidResult()
}

// CompleteOnetime 完成一次性 Key 预约；success 时消费，失败时释放。
func (k *KeyStore) CompleteOnetime(reservationToken string, success bool) bool {
	return k.CompleteOnetimeContext(context.Background(), reservationToken, success)
}

// CompleteOnetimeContext 在给定的期限内等待密钥存储锁。
func (k *KeyStore) CompleteOnetimeContext(ctx context.Context, reservationToken string, success bool) bool {
	if reservationToken == "" {
		return false
	}
	found := false
	err := k.withLockContext(ctx, func(keys *File) error {
		for _, slot := range keys.OnetimePool {
			if slot == nil || slot.ReservationToken == nil ||
				!constantTimeEqual(*slot.ReservationToken, reservationToken) {
				continue
			}
			if success || (k.now()-slotReservedAt(slot) >= 60) {
				slot.KeyHash, slot.Credential = nil, nil
			}
			slot.ReservedAt = nil
			slot.ReservationToken = nil
			found = true
			return k.writeLocked(keys)
		}
		return nil
	})
	return err == nil && found
}

// GenerateResident 生成新的常驻 Key，返回明文。
func (k *KeyStore) GenerateResident() (string, error) {
	var raw string
	err := k.withLock(func(keys *File) error {
		var err error
		raw, err = generateRawKey()
		if err != nil {
			return err
		}
		now := k.now()
		created, err := isoutil.Format(now, k.tz)
		if err != nil {
			return err
		}
		expires, err := isoutil.Format(now+int64(k.ttlDays)*86400, k.tz)
		if err != nil {
			return err
		}
		keys.Resident = &Resident{
			Credential: raw,
			KeyPrefix:  prefix8(raw),
			Created:    created,
			Expires:    expires,
		}
		return k.writeLocked(keys)
	})
	if err != nil {
		return "", err
	}
	return raw, nil
}

// FillPool 补充一次性 Key 池，返回新生成的明文列表。
func (k *KeyStore) FillPool() ([]string, error) {
	var newKeys []string
	var changed bool
	err := k.withLock(func(keys *File) error {
		reaped := reapReservations(keys, k.now())
		filled, err := fillPoolLocked(keys, k.now(), k.tz, k.poolSize)
		if err != nil {
			return err
		}
		newKeys = filled
		changed = reaped || len(filled) > 0
		if !changed {
			return nil
		}
		return k.writeLocked(keys)
	})
	if err != nil {
		return nil, err
	}
	return newKeys, nil
}

// ErrServiceExists 服务密钥已存在。
var ErrServiceExists = errors.New("服务密钥已存在，请先撤销旧密钥")

// Initialize 在一次持锁写入中补齐常驻密钥和一次性密钥池，返回新明文。
// 已有常驻密钥保持不变；失败时密钥文件不被修改。
func (k *KeyStore) Initialize() (resident string, onetime []string, err error) {
	err = k.withLock(func(keys *File) error {
		now := k.now()
		changed := reapReservations(keys, now)
		if keys.Resident == nil {
			raw, genErr := generateRawKey()
			if genErr != nil {
				return genErr
			}
			created, formatErr := isoutil.Format(now, k.tz)
			if formatErr != nil {
				return formatErr
			}
			expires, formatErr := isoutil.Format(now+int64(k.ttlDays)*86400, k.tz)
			if formatErr != nil {
				return formatErr
			}
			keys.Resident = &Resident{
				Credential: raw,
				KeyPrefix:  prefix8(raw),
				Created:    created,
				Expires:    expires,
			}
			resident = raw
			changed = true
		}
		filled, fillErr := fillPoolLocked(keys, now, k.tz, k.poolSize)
		if fillErr != nil {
			return fillErr
		}
		onetime = filled
		if !changed && len(onetime) == 0 {
			return nil
		}
		return k.writeLocked(keys)
	})
	if err != nil {
		return "", nil, err
	}
	return resident, onetime, nil
}

// fillPoolLocked 在持锁状态下补齐一次性池，返回新明文；不写文件。
func fillPoolLocked(keys *File, now int64, tz string, poolSize int) ([]string, error) {
	var newKeys []string
	for index, slot := range keys.OnetimePool {
		if slot == nil {
			slot = &PoolSlot{}
			keys.OnetimePool[index] = slot
		}
		if !slotOccupied(slot) {
			raw, err := generateRawKey()
			if err != nil {
				return nil, err
			}
			created, err := isoutil.Format(now, tz)
			if err != nil {
				return nil, err
			}
			slot.Credential = &raw
			slot.KeyPrefix = prefix8(raw)
			slot.Created = created
			slot.ReservedAt = nil
			slot.ReservationToken = nil
			newKeys = append(newKeys, raw)
		}
	}
	for len(keys.OnetimePool) < poolSize {
		raw, err := generateRawKey()
		if err != nil {
			return nil, err
		}
		created, err := isoutil.Format(now, tz)
		if err != nil {
			return nil, err
		}
		keys.OnetimePool = append(keys.OnetimePool, &PoolSlot{
			Credential: &raw,
			KeyPrefix:  prefix8(raw),
			Created:    created,
		})
		newKeys = append(newKeys, raw)
	}
	return newKeys, nil
}

// GenerateService 生成服务密钥。
func (k *KeyStore) GenerateService(label string) (string, error) {
	var raw string
	err := k.withLock(func(keys *File) error {
		if keys.Service != nil {
			return ErrServiceExists
		}
		var err error
		raw, err = generateRawKey()
		if err != nil {
			return err
		}
		created, err := isoutil.Format(k.now(), k.tz)
		if err != nil {
			return err
		}
		if label == "" {
			label = "default"
		}
		keys.Service = &Service{
			Credential: raw,
			KeyPrefix:  prefix8(raw),
			Created:    created,
			Label:      label,
		}
		return k.writeLocked(keys)
	})
	if err != nil {
		return "", err
	}
	return raw, nil
}

// Revoke 吊销指定类型的 Key：all / resident / onetime / service。
func (k *KeyStore) Revoke(kind string) error {
	return k.withLock(func(keys *File) error {
		switch kind {
		case "all":
			keys.Resident = nil
			keys.OnetimePool = nil
			keys.Service = nil
		case "resident":
			keys.Resident = nil
		case "onetime":
			keys.OnetimePool = nil
		case "service":
			keys.Service = nil
		default:
			return fmt.Errorf("无效的吊销类型: %s", kind)
		}
		return k.writeLocked(keys)
	})
}

// StatusItem 一次性 Key 池展示项。
type StatusItem struct {
	Prefix   string
	Created  string
	Consumed bool
	Reserved bool
}

// Status 密钥状态（不含明文）。
type Status struct {
	Resident             *Resident
	Service              *Service
	OnetimeCount         int
	OnetimeReservedCount int
	OnetimePoolSize      int
	OnetimePool          []StatusItem
}

// Status 读取当前密钥状态。
func (k *KeyStore) Status() (*Status, error) {
	var keys *File
	err := k.withLock(func(f *File) error {
		if reapReservations(f, k.now()) {
			if err := k.writeLocked(f); err != nil {
				return err
			}
		}
		keys = f
		return nil
	})
	if err != nil {
		return nil, err
	}
	return buildStatus(keys, k.poolSize), nil
}

func buildStatus(keys *File, poolSize int) *Status {
	st := &Status{
		Resident:        keys.Resident,
		Service:         keys.Service,
		OnetimePoolSize: poolSize,
	}
	for _, slot := range keys.OnetimePool {
		if slot == nil {
			continue
		}
		consumed := !slotOccupied(slot)
		reserved := !consumed && slot.ReservedAt != nil && *slot.ReservedAt > 0
		if reserved {
			st.OnetimeReservedCount++
		}
		if !consumed && !reserved {
			st.OnetimeCount++
		}
		prefix := slot.KeyPrefix
		if prefix == "" {
			prefix = "-"
		}
		created := slot.Created
		if created == "" {
			created = "-"
		}
		st.OnetimePool = append(st.OnetimePool, StatusItem{
			Prefix:   prefix,
			Created:  created,
			Consumed: consumed,
			Reserved: reserved,
		})
	}
	return st
}

// ── 内部 ────────────────────────────────────────────────────────

func (k *KeyStore) lock(ctx context.Context) (fslock.Unlock, error) {
	select {
	case k.operation <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		<-k.operation
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(k.path), 0o755); err != nil {
		<-k.operation
		return nil, err
	}
	unlock, err := fslock.AcquireContext(ctx, k.path+".lock")
	if err != nil {
		<-k.operation
		return nil, err
	}
	var once sync.Once
	var unlockErr error
	return func() error {
		once.Do(func() {
			defer func() { <-k.operation }()
			unlockErr = unlock()
		})
		return unlockErr
	}, nil
}

func (k *KeyStore) withLock(fn func(*File) error) error {
	return k.withLockContext(context.Background(), fn)
}

func (k *KeyStore) withLockContext(ctx context.Context, fn func(*File) error) error {
	unlock, err := k.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()

	keys, err := k.readLocked()
	if err != nil {
		return err
	}
	return fn(keys)
}

func (k *KeyStore) readLocked() (*File, error) {
	raw, err := os.ReadFile(k.path)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	return decodeFile(raw)
}

// ReadOnlyStatus 返回密钥状态，不清理预约，也不写入文件。
func (k *KeyStore) ReadOnlyStatus() (*Status, error) {
	unlock, err := k.lock(context.Background())
	if err != nil {
		return nil, err
	}
	defer unlock()
	keys, err := k.readLocked()
	if err != nil {
		return nil, err
	}
	return buildStatus(keys, k.poolSize), nil
}

func (k *KeyStore) writeLocked(keys *File) error {
	if keys.OnetimePool == nil {
		keys.OnetimePool = []*PoolSlot{}
	}
	payload, err := store.EncodePretty(keys)
	if err != nil {
		return err
	}
	// keys.json 含认证凭证，只允许属主读写。不继承旧文件的宽松权限：
	// 历史版本首次写入为 0644，收紧时不能继续沿用。
	mode := os.FileMode(0o600)
	return store.WriteFileAtomic(k.path, payload, mode, true)
}

func decodeFile(raw []byte) (*File, error) {
	if raw == nil {
		return &File{OnetimePool: []*PoolSlot{}}, nil
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, errors.New("keys.json 文件为空")
	}
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, errors.New("keys.json 数据损坏")
	}
	var keys File
	if err := json.Unmarshal(raw, &keys); err != nil {
		return nil, errors.New("keys.json 数据损坏")
	}
	if keys.OnetimePool == nil {
		keys.OnetimePool = []*PoolSlot{}
	}
	return &keys, nil
}

func reapReservations(keys *File, now int64) bool {
	changed := false
	for _, slot := range keys.OnetimePool {
		if slot == nil {
			continue
		}
		at := slotReservedAt(slot)
		if at > 0 && now-at >= 60 {
			slot.KeyHash, slot.Credential = nil, nil
			slot.ReservedAt = nil
			slot.ReservationToken = nil
			changed = true
		}
	}
	return changed
}

func slotReservedAt(slot *PoolSlot) int64 {
	if slot.ReservedAt == nil {
		return 0
	}
	return *slot.ReservedAt
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func prefix8(s string) string {
	if len(s) > 8 {
		return s[:8]
	}
	return s
}
