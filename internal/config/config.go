// Package config 加载 config/config.json（JSONC）、校验并解析路径。
//
// 优先级：内置默认值 < 配置文件 < 环境变量 < 命令行参数。
package config

import (
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/UeCook/Short_NURL/internal/isoutil"
	"github.com/UeCook/Short_NURL/internal/urlguard"
)

// MaxQuotaTotal 是生产配置中两库可分配配额的合计上限。
const MaxQuotaTotal = 30000

// MaxTTLSeconds 是临时短链 TTL 上限（365 天，与 Lua internal_set.lua 对齐）。
const MaxTTLSeconds = 365 * 24 * 3600

// Server 服务端配置。
type Server struct {
	Listen               string `json:"listen"`
	MaxBodyBytes         int64  `json:"max_body_bytes"`
	ReadHeaderTimeoutSec int    `json:"read_header_timeout_seconds"`
	ReadTimeoutSec       int    `json:"read_timeout_seconds"`
	WriteTimeoutSec      int    `json:"write_timeout_seconds"`
	IdleTimeoutSec       int    `json:"idle_timeout_seconds"`
	ShutdownTimeoutSec   int    `json:"shutdown_timeout_seconds"`
}

// Site 站点配置。
type Site struct {
	Domain       string `json:"domain"`
	PanelOrigin  string `json:"panel_origin"`
	PanelEnabled bool   `json:"panel_enabled"`
	TzOffset     string `json:"tz_offset"`
}

// Storage 持久化路径配置。
type Storage struct {
	BaseDir           string `json:"base_dir"`
	PermPath          string `json:"perm_path"`
	TempPath          string `json:"temp_path"`
	KeysPath          string `json:"keys_path"`
	InternalTokenPath string `json:"internal_token_path"`
}

// Keys 密钥配置。
type Keys struct {
	TTLDays         int `json:"ttl_days"`
	OnetimePoolSize int `json:"onetime_pool_size"`
}

// Quota 配额配置。
type Quota struct {
	PermLimit    int `json:"perm_limit"`
	TempLimit    int `json:"temp_limit"`
	SvcPermLimit int `json:"svc_perm_limit"`
	SvcTempLimit int `json:"svc_temp_limit"`
}

// Codes 短码与 TTL 规则。
type Codes struct {
	SvcCodeLength int      `json:"svc_code_length"`
	TTLMax        int      `json:"ttl_max"`
	ReservedCodes []string `json:"reserved_codes"`
}

// Internal Go↔Lua 内部接口配置。
type Internal struct {
	Host       string  `json:"host"`
	TimeoutSec float64 `json:"timeout_seconds"`
	MaxRetries int     `json:"max_retries"`
	BackoffMS  int     `json:"backoff_ms"`
}

// Policy 热存储故障策略。
type Policy struct {
	ColdFallback bool `json:"cold_fallback"`
}

type Batch struct {
	Enabled            bool `json:"enabled"`
	QueueCapacity      int  `json:"queue_capacity"`
	MaxBatch           int  `json:"max_batch"`
	WindowMS           int  `json:"window_ms"`
	PublishConcurrency int  `json:"publish_concurrency"`
}

// Log 日志配置。
type Log struct {
	Level  string `json:"level"`
	Format string `json:"format"`
}

// Config 完整配置。
type Config struct {
	Server   Server   `json:"server"`
	Site     Site     `json:"site"`
	Storage  Storage  `json:"storage"`
	Keys     Keys     `json:"keys"`
	Quota    Quota    `json:"quota"`
	Codes    Codes    `json:"codes"`
	Internal Internal `json:"internal"`
	Policy   Policy   `json:"policy"`
	Batch    Batch    `json:"batch"`
	Abuse    Abuse    `json:"abuse"`
	Log      Log      `json:"log"`

	// 解析后的绝对路径。
	PermPath          string `json:"-"`
	TempPath          string `json:"-"`
	KeysPath          string `json:"-"`
	InternalTokenPath string `json:"-"`
	ConfigPath        string `json:"-"`
	ConfigDir         string `json:"-"`
}

