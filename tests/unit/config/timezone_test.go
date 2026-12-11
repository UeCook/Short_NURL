package config_test

import (
	"strings"
	"testing"

	"github.com/UeCook/Short_NURL/internal/config"
)

func TestLoadValidatesTimezoneBeforeStartup(t *testing.T) {
	for _, tz := range []string{"", "+15:00", "-15:00", "+14:01", "-14:01", "+24:00", "Not/AZone"} {
		t.Run("invalid="+tz, func(t *testing.T) {
			path := storageConfig(t, func(c *config.Config) { c.Site.TzOffset = tz })
			if _, err := config.Load(path); err == nil || !strings.Contains(err.Error(), "site.tz_offset") {
				t.Fatalf("invalid timezone %q accepted: %v", tz, err)
			}
		})
	}
	for _, tz := range []string{"+00:00", "+08:00", "+14:00", "-14:00", "UTC", "Asia/Shanghai"} {
		t.Run("valid="+tz, func(t *testing.T) {
			path := storageConfig(t, func(c *config.Config) { c.Site.TzOffset = tz })
			if _, err := config.Load(path); err != nil {
				t.Fatalf("valid timezone %q rejected: %v", tz, err)
			}
		})
	}
}

func TestLoadRejectsInvalidTimezoneEnvironment(t *testing.T) {
	path := storageConfig(t, nil)
	t.Setenv("NURL_TZ_OFFSET", "+15:00")
	if _, err := config.Load(path); err == nil || !strings.Contains(err.Error(), "site.tz_offset") {
		t.Fatalf("invalid timezone environment accepted: %v", err)
	}
}
