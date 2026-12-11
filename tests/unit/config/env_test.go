package config_test

import (
	"testing"

	"github.com/UeCook/Short_NURL/internal/config"
)

func TestInvalidEnvironmentIsRejected(t *testing.T) {
	for _, tc := range []struct{ name, value string }{
		{"NURL_ABUSE_ENABLED", "off"}, {"NURL_PANEL_ENABLED", "bogus"},
		{"NURL_COLD_FALLBACK", "bogus"}, {"NURL_INTERNAL_TIMEOUT", "NaN"},
		{"NURL_INTERNAL_TIMEOUT", "Inf"}, {"NURL_INTERNAL_TIMEOUT", "abc"},
	} {
		t.Run(tc.name+"="+tc.value, func(t *testing.T) {
			t.Setenv("NURL_ABUSE_ENABLED", "")
			t.Setenv("NURL_PANEL_ENABLED", "")
			t.Setenv("NURL_COLD_FALLBACK", "")
			t.Setenv("NURL_INTERNAL_TIMEOUT", "")
			t.Setenv(tc.name, tc.value)
			if _, err := config.Load(writeTempConfig(t, nil)); err == nil {
				t.Fatalf("%s=%s silently accepted", tc.name, tc.value)
			}
		})
	}
}