// Default 保留原有业务默认值，并默认开启 Go API 防刷。
func Default() *Config {
	return &Config{
		Server: Server{
			Listen:               "127.0.0.1:8080",
			MaxBodyBytes:         1048576,
			ReadHeaderTimeoutSec: 5,
			ReadTimeoutSec:       10,
			WriteTimeoutSec:      15,
			IdleTimeoutSec:       60,
			ShutdownTimeoutSec:   10,
		},
		Site: Site{
			Domain:       "{你的域名}",
			PanelOrigin:  "",
			PanelEnabled: true,
			TzOffset:     "+08:00",
		},
		Storage: Storage{
			BaseDir:           "..",
			PermPath:          "backend/data/perm.json",
			TempPath:          "backend/data/temp.json",
			KeysPath:          "backend/data/keys.json",
			InternalTokenPath: "backend/data/internal_token",
		},
		Keys: Keys{TTLDays: 7, OnetimePoolSize: 20},
		Quota: Quota{
			PermLimit:    10000,
			TempLimit:    500,
			SvcPermLimit: 10000,
			SvcTempLimit: 500,
		},
		Codes: Codes{
			SvcCodeLength: 4,
			TTLMax:        31536000,
			ReservedCodes: []string{"api", "stat", "admin", "data", "lua", "headless", "internal", "nurl"},
		},
		Internal: Internal{
			Host:       "http://127.0.0.1:18500",
			TimeoutSec: 2.0,
			MaxRetries: 3,
			BackoffMS:  100,
		},
		Policy: Policy{ColdFallback: false},
		Batch:  Batch{Enabled: true, QueueCapacity: 64, MaxBatch: 16, WindowMS: 3, PublishConcurrency: 4},
		Abuse:  defaultAbuse(),
		Log:    Log{Level: "info", Format: "text"},
	}
}

// FindConfigFile 定位配置文件：-config > NURL_CONFIG > ./config/config.json > <exe>/../config/config.json。
func FindConfigFile(flagPath string) string {
	if flagPath != "" {
		return flagPath
	}
	if env := os.Getenv("NURL_CONFIG"); env != "" {
		return env
	}
	if _, err := os.Stat("config/config.json"); err == nil {
		return "config/config.json"
	}
	if exe, err := os.Executable(); err == nil {
		cand := filepath.Join(filepath.Dir(exe), "..", "config", "config.json")
		if _, err := os.Stat(cand); err == nil {
			return cand
		}
	}
	return "config/config.json"
}

// Load 加载并校验配置。
func Load(path string) (*Config, error) {
	cfg := Default()

	abs, err := filepath.Abs(path)
	if err != nil {
		abs = path
	}
	cfg.ConfigPath = abs
	cfg.ConfigDir = filepath.Dir(abs)

	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("无法读取配置文件: %s", path)
	}
	stripped, err := StripJSONC(raw)
	if err != nil {
		return nil, fmt.Errorf("配置文件语法错误: %w", err)
	}
	if err := UnmarshalWithDefaults(stripped, cfg); err != nil {
		return nil, fmt.Errorf("配置文件解析失败: %w", err)
	}

	if err := applyEnv(cfg); err != nil {
		return nil, err
	}

	cfg.resolvePaths()
	if err := cfg.validateStoragePaths(); err != nil {
		return nil, err
	}
	if err := ValidateListen(cfg.Server.Listen); err != nil {
		return nil, err
	}
	cfg.Site.Domain, err = NormalizeOrigin(cfg.Site.Domain)
	if err != nil {
		return nil, fmt.Errorf("site.domain 无效: %w", err)
	}
	cfg.Site.PanelOrigin = strings.TrimSpace(cfg.Site.PanelOrigin)
	if cfg.Site.PanelOrigin != "" {
		cfg.Site.PanelOrigin, err = NormalizeOrigin(cfg.Site.PanelOrigin)
		if err != nil {
			return nil, fmt.Errorf("site.panel_origin 无效: %w", err)
		}
	}
	if err := cfg.ValidateLinkSettings(); err != nil {
		return nil, err
	}
	if err := cfg.validateRuntimeSettings(); err != nil {
		return nil, err
	}
	if err := cfg.Abuse.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// NormalizeOrigin 校验并规范化站点地址；短码与 API 路径都以此地址为根。
