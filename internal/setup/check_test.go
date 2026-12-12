package setup

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestCheckMissingRequiredFiles(t *testing.T) {
	options := DefaultOptions()
	options.Domain = "https://example.com"
	options.Output = t.TempDir()
	results, err := Check(context.Background(), options)
	if err != nil {
		t.Fatal(err)
	}
	failed := false
	for _, result := range results {
		if !result.OK {
			failed = true
		}
	}
	if !failed {
		t.Fatal("missing installation was reported ready")
	}
}

func TestCheckInstalledFiles(t *testing.T) {
	dir := t.TempDir()
	for _, path := range []string{"config/config.json", "backend/data/perm.json", "backend/data/temp.json", "backend/data/keys.json", "backend/data/internal_token", "deploy/short-nurl.conf"} {
		full := filepath.Join(dir, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		content := []byte(`{"v":1,"d":{}}`)
		if filepath.Base(path) == "config.json" {
			content = []byte(`{"site":{"domain":"https://example.com"}}`)
		}
		if filepath.Base(path) == "internal_token" {
			content = []byte("token")
		}
		if filepath.Base(path) == "short-nurl.conf" {
			content = []byte(`shorturl.internal`)
		}
		if err := os.WriteFile(full, content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	options := DefaultOptions()
	options.Mode = "native"
	options.Domain = "https://example.com"
	options.Output = dir
	results, err := Check(context.Background(), options)
	if err != nil {
		t.Fatal(err)
	}
	for _, result := range results {
		if !result.OK {
			t.Errorf("%s: %s", result.Name, result.Message)
		}
	}
}

func TestCheckEmptyTokenFails(t *testing.T) {
	dir := t.TempDir()
	for _, path := range []string{"config/config.json", "backend/data/perm.json", "backend/data/temp.json", "backend/data/keys.json", "backend/data/internal_token", "deploy/short-nurl.conf"} {
		full := filepath.Join(dir, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		content := []byte(`{"v":1,"d":{}}`)
		switch filepath.Base(path) {
		case "config.json":
			content = []byte(`{"site":{"domain":"https://example.com"}}`)
		case "internal_token":
			content = []byte("   ")
		case "short-nurl.conf":
			content = []byte(`shorturl.internal`)
		}
		if err := os.WriteFile(full, content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	options := DefaultOptions()
	options.Mode = "native"
	options.Domain = "https://example.com"
	options.Output = dir
	options.OpenResty = ""
	results, err := Check(context.Background(), options)
	if err != nil {
		t.Fatal(err)
	}
	for _, result := range results {
		if result.Name == "内部令牌内容" && result.OK {
			t.Fatal("empty token passed the check")
		}
	}
}

func TestCheckUnavailableOpenResty(t *testing.T) {
	options := DefaultOptions()
	options.Mode = "native"
	options.OpenResty = "definitely-missing-openresty"
	err := checkOpenRestySyntax(context.Background(), options)
	if err == nil {
		t.Fatal("missing OpenResty executable passed the syntax check")
	}
}
