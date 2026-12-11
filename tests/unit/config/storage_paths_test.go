package config_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/UeCook/Short_NURL/internal/config"
)

func storageConfig(t *testing.T, change func(*config.Config)) string {
	t.Helper()
	for _, name := range []string{"NURL_DOMAIN", "NURL_TZ_OFFSET", "NURL_PERM_PATH", "NURL_TEMP_PATH", "NURL_KEYS_PATH", "NURL_INTERNAL_TOKEN_PATH"} {
		t.Setenv(name, "")
	}
	return writeTempConfig(t, change)
}

func TestLoadRejectsCollidingStoragePaths(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*config.Config)
	}{
		{"perm-temp", func(c *config.Config) { c.Storage.TempPath = c.Storage.PermPath }},
		{"perm-keys", func(c *config.Config) { c.Storage.KeysPath = c.Storage.PermPath }},
		{"perm-token", func(c *config.Config) { c.Storage.InternalTokenPath = c.Storage.PermPath }},
		{"temp-keys", func(c *config.Config) { c.Storage.KeysPath = c.Storage.TempPath }},
		{"temp-token", func(c *config.Config) { c.Storage.InternalTokenPath = c.Storage.TempPath }},
		{"keys-token", func(c *config.Config) { c.Storage.InternalTokenPath = c.Storage.KeysPath }},
		{"unclean-alias", func(c *config.Config) { c.Storage.KeysPath = "backend/data/sub/../perm.json" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := storageConfig(t, tc.change)
			if _, err := config.Load(path); err == nil || !strings.Contains(err.Error(), "路径冲突") {
				t.Fatalf("colliding paths accepted: %v", err)
			}
		})
	}
}

func TestLoadRejectsStorageAliasFromEnvironment(t *testing.T) {
	path := storageConfig(t, nil)
	t.Setenv("NURL_KEYS_PATH", "backend/data/perm.json")
	if _, err := config.Load(path); err == nil || !strings.Contains(err.Error(), "路径冲突") {
		t.Fatalf("environment alias accepted: %v", err)
	}
}

func TestLoadRejectsStorageOverConfigFile(t *testing.T) {
	path := storageConfig(t, nil)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var cfg config.Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	cfg.Storage.InternalTokenPath = path
	raw, err = json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := config.Load(path); err == nil || !strings.Contains(err.Error(), "路径冲突") {
		t.Fatalf("storage may overwrite config file: %v", err)
	}
	after, err := os.ReadFile(path)
	if err != nil || string(after) != string(raw) {
		t.Fatal("configuration check changed its input")
	}
}

func TestLoadRejectsHardLinkedStorageFiles(t *testing.T) {
	dir := t.TempDir()
	first, second := filepath.Join(dir, "perm.json"), filepath.Join(dir, "keys.json")
	const cold = `{"v":1,"d":{"keep":{"url":"https://8.8.8.8/keep"}}}`
	if err := os.WriteFile(first, []byte(cold), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(first, second); err != nil {
		t.Fatal(err)
	}
	path := storageConfig(t, func(c *config.Config) { c.Storage.PermPath = first; c.Storage.KeysPath = second })
	if _, err := config.Load(path); err == nil || !strings.Contains(err.Error(), "路径冲突") {
		t.Fatalf("hard-linked storage files accepted: %v", err)
	}
	after, err := os.ReadFile(first)
	if err != nil || string(after) != cold {
		t.Fatal("cold records changed during validation")
	}
}

func TestLoadRejectsStorageThroughSymlinkedParent(t *testing.T) {
	dir := t.TempDir()
	data, alias := filepath.Join(dir, "data"), filepath.Join(dir, "alias")
	if err := os.Mkdir(data, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(data, alias); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlink creation unavailable: %v", err)
		}
		t.Fatal(err)
	}
	path := storageConfig(t, func(c *config.Config) {
		c.Storage.PermPath = filepath.Join(data, "missing.json")
		c.Storage.KeysPath = filepath.Join(alias, "missing.json")
	})
	if _, err := config.Load(path); err == nil || !strings.Contains(err.Error(), "路径冲突") {
		t.Fatalf("symlinked parent alias accepted: %v", err)
	}
}

func TestLoadRejectsWindowsStorageCaseAlias(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows path comparison")
	}
	path := storageConfig(t, func(c *config.Config) { c.Storage.KeysPath = strings.ToUpper(c.Storage.PermPath) })
	if _, err := config.Load(path); err == nil || !strings.Contains(err.Error(), "路径冲突") {
		t.Fatalf("Windows case alias accepted: %v", err)
	}
}

func TestLoadAcceptsDistinctStoragePaths(t *testing.T) {
	dir := t.TempDir()
	path := storageConfig(t, func(c *config.Config) { c.Storage.BaseDir = dir })
	if _, err := config.Load(path); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("validation created data files: %v %v", entries, err)
	}
}

func TestLoadRejectsEmptyStoragePath(t *testing.T) {
	path := storageConfig(t, func(c *config.Config) { c.Storage.KeysPath = "" })
	if _, err := config.Load(path); err == nil || !strings.Contains(err.Error(), "storage.keys_path") {
		t.Fatalf("empty storage path accepted: %v", err)
	}
}