func NormalizeOrigin(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	u, ok := urlguard.ParseHTTPURL(raw)
	if !ok || u.User != nil || (u.EscapedPath() != "" && u.EscapedPath() != "/") || strings.ContainsAny(raw, "?#") {
		return "", errors.New("必须为完整的 HTTP(S) 站点地址，不含用户信息、路径、查询或片段")
	}
	for _, c := range u.Hostname() {
		if c <= 0x20 || c >= 0x7f || c == '%' {
			return "", errors.New("主机名必须使用 ASCII；国际域名请使用 punycode")
		}
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	u.Path, u.RawPath = "", ""
	return u.String(), nil
}

// ValidateListen 校验监听地址。
func ValidateListen(listen string) error {
	if strings.TrimSpace(listen) == "" {
		return errors.New("server.listen 不能为空")
	}
	if _, _, err := net.SplitHostPort(listen); err != nil {
		return fmt.Errorf("server.listen 非法: %s", listen)
	}
	return nil
}

// Warnings 返回启动期告警（时区、配额、监听范围）。
func (c *Config) Warnings() []string {
	var out []string
	if err := isoutil.NormalizeOffset(c.Site.TzOffset); err != nil {
		out = append(out, "时区配置无效: "+err.Error())
	}
	if c.QuotaTotal() > MaxQuotaTotal {
		out = append(out, fmt.Sprintf("配置的总容量超过 %d", MaxQuotaTotal))
	}
	if !isLoopbackListen(c.Server.Listen) {
		out = append(out, "server.listen 未绑定回环地址；请确认只有受信任的反向代理可访问，"+
			"且公网入口已启用 HTTPS")
	}
	return out
}

// isLoopbackListen 判断监听地址是否只绑定回环。
func isLoopbackListen(listen string) bool {
	host, _, err := net.SplitHostPort(listen)
	if err != nil {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

// QuotaTotal 各 Key 类型共享永久库和临时库，分别取两类阈值的较大值。
func (c *Config) QuotaTotal() int {
	return max(c.Quota.PermLimit, c.Quota.SvcPermLimit) + max(c.Quota.TempLimit, c.Quota.SvcTempLimit)
}

// ValidateLinkSettings 在启动和创建请求中使用相同的配额与短码规则。
func (c *Config) ValidateLinkSettings() error {
	for _, item := range []struct {
		name  string
		value int
	}{
		{"quota.perm_limit", c.Quota.PermLimit},
		{"quota.temp_limit", c.Quota.TempLimit},
		{"quota.svc_perm_limit", c.Quota.SvcPermLimit},
		{"quota.svc_temp_limit", c.Quota.SvcTempLimit},
	} {
		if item.value < 0 {
			return fmt.Errorf("%s 不能为负数", item.name)
		}
		if item.value > MaxQuotaTotal {
			return fmt.Errorf("配置的总容量超过 %d", MaxQuotaTotal)
		}
	}
	if c.QuotaTotal() > MaxQuotaTotal {
		return fmt.Errorf("配置的总容量超过 %d", MaxQuotaTotal)
	}
	if c.Codes.SvcCodeLength != 4 && c.Codes.SvcCodeLength != 5 {
		return errors.New("codes.svc_code_length 必须为 4 或 5")
	}
	if c.Codes.TTLMax < 0 || c.Codes.TTLMax > MaxTTLSeconds {
		return fmt.Errorf("codes.ttl_max 必须介于 0 和 %d 之间", MaxTTLSeconds)
	}
	return nil
}

func (c *Config) validateRuntimeSettings() error {
	if c.Batch.QueueCapacity < 1 || c.Batch.QueueCapacity > 1024 || c.Batch.MaxBatch < 1 || c.Batch.MaxBatch > c.Batch.QueueCapacity || c.Batch.WindowMS < 0 || c.Batch.WindowMS > 1000 || c.Batch.PublishConcurrency < 1 || c.Batch.PublishConcurrency > 64 {
		return errors.New("batch 队列容量、批次大小、等待时间和发布并发超出允许范围")
	}
	if err := isoutil.NormalizeOffset(c.Site.TzOffset); err != nil {
		return fmt.Errorf("site.tz_offset 无效: %w", err)
	}
	if c.Server.MaxBodyBytes < 1 || c.Server.MaxBodyBytes > 64<<20 {
		return errors.New("server.max_body_bytes 必须介于 1 和 67108864 之间")
	}
	for _, item := range []struct {
		name       string
		value, max int
	}{
		{"server.read_header_timeout_seconds", c.Server.ReadHeaderTimeoutSec, 3600},
		{"server.read_timeout_seconds", c.Server.ReadTimeoutSec, 3600},
		{"server.write_timeout_seconds", c.Server.WriteTimeoutSec, 3600},
		{"server.idle_timeout_seconds", c.Server.IdleTimeoutSec, 86400},
		{"server.shutdown_timeout_seconds", c.Server.ShutdownTimeoutSec, 3600},
		{"keys.ttl_days", c.Keys.TTLDays, 36500},
		{"internal.max_retries", c.Internal.MaxRetries, 10},
		{"internal.backoff_ms", c.Internal.BackoffMS, 10000},
	} {
		if item.value < 1 || item.value > item.max {
			return fmt.Errorf("%s 必须介于 1 和 %d 之间", item.name, item.max)
		}
	}
	if c.Keys.OnetimePoolSize < 0 || c.Keys.OnetimePoolSize > 1000 {
		return errors.New("keys.onetime_pool_size 必须介于 0 和 1000 之间")
	}
	host := strings.TrimSpace(c.Internal.Host)
	u, ok := urlguard.ParseHTTPURL(host)
	if !ok || u.User != nil || strings.ContainsAny(host, "?#") {
		return errors.New("internal.host 必须为不含用户信息、查询或片段的合法 HTTP(S) 地址")
	}
	c.Internal.Host = strings.TrimRight(host, "/")
	if math.IsNaN(c.Internal.TimeoutSec) || math.IsInf(c.Internal.TimeoutSec, 0) ||
		c.Internal.TimeoutSec <= 0 || c.Internal.TimeoutSec > 60 {
		return errors.New("internal.timeout_seconds 必须为 (0, 60] 内的有限数值")
	}
	return nil
}

func (c *Config) resolvePaths() {
	base := c.Storage.BaseDir
	if base == "" {
		base = ".."
	}
	if !filepath.IsAbs(base) {
		base = filepath.Join(c.ConfigDir, base)
	}
	base = filepath.Clean(base)

	resolve := func(p string) string {
		if p == "" {
			return ""
		}
		if filepath.IsAbs(p) {
			return filepath.Clean(p)
		}
		return filepath.Clean(filepath.Join(base, p))
	}
	c.PermPath = resolve(c.Storage.PermPath)
	c.TempPath = resolve(c.Storage.TempPath)
	c.KeysPath = resolve(c.Storage.KeysPath)
	c.InternalTokenPath = resolve(c.Storage.InternalTokenPath)
}

// ResolveForSetup 解析安装向导内存中配置的数据路径。
func (c *Config) ResolveForSetup() { c.resolvePaths() }

// ValidateForSetup 校验安装向导生成的配置，不读取环境变量。
func (c *Config) ValidateForSetup() error {
	if err := c.validateStoragePaths(); err != nil {
		return err
	}
	if err := ValidateListen(c.Server.Listen); err != nil {
		return err
	}
	var err error
	c.Site.Domain, err = NormalizeOrigin(c.Site.Domain)
	if err != nil {
		return fmt.Errorf("site.domain 无效: %w", err)
	}
	c.Site.PanelOrigin = strings.TrimSpace(c.Site.PanelOrigin)
	if c.Site.PanelOrigin != "" {
		c.Site.PanelOrigin, err = NormalizeOrigin(c.Site.PanelOrigin)
		if err != nil {
			return fmt.Errorf("site.panel_origin 无效: %w", err)
		}
	}
	if err := c.ValidateLinkSettings(); err != nil {
		return err
	}
	if err := c.validateRuntimeSettings(); err != nil {
		return err
	}
	return c.Abuse.Validate()
}

func applyEnv(c *Config) error {
	setStr := func(dst *string, key string) {
		if v, ok := os.LookupEnv(key); ok && v != "" {
			*dst = v
		}
	}
	setStr(&c.Server.Listen, "NURL_LISTEN")
	setStr(&c.Site.Domain, "NURL_DOMAIN")
	setStr(&c.Site.PanelOrigin, "NURL_PANEL_ORIGIN")
	setStr(&c.Site.TzOffset, "NURL_TZ_OFFSET")
	setStr(&c.Storage.PermPath, "NURL_PERM_PATH")
	setStr(&c.Storage.TempPath, "NURL_TEMP_PATH")
	setStr(&c.Storage.KeysPath, "NURL_KEYS_PATH")
	setStr(&c.Storage.InternalTokenPath, "NURL_INTERNAL_TOKEN_PATH")
	setStr(&c.Internal.Host, "NURL_INTERNAL_HOST")
	setStr(&c.Log.Level, "NURL_LOG_LEVEL")
	setStr(&c.Log.Format, "NURL_LOG_FORMAT")

	if v, ok := os.LookupEnv("NURL_PANEL_ENABLED"); ok && v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("环境变量 NURL_PANEL_ENABLED 无效: %q", v)
		}
		c.Site.PanelEnabled = b
	}
	if v, ok := os.LookupEnv("NURL_COLD_FALLBACK"); ok && v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("环境变量 NURL_COLD_FALLBACK 无效: %q", v)
		}
		c.Policy.ColdFallback = b
	}
	if v, ok := os.LookupEnv("NURL_ABUSE_ENABLED"); ok && v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("环境变量 NURL_ABUSE_ENABLED 无效: %q", v)
		}
		c.Abuse.Enabled = b
	}
	if v, ok := os.LookupEnv("NURL_INTERNAL_TIMEOUT"); ok && v != "" {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil {
			return fmt.Errorf("环境变量 NURL_INTERNAL_TIMEOUT 无效: %q", v)
		}
		c.Internal.TimeoutSec = f
	}
	return nil
}

// CheckFileAccess 对齐 PHP 的 checkFileAccess()。
func CheckFileAccess(path string) bool {
	if path == "" {
		return false
	}
	fi, err := os.Stat(path)
	if err == nil {
		if fi.IsDir() {
			return false
		}
		f, err := os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			return false
		}
		_ = f.Close()
		return true
	}
	if !os.IsNotExist(err) {
		return false
	}
	dir := filepath.Dir(path)
	di, err := os.Stat(dir)
	if err != nil || !di.IsDir() {
		return false
	}
	return probeWritable(dir)
}

func probeWritable(dir string) bool {
	f, err := os.CreateTemp(dir, ".nurl-write-probe-*")
	if err != nil {
		return false
	}
	tmp := f.Name()
	closeErr := f.Close()
	removeErr := os.Remove(tmp)
	return closeErr == nil && removeErr == nil
}
