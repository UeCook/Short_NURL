package config_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/UeCook/Short_NURL/internal/config"
)

func writeTempConfig(t *testing.T, mutate func(*config.Config)) string {
	t.Helper()
	cfg := config.Default()
	cfg.Site.Domain = "https://s.example.com"
	if mutate != nil {
		mutate(cfg)
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadRejectsInvalidConfigBoundaries(t *testing.T) {
	t.Setenv("NURL_DOMAIN", "")
	t.Setenv("NURL_PANEL_ORIGIN", "")
	t.Setenv("NURL_ABUSE_ENABLED", "")
	t.Setenv("NURL_INTERNAL_TIMEOUT", "")

	cases := []struct {
		name   string
		mutate func(*config.Config)
		want   string
	}{
		{"negative-quota-bypass", func(c *config.Config) { c.Quota.PermLimit = 50000; c.Quota.TempLimit = -40000 }, "总容量超过 30000"},
		{"negative-perm-limit", func(c *config.Config) { c.Quota.PermLimit = -1 }, "quota.perm_limit"},
		{"negative-ttl-max", func(c *config.Config) { c.Codes.TTLMax = -1 }, "codes.ttl_max"},
		{"excessive-ttl-max", func(c *config.Config) { c.Codes.TTLMax = config.MaxTTLSeconds + 1 }, "codes.ttl_max"},
		{"zero-max-body", func(c *config.Config) { c.Server.MaxBodyBytes = 0 }, "server.max_body_bytes"},
		{"huge-max-body", func(c *config.Config) { c.Server.MaxBodyBytes = 128 << 20 }, "server.max_body_bytes"},
		{"negative-read-timeout", func(c *config.Config) { c.Server.ReadTimeoutSec = -5 }, "server.read_timeout_seconds"},
		{"zero-shutdown-timeout", func(c *config.Config) { c.Server.ShutdownTimeoutSec = 0 }, "server.shutdown_timeout_seconds"},
		{"zero-key-ttl-days", func(c *config.Config) { c.Keys.TTLDays = 0 }, "keys.ttl_days"},
		{"huge-key-ttl-days", func(c *config.Config) { c.Keys.TTLDays = 100000 }, "keys.ttl_days"},
		{"negative-pool-size", func(c *config.Config) { c.Keys.OnetimePoolSize = -1 }, "keys.onetime_pool_size"},
		{"huge-pool-size", func(c *config.Config) { c.Keys.OnetimePoolSize = 50000 }, "keys.onetime_pool_size"},
		{"bad-internal-host", func(c *config.Config) { c.Internal.Host = "not-a-url" }, "internal.host"},
		{"internal-host-userinfo", func(c *config.Config) { c.Internal.Host = "http://user@127.0.0.1:18500" }, "internal.host"},
		{"internal-host-query", func(c *config.Config) { c.Internal.Host += "?x=1" }, "internal.host"},
		{"internal-host-fragment", func(c *config.Config) { c.Internal.Host += "#fragment" }, "internal.host"},
		{"internal-host-empty-query", func(c *config.Config) { c.Internal.Host += "?" }, "internal.host"},
		{"internal-host-empty-fragment", func(c *config.Config) { c.Internal.Host += "#" }, "internal.host"},
		{"zero-internal-timeout", func(c *config.Config) { c.Internal.TimeoutSec = 0 }, "internal.timeout_seconds"},
		{"huge-internal-timeout", func(c *config.Config) { c.Internal.TimeoutSec = 120 }, "internal.timeout_seconds"},
		{"huge-internal-retries", func(c *config.Config) { c.Internal.MaxRetries = 64 }, "internal.max_retries"},
		{"huge-internal-backoff", func(c *config.Config) { c.Internal.BackoffMS = 60000 }, "internal.backoff_ms"},
		{"invalid-panel-origin", func(c *config.Config) { c.Site.PanelOrigin = "https://panel.example.com/sub" }, "site.panel_origin"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeTempConfig(t, tc.mutate)
			if _, err := config.Load(path); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected error containing %q, got %v", tc.want, err)
			}
		})
	}
}

func TestLoadClearsWhitespacePanelOrigin(t *testing.T) {
	t.Setenv("NURL_DOMAIN", "")
	for _, tc := range []struct {
		name, origin, env string
	}{
		{"config", " \t ", ""},
		{"env-override", "https://panel.example.com", " \t "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("NURL_PANEL_ORIGIN", tc.env)
			path := writeTempConfig(t, func(c *config.Config) { c.Site.PanelOrigin = tc.origin })
			cfg, err := config.Load(path)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Site.PanelOrigin != "" {
				t.Fatalf("panel_origin = %q, want empty origin for site.domain fallback", cfg.Site.PanelOrigin)
			}
		})
	}
}

func TestLoadNormalizesPanelOriginAndRejectsInvalidEnv(t *testing.T) {
	t.Setenv("NURL_DOMAIN", "")
	t.Setenv("NURL_PANEL_ORIGIN", "HTTPS://Panel.Example.COM/")
	t.Setenv("NURL_ABUSE_ENABLED", "")
	t.Setenv("NURL_INTERNAL_TIMEOUT", "")

	path := writeTempConfig(t, nil)
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Site.PanelOrigin != "https://panel.example.com" {
		t.Fatalf("panel_origin = %q, want normalized origin", cfg.Site.PanelOrigin)
	}

	t.Setenv("NURL_ABUSE_ENABLED", "off")
	if _, err := config.Load(path); err == nil || !strings.Contains(err.Error(), "NURL_ABUSE_ENABLED") {
		t.Fatalf("invalid bool env accepted: %v", err)
	}
	t.Setenv("NURL_ABUSE_ENABLED", "")

	for _, bad := range []string{"NaN", "Inf", "-Inf", "abc"} {
		t.Setenv("NURL_INTERNAL_TIMEOUT", bad)
		if _, err := config.Load(path); err == nil {
			t.Fatalf("invalid NURL_INTERNAL_TIMEOUT=%q was accepted", bad)
		}
	}
}
