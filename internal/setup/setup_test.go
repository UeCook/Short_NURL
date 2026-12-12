package setup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/UeCook/Short_NURL/internal/config"
)

func TestSetupCancelDoesNotWrite(t *testing.T) {
	dir := t.TempDir()
	err := Run(context.Background(), []string{"--non-interactive", "--mode", "native", "--domain", "https://example.com", "--output", dir}, strings.NewReader("n\n"), &bytes.Buffer{})
	if err == nil {
		t.Fatal("cancellation was accepted as installation")
	}
	entries, readErr := os.ReadDir(dir)
	if readErr != nil || len(entries) != 0 {
		t.Fatalf("cancel created files: %v %v", entries, readErr)
	}
}

func TestSetupInvalidInput(t *testing.T) {
	for _, arguments := range [][]string{
		{"--mode", "native", "--domain", "javascript:alert(1)"},
		{"--mode", "native", "--domain", "https://example.com", "--port", "70000"},
		{"--mode", "unknown", "--domain", "https://example.com"},
	} {
		arguments = append(arguments, "--non-interactive", "--yes", "--output", t.TempDir())
		if err := Run(context.Background(), arguments, strings.NewReader(""), &bytes.Buffer{}); err == nil {
			t.Fatalf("invalid input accepted: %v", arguments)
		}
	}
}

func TestSetupRepeatPreservesCredentials(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "site with spaces")
	arguments := []string{"--non-interactive", "--yes", "--mode", "native", "--domain", "https://example.com", "--output", dir}
	var output bytes.Buffer
	if err := Run(context.Background(), arguments, strings.NewReader(""), &output); err != nil {
		t.Fatalf("first run: %v\n%s", err, output.String())
	}
	if !strings.Contains(output.String(), "新管理密钥：su_") {
		t.Fatal("first installation did not show the management key")
	}
	keyPath := filepath.Join(dir, "backend", "data", "keys.json")
	tokenPath := filepath.Join(dir, "backend", "data", "internal_token")
	keysBefore, _ := os.ReadFile(keyPath)
	tokenBefore, _ := os.ReadFile(tokenPath)
	if len(keysBefore) == 0 || len(tokenBefore) == 0 {
		t.Fatal("credentials missing")
	}
	output.Reset()
	if err := Run(context.Background(), arguments, strings.NewReader(""), &output); err != nil {
		t.Fatal(err)
	}
	keysAfter, _ := os.ReadFile(keyPath)
	tokenAfter, _ := os.ReadFile(tokenPath)
	if !bytes.Equal(keysBefore, keysAfter) || !bytes.Equal(tokenBefore, tokenAfter) {
		t.Fatal("repeat installation rotated credentials")
	}
	if strings.Contains(output.String(), "su_") {
		t.Fatal("repeat installation exposed a secret")
	}
}

func TestSetupPreservesUnknownConfiguration(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "config", "config.json")
	if err := os.WriteFile(path, []byte(`{"custom_extension":{"enabled":true},"site":{"domain":"https://old.example.com"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	err := Run(context.Background(), []string{"--non-interactive", "--yes", "--mode", "native", "--domain", "https://new.example.com", "--output", dir}, strings.NewReader(""), &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	var value map[string]any
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatal(err)
	}
	if value["custom_extension"] == nil {
		t.Fatal("unknown configuration was discarded")
	}
	if value["site"].(map[string]any)["domain"] != "https://new.example.com" {
		t.Fatal("domain was not updated")
	}
	if _, err := os.Stat(path + ".setup-backup"); err != nil {
		t.Fatal("previous configuration was not backed up")
	}
}

func TestSetupNativeTemplates(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "site with spaces")
	err := Run(context.Background(), []string{"--non-interactive", "--yes", "--mode", "native", "--domain", "https://example.com", "--output", dir, "--tls", "certificate", "--certificate", "cert.pem", "--private-key", "key.pem"}, strings.NewReader(""), &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "deploy", "short-nurl.conf"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, expected := range []string{"su_url", "su_blocklist", "/internal/", "/api/", "/headless/", "root ", "ssl_certificate ", "listen 443 ssl"} {
		if !strings.Contains(text, expected) {
			t.Errorf("template missing %q", expected)
		}
	}
	if strings.Contains(text, "{部署目录}") {
		t.Fatal("unresolved template placeholder")
	}
	if _, err := os.Stat(filepath.Join(dir, "deploy", "compose.yaml")); err == nil {
		t.Fatal("native installation created compose files")
	}
}

func TestSetupComposeTemplates(t *testing.T) {
	dir := t.TempDir()
	arguments := []string{"--non-interactive", "--yes", "--mode", "compose", "--domain", "https://example.com", "--output", dir, "--port", "18080"}
	if runtime.GOOS == "windows" {
		arguments = append(arguments, "--compose-user", "1000:1000")
	}
	err := Run(context.Background(), arguments, strings.NewReader(""), &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "deploy", "compose.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, expected := range []string{"nurl-server", "openresty", "${PUBLIC_PORT:-18080}:18080", "healthcheck:", "service_healthy", "deploy/Dockerfile", "deploy/mime.types"} {
		if !strings.Contains(text, expected) {
			t.Errorf("compose missing %q", expected)
		}
	}
	document, err := parseYAMLDocument(text)
	if err != nil {
		t.Fatalf("compose YAML invalid: %v\n%s", err, text)
	}
	services, _ := document["services"].(map[string]any)
	server, _ := services["nurl-server"].(map[string]any)
	resty, _ := services["openresty"].(map[string]any)
	if server == nil || resty == nil {
		t.Fatalf("compose services missing: %s", text)
	}
	expectedUser := strconv.Itoa(os.Getuid()) + ":" + strconv.Itoa(os.Getgid())
	if runtime.GOOS == "windows" {
		expectedUser = "1000:1000"
	}
	if server["user"] != expectedUser || resty["user"] != expectedUser {
		t.Errorf("compose does not run as the host user: %s", text)
	}
	serverMounts := composeMounts(t, server)
	restyMounts := composeMounts(t, resty)
	cold := mountByTarget(t, serverMounts, "/opt/short-nurl/backend/data")
	if cold["source"] != "../backend/data" {
		t.Errorf("cold storage must mount the whole directory: %v", cold)
	}
	keys := mountByTarget(t, serverMounts, "/opt/short-nurl/backend/keys")
	if keys["source"] != "../backend/keys" {
		t.Errorf("Go container missing the key directory mount: %v", keys)
	}
	for _, mount := range restyMounts {
		target, _ := mount["target"].(string)
		if strings.Contains(target, "keys") {
			t.Errorf("openresty container can read the API key directory: %v", mount)
		}
	}
	token := mountByTarget(t, restyMounts, "/opt/short-nurl/backend/data")
	if token["read_only"] == true {
		t.Errorf("openresty needs write access to the shared lock directory: %v", token)
	}
	if strings.Contains(text, "init:") {
		t.Fatal("compose kept a container-side initialization service")
	}
	if strings.Contains(text, "18500:") {
		t.Fatal("internal service is publicly published")
	}
	environment, err := os.ReadFile(filepath.Join(dir, "deploy", ".env"))
	if err != nil || string(environment) != "PUBLIC_PORT=18080\nSITE_DOMAIN=https://example.com\n" {
		t.Fatalf("compose environment: %s %v", environment, err)
	}
	dockerfile, err := os.ReadFile(filepath.Join(dir, "deploy", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{"FROM golang:", "FROM openresty/openresty:alpine", "COPY go.mod", "COPY cmd ./cmd", "COPY internal ./internal", "nurl-server"} {
		if !strings.Contains(string(dockerfile), expected) {
			t.Errorf("dockerfile missing %q", expected)
		}
	}
	mime, err := os.ReadFile(filepath.Join(dir, "deploy", "mime.types"))
	if err != nil || !strings.Contains(string(mime), "text/html") {
		t.Fatalf("mime.types missing: %v", err)
	}
	nginx, err := os.ReadFile(filepath.Join(dir, "deploy", "short-nurl.conf"))
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{"listen 18080;", "proxy_pass http://nurl-server:8080;", "/opt/short-nurl/backend/data/perm.json", "include mime.types;"} {
		if !strings.Contains(string(nginx), expected) {
			t.Errorf("compose nginx missing %q", expected)
		}
	}
	configRaw, err := os.ReadFile(filepath.Join(dir, "config", "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var configValue map[string]any
	if err := json.Unmarshal(configRaw, &configValue); err != nil {
		t.Fatal(err)
	}
	if configValue["internal"].(map[string]any)["host"] != "http://openresty:18500" {
		t.Fatalf("compose internal host: %s", configRaw)
	}
	storage := configValue["storage"].(map[string]any)
	if storage["base_dir"] != "/opt/short-nurl" ||
		storage["perm_path"] != "/opt/short-nurl/backend/data/perm.json" ||
		storage["temp_path"] != "/opt/short-nurl/backend/data/temp.json" ||
		storage["keys_path"] != "/opt/short-nurl/backend/keys/keys.json" ||
		storage["internal_token_path"] != "/opt/short-nurl/backend/internal/internal_token" {
		t.Fatalf("compose storage paths must resolve inside the container: %s", configRaw)
	}
	trusted, ok := configValue["abuse"].(map[string]any)["trusted_proxies"].([]any)
	if !ok || len(trusted) == 0 {
		t.Fatalf("compose trusted proxies missing: %s", configRaw)
	}
	found := false
	for _, item := range trusted {
		if item == "172.16.0.0/12" {
			found = true
		}
	}
	if !found {
		t.Fatalf("compose trusted proxies do not cover the Docker network: %v", trusted)
	}
}

func TestSetupNoInteractiveInput(t *testing.T) {
	err := Run(context.Background(), []string{"--output", t.TempDir()}, strings.NewReader(""), &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "non-interactive") {
		t.Fatalf("unexpected result: %v", err)
	}
}

func TestSetupSpecialCharacters(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "site $name")
	err := Run(context.Background(), []string{"--non-interactive", "--yes", "--mode", "native", "--domain", "https://example.com", "--output", dir}, strings.NewReader(""), &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "config", "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var value map[string]any
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatal(err)
	}
	if value["storage"].(map[string]any)["base_dir"] != ".." {
		t.Fatalf("base_dir must resolve relative to the configuration: %s", raw)
	}
	nginx, err := os.ReadFile(filepath.Join(dir, "deploy", "short-nurl.conf"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(nginx), filepath.ToSlash(dir)) {
		t.Fatalf("nginx root missing install directory: %s", nginx)
	}
}

func TestSetupRejectsCorruptExistingData(t *testing.T) {
	for _, name := range []string{"perm.json", "temp.json", "keys.json"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			data := filepath.Join(dir, "backend", "data")
			if err := os.MkdirAll(data, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(data, name), []byte("{corrupted"), 0o600); err != nil {
				t.Fatal(err)
			}
			err := Run(context.Background(), []string{"--non-interactive", "--yes", "--mode", "native", "--domain", "https://example.com", "--output", dir}, strings.NewReader(""), &bytes.Buffer{})
			if err == nil {
				t.Fatal("corrupt data was accepted")
			}
			if _, statErr := os.Stat(filepath.Join(dir, "config", "config.json")); !os.IsNotExist(statErr) {
				t.Fatalf("setup wrote configuration despite corrupt data: %v", statErr)
			}
			raw, readErr := os.ReadFile(filepath.Join(data, name))
			if readErr != nil || string(raw) != "{corrupted" {
				t.Fatalf("corrupt data was replaced: %s %v", raw, readErr)
			}
		})
	}
}

func TestSetupRejectsNullRootFiles(t *testing.T) {
	for _, name := range []string{"config/config.json", "backend/data/keys.json"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, filepath.FromSlash(name))
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("null"), 0o600); err != nil {
				t.Fatal(err)
			}
			err := Run(context.Background(), []string{"--non-interactive", "--yes", "--mode", "native", "--domain", "https://example.com", "--output", dir}, strings.NewReader(""), &bytes.Buffer{})
			if err == nil {
				t.Fatal("null root was accepted")
			}
			raw, readErr := os.ReadFile(path)
			if readErr != nil || string(raw) != "null" {
				t.Fatalf("null file was replaced: %s %v", raw, readErr)
			}
		})
	}
}

func TestSetupNativeGoListenIsLoopback(t *testing.T) {
	dir := t.TempDir()
	err := Run(context.Background(), []string{"--non-interactive", "--yes", "--mode", "native", "--domain", "https://example.com", "--output", dir, "--port", "8080"}, strings.NewReader(""), &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "config", "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var value map[string]any
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatal(err)
	}
	if value["server"].(map[string]any)["listen"] != "127.0.0.1:18080" {
		t.Fatalf("native Go listen conflicts with the public port: %s", raw)
	}
	nginx, err := os.ReadFile(filepath.Join(dir, "deploy", "short-nurl.conf"))
	if err != nil || !strings.Contains(string(nginx), "proxy_pass http://127.0.0.1:18080;") {
		t.Fatalf("nginx does not proxy to the native Go listener: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "deploy", "mime.types")); err != nil {
		t.Fatalf("native installation missing mime.types: %v", err)
	}
}

func TestSetupFailureRestoresGeneratedFiles(t *testing.T) {
	dir := t.TempDir()
	options := DefaultOptions()
	options.Mode = "native"
	options.Domain = "https://example.com"
	options.Output = dir
	options.NonInteractive = true
	options.Confirmed = true
	if err := options.normalize(); err != nil {
		t.Fatal(err)
	}
	plan, err := BuildPlan(options)
	if err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(dir, "backend", "data")
	if err := os.MkdirAll(data, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(data, "internal_token"), []byte("existing-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(data, "keys.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := plan.Apply(context.Background()); err == nil {
		t.Fatal("initialization succeeded despite an unusable keys path")
	}
	if _, err := os.Stat(filepath.Join(dir, "config", "config.json")); !os.IsNotExist(err) {
		t.Fatalf("failed installation kept the configuration: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "deploy", "short-nurl.conf")); !os.IsNotExist(err) {
		t.Fatalf("failed installation kept the nginx configuration: %v", err)
	}
	if _, err := os.Stat(filepath.Join(data, "perm.json")); !os.IsNotExist(err) {
		t.Fatalf("failed installation kept generated data: %v", err)
	}
	token, err := os.ReadFile(filepath.Join(data, "internal_token"))
	if err != nil || string(token) != "existing-token" {
		t.Fatalf("existing token was not preserved: %s %v", token, err)
	}
}

func TestSetupFailureKeepsExistingData(t *testing.T) {
	dir := t.TempDir()
	options := DefaultOptions()
	options.Mode = "native"
	options.Domain = "https://example.com"
	options.Output = dir
	options.NonInteractive = true
	options.Confirmed = true
	if err := options.normalize(); err != nil {
		t.Fatal(err)
	}
	plan, err := BuildPlan(options)
	if err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(dir, "backend", "data")
	if err := os.MkdirAll(data, 0o755); err != nil {
		t.Fatal(err)
	}
	perm := []byte(`{"v":1,"d":{"ab12":{"id":"ab12","url":"https://example.com/kept","lurl":"https://example.com/ab12"}}}`)
	temp := []byte(`{"v":1,"d":{"cd34":{"id":"cd34","url":"https://example.com/temp","lurl":"https://example.com/cd34","t":"2999-01-01T00:00:00+08:00"}}}`)
	if err := os.WriteFile(filepath.Join(data, "perm.json"), perm, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(data, "temp.json"), temp, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(data, "keys.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := plan.Apply(context.Background()); err == nil {
		t.Fatal("initialization succeeded despite an unusable keys path")
	}
	for name, expected := range map[string][]byte{"perm.json": perm, "temp.json": temp} {
		actual, readErr := os.ReadFile(filepath.Join(data, name))
		if readErr != nil || !bytes.Equal(actual, expected) {
			t.Fatalf("existing %s was modified: %s %v", name, actual, readErr)
		}
	}
}

func TestSetupCertificateComposeMountsTLS(t *testing.T) {
	dir := t.TempDir()
	cert := filepath.Join(dir, "certs", "site.crt")
	key := filepath.Join(dir, "certs", "site.key")
	if err := os.MkdirAll(filepath.Dir(cert), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{cert, key} {
		if err := os.WriteFile(path, []byte("placeholder"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	arguments := []string{"--non-interactive", "--yes", "--mode", "compose", "--domain", "https://example.com", "--output", dir, "--port", "8080", "--tls", "certificate", "--certificate", cert, "--private-key", key}
	rejectArguments := []string{"--non-interactive", "--yes", "--mode", "compose", "--domain", "https://example.com", "--output", t.TempDir(), "--port", "443", "--tls", "certificate", "--certificate", cert, "--private-key", key}
	if runtime.GOOS == "windows" {
		arguments = append(arguments, "--compose-user", "1000:1000")
		rejectArguments = append(rejectArguments, "--compose-user", "1000:1000")
	}
	err := Run(context.Background(), arguments, strings.NewReader(""), &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "deploy", "compose.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	document, err := parseYAMLDocument(text)
	if err != nil {
		t.Fatalf("certificate compose YAML invalid: %v\n%s", err, text)
	}
	services, _ := document["services"].(map[string]any)
	resty, _ := services["openresty"].(map[string]any)
	mounts := composeMounts(t, resty)
	certMount := mountByTarget(t, mounts, "/opt/short-nurl/deploy/tls.crt")
	keyMount := mountByTarget(t, mounts, "/opt/short-nurl/deploy/tls.key")
	if certMount["source"] != filepath.ToSlash(cert) || certMount["read_only"] != true {
		t.Errorf("certificate mount invalid: %v", certMount)
	}
	if keyMount["source"] != filepath.ToSlash(key) || keyMount["read_only"] != true {
		t.Errorf("private key mount invalid: %v", keyMount)
	}
	if !strings.Contains(text, `"443:443"`) {
		t.Error("certificate compose missing the TLS port")
	}
	nginx, err := os.ReadFile(filepath.Join(dir, "deploy", "short-nurl.conf"))
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{`ssl_certificate "/opt/short-nurl/deploy/tls.crt";`, `ssl_certificate_key "/opt/short-nurl/deploy/tls.key";`, "listen 443 ssl;"} {
		if !strings.Contains(string(nginx), expected) {
			t.Errorf("certificate nginx missing %q", expected)
		}
	}
	err = Run(context.Background(), rejectArguments, strings.NewReader(""), &bytes.Buffer{})
	if err == nil {
		t.Fatal("public port 443 was accepted in certificate mode")
	}
	exposedKey := filepath.Join(dir, "frontend", "site.key")
	if err := os.MkdirAll(filepath.Dir(exposedKey), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exposedKey, []byte("placeholder"), 0o600); err != nil {
		t.Fatal(err)
	}
	exposedArguments := []string{"--non-interactive", "--yes", "--mode", "compose", "--domain", "https://example.com", "--output", dir, "--port", "8080", "--tls", "certificate", "--certificate", cert, "--private-key", exposedKey}
	if runtime.GOOS == "windows" {
		exposedArguments = append(exposedArguments, "--compose-user", "1000:1000")
	}
	err = Run(context.Background(), exposedArguments, strings.NewReader(""), &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "独立目录") {
		t.Fatalf("a TLS private key inside the public directory was accepted: %v", err)
	}
}

func TestHostDirContainsUsesPlatformCaseRules(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows 大小写规则")
	}
	if !hostDirContains(`C:\site\FRONTEND`, `c:\site\frontend\sub`) {
		t.Fatal("case-insensitive containment was not detected")
	}
	if hostDirContains(`C:\site\frontend`, `C:\site\frontend-other`) {
		t.Fatal("sibling directory was treated as contained")
	}
	if !hostDirContains(`C:\site\frontend`, `C:\site\frontend`) {
		t.Fatal("identical directories were not treated as contained")
	}
}

func TestHostSecretIsolationFollowsSymlinks(t *testing.T) {
	dir := t.TempDir()
	publicDir := filepath.Join(dir, "frontend")
	if err := os.MkdirAll(publicDir, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "private")
	if err := os.Symlink(publicDir, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	options := DefaultOptions()
	options.Output = dir
	loaded := config.Default()
	loaded.PermPath = filepath.Join(dir, "backend", "data", "perm.json")
	loaded.KeysPath = filepath.Join(link, "keys.json")
	loaded.InternalTokenPath = filepath.Join(dir, "backend", "internal", "internal_token")
	if err := checkHostSecretIsolation(options, loaded); err == nil || !strings.Contains(err.Error(), "独立目录") {
		t.Fatalf("a key directory linked into the public directory was accepted: %v", err)
	}
}

func TestHostSecretIsolationFollowsFileSymlinks(t *testing.T) {
	dir := t.TempDir()
	publicDir := filepath.Join(dir, "frontend")
	if err := os.MkdirAll(publicDir, 0o755); err != nil {
		t.Fatal(err)
	}
	realKeys := filepath.Join(publicDir, "keys.json")
	if err := os.WriteFile(realKeys, []byte(`{"onetime_pool":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	privateDir := filepath.Join(dir, "private")
	if err := os.MkdirAll(privateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(privateDir, "keys.json")
	if err := os.Symlink(realKeys, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	options := DefaultOptions()
	options.Output = dir
	loaded := config.Default()
	loaded.PermPath = filepath.Join(dir, "backend", "data", "perm.json")
	loaded.KeysPath = link
	loaded.InternalTokenPath = filepath.Join(dir, "backend", "internal", "internal_token")
	if err := checkHostSecretIsolation(options, loaded); err == nil || !strings.Contains(err.Error(), "独立目录") {
		t.Fatalf("a key file linked into the public directory was accepted: %v", err)
	}
}

func composeMounts(t *testing.T, service map[string]any) []map[string]any {
	t.Helper()
	raw, ok := service["volumes"].([]any)
	if !ok {
		t.Fatalf("service has no volumes: %v", service)
	}
	var mounts []map[string]any
	for _, item := range raw {
		mount, ok := item.(map[string]any)
		if !ok || mount["type"] != "bind" {
			t.Fatalf("volume must use the long bind syntax: %v", item)
		}
		mounts = append(mounts, mount)
	}
	return mounts
}

func mountByTarget(t *testing.T, mounts []map[string]any, target string) map[string]any {
	t.Helper()
	for _, mount := range mounts {
		if mount["target"] == target {
			return mount
		}
	}
	t.Fatalf("mount %s missing: %v", target, mounts)
	return nil
}

func TestSetupComposeRequiresExplicitUserOnWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows 身份检查")
	}
	err := Run(context.Background(), []string{"--non-interactive", "--yes", "--mode", "compose", "--domain", "https://example.com", "--output", t.TempDir()}, strings.NewReader(""), &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "--compose-user") {
		t.Fatalf("windows compose without an explicit identity was accepted: %v", err)
	}
}

func TestSetupComposeIsolatesKeysFromReadableDirectories(t *testing.T) {
	for _, keysPath := range []string{"backend/data/private/keys.json", "backend/data/keys.json", "frontend/keys.json", "backend/lua/keys.json", "logs/keys.json"} {
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, "config"), 0o755); err != nil {
			t.Fatal(err)
		}
		configValue := map[string]any{
			"site":    map[string]any{"domain": "https://example.com"},
			"storage": map[string]any{"base_dir": "..", "perm_path": "backend/data/perm.json", "temp_path": "backend/data/temp.json", "keys_path": keysPath, "internal_token_path": "backend/data/internal_token"},
		}
		raw, err := json.Marshal(configValue)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "config", "config.json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		originalKeys := filepath.Join(dir, filepath.FromSlash(keysPath))
		if err := os.MkdirAll(filepath.Dir(originalKeys), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(originalKeys, []byte(`{"onetime_pool":[]}`), 0o600); err != nil {
			t.Fatal(err)
		}
		arguments := []string{"--non-interactive", "--yes", "--mode", "compose", "--domain", "https://example.com", "--output", dir}
		if runtime.GOOS == "windows" {
			arguments = append(arguments, "--compose-user", "1000:1000")
		}
		err = Run(context.Background(), arguments, strings.NewReader(""), &bytes.Buffer{})
		if err != nil {
			t.Fatalf("keys inside an OpenResty-readable directory were not relocated (%s): %v", keysPath, err)
		}
		if _, statErr := os.Stat(originalKeys); !os.IsNotExist(statErr) {
			t.Errorf("key file remained in the readable directory (%s): %v", keysPath, statErr)
		}
		moved, readErr := os.ReadFile(filepath.Join(dir, "backend", "keys", "keys.json"))
		if readErr != nil || !bytes.Contains(moved, []byte(`"onetime_pool"`)) {
			t.Errorf("relocated key file missing or changed (%s): %v", keysPath, readErr)
		}
		configRaw, readErr := os.ReadFile(filepath.Join(dir, "config", "config.json"))
		if readErr != nil {
			t.Fatal(readErr)
		}
		var updated map[string]any
		if err := json.Unmarshal(configRaw, &updated); err != nil {
			t.Fatal(err)
		}
		storage := updated["storage"].(map[string]any)
		if storage["keys_path"] != "/opt/short-nurl/backend/keys/keys.json" ||
			storage["internal_token_path"] != "/opt/short-nurl/backend/internal/internal_token" {
			t.Errorf("credentials were not isolated in the configuration (%s): %s", keysPath, configRaw)
		}
	}
}

func TestSetupComposeCustomBaseDirKeepsDataLocation(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	configValue := map[string]any{
		"site": map[string]any{"domain": "https://example.com"},
		"storage": map[string]any{
			"base_dir": "state", "perm_path": "cold/perm.json", "temp_path": "cold/temp.json",
			"keys_path": "../private/keys.json", "internal_token_path": "cold/internal_token",
		},
	}
	raw, err := json.Marshal(configValue)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config", "config.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	arguments := []string{"--non-interactive", "--yes", "--mode", "compose", "--domain", "https://example.com", "--output", dir}
	if runtime.GOOS == "windows" {
		arguments = append(arguments, "--compose-user", "1000:1000")
	}
	if err := Run(context.Background(), arguments, strings.NewReader(""), &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"perm.json", "temp.json"} {
		if _, statErr := os.Stat(filepath.Join(dir, "config", "state", "cold", name)); statErr != nil {
			t.Errorf("data file moved from its original location: %s %v", name, statErr)
		}
	}
	if _, statErr := os.Stat(filepath.Join(dir, "backend", "internal", "internal_token")); statErr != nil {
		t.Errorf("internal token missing from its isolated directory: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "config", "state", "cold", "internal_token")); !os.IsNotExist(statErr) {
		t.Error("internal token remained in the OpenResty-readable directory")
	}
	if _, statErr := os.Stat(filepath.Join(dir, "config", "private", "keys.json")); statErr != nil {
		t.Errorf("key file moved from its original location: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "config", "state", "state")); !os.IsNotExist(statErr) {
		t.Fatal("repeat installation duplicated the base directory")
	}
	var second bytes.Buffer
	if err := Run(context.Background(), arguments, strings.NewReader(""), &second); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(second.String(), "su_") {
		t.Fatal("repeat installation exposed a secret")
	}
	if _, statErr := os.Stat(filepath.Join(dir, "config", "state", "cold", "perm.json")); statErr != nil {
		t.Errorf("second run moved the data file: %v", statErr)
	}
}

func TestSetupComposeFromRepositoryTemplateConfig(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	template := map[string]any{
		"site":    map[string]any{"domain": "{你的域名}"},
		"storage": map[string]any{"base_dir": "..", "perm_path": "backend/data/perm.json", "temp_path": "backend/data/temp.json", "keys_path": "backend/data/keys.json", "internal_token_path": "backend/data/internal_token"},
	}
	raw, err := json.Marshal(template)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config", "config.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	arguments := []string{"--non-interactive", "--yes", "--mode", "compose", "--domain", "https://example.com", "--output", dir}
	if runtime.GOOS == "windows" {
		arguments = append(arguments, "--compose-user", "1000:1000")
	}
	if err := Run(context.Background(), arguments, strings.NewReader(""), &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "backend", "keys", "keys.json")); err != nil {
		t.Fatalf("template installation did not create the isolated key file: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "backend", "data", "keys.json")); !os.IsNotExist(err) {
		t.Fatal("template installation kept keys in the shared data directory")
	}
	configRaw, err := os.ReadFile(filepath.Join(dir, "config", "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var value map[string]any
	if err := json.Unmarshal(configRaw, &value); err != nil {
		t.Fatal(err)
	}
	if value["storage"].(map[string]any)["keys_path"] != "/opt/short-nurl/backend/keys/keys.json" {
		t.Fatalf("template installation did not isolate the key path: %s", configRaw)
	}
}

func TestSetupComposeMountsAndSignals(t *testing.T) {
	dir := t.TempDir()
	arguments := []string{"--non-interactive", "--yes", "--mode", "compose", "--domain", "https://example.com", "--output", dir}
	if runtime.GOOS == "windows" {
		arguments = append(arguments, "--compose-user", "1000:1000")
	}
	if err := Run(context.Background(), arguments, strings.NewReader(""), &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "deploy", "compose.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	document, err := parseYAMLDocument(string(raw))
	if err != nil {
		t.Fatalf("compose YAML invalid: %v\n%s", err, raw)
	}
	services, _ := document["services"].(map[string]any)
	server, _ := services["nurl-server"].(map[string]any)
	resty, _ := services["openresty"].(map[string]any)
	if server["stop_signal"] != "SIGTERM" {
		t.Errorf("Go service must stop with SIGTERM: %v", server["stop_signal"])
	}
	for name, service := range map[string]map[string]any{"nurl-server": server, "openresty": resty} {
		seen := map[string]bool{}
		for _, mount := range composeMounts(t, service) {
			target := mount["target"].(string)
			if seen[target] {
				t.Errorf("%s has duplicate mount target %s", name, target)
			}
			seen[target] = true
		}
	}
	dockerfile, err := os.ReadFile(filepath.Join(dir, "deploy", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{"STOPSIGNAL SIGTERM", "client_body_temp", "chmod 777"} {
		if !strings.Contains(string(dockerfile), expected) {
			t.Errorf("dockerfile missing %q", expected)
		}
	}
	nginx, err := os.ReadFile(filepath.Join(dir, "deploy", "short-nurl.conf"))
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{"client_body_temp_path", "proxy_temp_path"} {
		if !strings.Contains(string(nginx), expected) {
			t.Errorf("nginx config missing %q", expected)
		}
	}
	for _, name := range []string{"client_body_temp", "proxy_temp", "fastcgi_temp", "uwsgi_temp", "scgi_temp"} {
		if info, statErr := os.Stat(filepath.Join(dir, name)); statErr != nil || !info.IsDir() {
			t.Errorf("nginx temp directory missing: %s %v", name, statErr)
		}
	}
}

func TestSetupComposeRepeatPreservesDataAndCredentials(t *testing.T) {
	dir := t.TempDir()
	arguments := []string{"--non-interactive", "--yes", "--mode", "compose", "--domain", "https://example.com", "--output", dir}
	if runtime.GOOS == "windows" {
		arguments = append(arguments, "--compose-user", "1000:1000")
	}
	var output bytes.Buffer
	if err := Run(context.Background(), arguments, strings.NewReader(""), &output); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "新管理密钥：su_") {
		t.Fatal("first installation did not show the management key")
	}
	permPath := filepath.Join(dir, "backend", "data", "perm.json")
	keysPath := filepath.Join(dir, "backend", "keys", "keys.json")
	tokenPath := filepath.Join(dir, "backend", "internal", "internal_token")
	record := `{"v":1,"d":{"keep":{"id":"keep","url":"https://example.com/keep","lurl":"https://example.com/keep"}}}`
	if err := os.WriteFile(permPath, []byte(record), 0o640); err != nil {
		t.Fatal(err)
	}
	keysBefore, _ := os.ReadFile(keysPath)
	tokenBefore, _ := os.ReadFile(tokenPath)
	if len(keysBefore) == 0 || len(tokenBefore) == 0 {
		t.Fatal("credentials missing")
	}
	output.Reset()
	arguments = append([]string{}, arguments...)
	for index, argument := range arguments {
		if argument == "https://example.com" {
			arguments[index] = "https://new.example.com"
		}
	}
	if err := Run(context.Background(), arguments, strings.NewReader(""), &output); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(output.String(), "su_") {
		t.Fatal("repeat installation exposed a secret")
	}
	permAfter, _ := os.ReadFile(permPath)
	keysAfter, _ := os.ReadFile(keysPath)
	tokenAfter, _ := os.ReadFile(tokenPath)
	if string(permAfter) != record {
		t.Fatalf("repeat installation changed business data: %s", permAfter)
	}
	if !bytes.Equal(keysBefore, keysAfter) || !bytes.Equal(tokenBefore, tokenAfter) {
		t.Fatal("repeat installation rotated credentials")
	}
	raw, err := os.ReadFile(filepath.Join(dir, "config", "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var value map[string]any
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatal(err)
	}
	storage := value["storage"].(map[string]any)
	if storage["perm_path"] != "/opt/short-nurl/backend/data/perm.json" || storage["keys_path"] != "/opt/short-nurl/backend/keys/keys.json" {
		t.Fatalf("repeat installation lost the container paths: %s", raw)
	}
	if value["site"].(map[string]any)["domain"] != "https://new.example.com" {
		t.Fatalf("repeat installation did not update the domain: %s", raw)
	}
	if _, err := os.Stat(filepath.Join(dir, "config", "config.json.setup-backup")); err != nil {
		t.Fatal("previous configuration was not backed up")
	}
	if _, err := os.Stat(filepath.Join(dir, "backend", "data", "keys.json")); !os.IsNotExist(err) {
		t.Fatal("repeat installation created a second key file in the data directory")
	}
}

func TestSetupComposeCustomDataDirectory(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	configValue := map[string]any{
		"storage": map[string]any{
			"base_dir": "..", "perm_path": "custom/data/links.json", "temp_path": "custom/data/ephemeral.json",
			"keys_path": "custom/private/credentials.json", "internal_token_path": "custom/data/internal_token",
		},
	}
	raw, err := json.Marshal(configValue)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config", "config.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	arguments := []string{"--non-interactive", "--yes", "--mode", "compose", "--domain", "https://example.com", "--output", dir}
	if runtime.GOOS == "windows" {
		arguments = append(arguments, "--compose-user", "1000:1000")
	}
	if err := Run(context.Background(), arguments, strings.NewReader(""), &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	composeRaw, err := os.ReadFile(filepath.Join(dir, "deploy", "compose.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	document, err := parseYAMLDocument(string(composeRaw))
	if err != nil {
		t.Fatalf("custom compose YAML invalid: %v\n%s", err, composeRaw)
	}
	services, _ := document["services"].(map[string]any)
	server, _ := services["nurl-server"].(map[string]any)
	resty, _ := services["openresty"].(map[string]any)
	serverMounts := composeMounts(t, server)
	restyMounts := composeMounts(t, resty)
	cold := mountByTarget(t, serverMounts, "/opt/short-nurl/custom/data")
	if cold["source"] != "../custom/data" {
		t.Errorf("custom cold directory mount invalid: %v", cold)
	}
	keys := mountByTarget(t, serverMounts, "/opt/short-nurl/custom/private")
	if keys["source"] != "../custom/private" {
		t.Errorf("custom key directory mount invalid: %v", keys)
	}
	for _, mount := range restyMounts {
		if strings.Contains(mount["target"].(string), "private") {
			t.Errorf("openresty can read the custom key directory: %v", mount)
		}
	}
	configRaw, err := os.ReadFile(filepath.Join(dir, "config", "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var updated map[string]any
	if err := json.Unmarshal(configRaw, &updated); err != nil {
		t.Fatal(err)
	}
	storage := updated["storage"].(map[string]any)
	if storage["perm_path"] != "/opt/short-nurl/custom/data/links.json" ||
		storage["keys_path"] != "/opt/short-nurl/custom/private/credentials.json" {
		t.Fatalf("custom paths were not mapped into the container: %s", configRaw)
	}
	nginx, err := os.ReadFile(filepath.Join(dir, "deploy", "short-nurl.conf"))
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{"/opt/short-nurl/custom/data/links.json", "/opt/short-nurl/custom/data/ephemeral.json", "/opt/short-nurl/backend/internal/internal_token"} {
		if !strings.Contains(string(nginx), expected) {
			t.Errorf("custom nginx path missing %q", expected)
		}
	}
	for _, name := range []string{"links.json", "ephemeral.json"} {
		if _, statErr := os.Stat(filepath.Join(dir, "custom", "data", name)); statErr != nil {
			t.Errorf("custom data file missing: %s %v", name, statErr)
		}
	}
	if _, statErr := os.Stat(filepath.Join(dir, "backend", "internal", "internal_token")); statErr != nil {
		t.Errorf("internal token missing from its isolated directory: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "custom", "private", "credentials.json")); statErr != nil {
		t.Errorf("custom key file missing: %v", statErr)
	}
}

func TestSetupRejectsDataOutsideOutput(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	configValue := map[string]any{"storage": map[string]any{"base_dir": outside}}
	raw, err := json.Marshal(configValue)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config", "config.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	err = Run(context.Background(), []string{"--non-interactive", "--yes", "--mode", "native", "--domain", "https://example.com", "--output", dir}, strings.NewReader(""), &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "安装目录之外") {
		t.Fatalf("outside data directory was accepted: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(outside, "perm.json")); !os.IsNotExist(statErr) {
		t.Fatalf("setup initialized data outside the install directory: %v", statErr)
	}
}

func TestSetupPreservesCustomDataDirectoryInsideOutput(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	configValue := map[string]any{
		"site":    map[string]any{"domain": "https://old.example.com"},
		"storage": map[string]any{"base_dir": "..", "perm_path": "custom/perm.json", "temp_path": "custom/temp.json", "keys_path": "custom/keys.json", "internal_token_path": "custom/internal_token"},
	}
	raw, err := json.Marshal(configValue)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config", "config.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	err = Run(context.Background(), []string{"--non-interactive", "--yes", "--mode", "native", "--domain", "https://new.example.com", "--output", dir}, strings.NewReader(""), &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"perm.json", "temp.json", "keys.json", "internal_token"} {
		if _, statErr := os.Stat(filepath.Join(dir, "custom", name)); statErr != nil {
			t.Errorf("custom data file missing: %s %v", name, statErr)
		}
	}
	if _, statErr := os.Stat(filepath.Join(dir, "backend", "data", "perm.json")); !os.IsNotExist(statErr) {
		t.Fatal("setup initialized a second data directory")
	}
}

func TestSetupUpdateKeepsFirstBackup(t *testing.T) {
	dir := t.TempDir()
	arguments := []string{"--non-interactive", "--yes", "--mode", "native", "--output", dir}
	first := append(append([]string{}, arguments...), "--domain", "https://first.example.com")
	second := append(append([]string{}, arguments...), "--domain", "https://second.example.com")
	if err := Run(context.Background(), first, strings.NewReader(""), &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dir, "config", "config.json")
	initial, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := Run(context.Background(), second, strings.NewReader(""), &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	backup, err := os.ReadFile(configPath + ".setup-backup")
	if err != nil || !bytes.Equal(backup, initial) {
		t.Fatalf("first backup was not preserved: %v", err)
	}
	if err := Run(context.Background(), first, strings.NewReader(""), &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	backup, err = os.ReadFile(configPath + ".setup-backup")
	if err != nil || !bytes.Equal(backup, initial) {
		t.Fatalf("repeat update replaced the first backup: %v", err)
	}
}

// writeComposeKeysInDataDir 构造把密钥放在冷库目录内的既有 compose 安装配置。
func writeComposeKeysInDataDir(t *testing.T, dir string) (configRaw, keysRaw []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	configValue := map[string]any{
		"site":    map[string]any{"domain": "https://example.com"},
		"storage": map[string]any{"base_dir": "..", "perm_path": "backend/data/perm.json", "temp_path": "backend/data/temp.json", "keys_path": "backend/data/keys.json", "internal_token_path": "backend/data/internal_token"},
	}
	raw, err := json.Marshal(configValue)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config", "config.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "backend", "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	keysRaw = []byte(`{"onetime_pool":[]}`)
	if err := os.WriteFile(filepath.Join(dir, "backend", "data", "keys.json"), keysRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "backend", "data", "keys.json.bak"), keysRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	return raw, keysRaw
}

func composeWizardArguments(dir string) []string {
	arguments := []string{"--non-interactive", "--mode", "compose", "--domain", "https://example.com", "--output", dir}
	if runtime.GOOS == "windows" {
		arguments = append(arguments, "--compose-user", "1000:1000")
	}
	return arguments
}

func TestSetupComposeDeclineKeepsCredentialsInPlace(t *testing.T) {
	dir := t.TempDir()
	configRaw, keysRaw := writeComposeKeysInDataDir(t, dir)
	var output bytes.Buffer
	err := Run(context.Background(), composeWizardArguments(dir), strings.NewReader("n\n"), &output)
	if err == nil || !strings.Contains(err.Error(), "安装已取消") {
		t.Fatalf("declined confirmation did not cancel the installation: %v", err)
	}
	if !strings.Contains(output.String(), "迁移凭证：") {
		t.Fatal("preview did not announce the credential relocation")
	}
	restored, readErr := os.ReadFile(filepath.Join(dir, "backend", "data", "keys.json"))
	if readErr != nil || !bytes.Equal(restored, keysRaw) {
		t.Fatalf("declined installation moved the key file: %v", readErr)
	}
	backup, readErr := os.ReadFile(filepath.Join(dir, "backend", "data", "keys.json.bak"))
	if readErr != nil || !bytes.Equal(backup, keysRaw) {
		t.Fatalf("declined installation moved the key backup: %v", readErr)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "backend", "keys", "keys.json")); !os.IsNotExist(statErr) {
		t.Fatalf("declined installation created the relocation target: %v", statErr)
	}
	current, readErr := os.ReadFile(filepath.Join(dir, "config", "config.json"))
	if readErr != nil || !bytes.Equal(current, configRaw) {
		t.Fatalf("declined installation rewrote the configuration: %v", readErr)
	}
}

func TestSetupComposeApplyFailureRestoresCredentials(t *testing.T) {
	dir := t.TempDir()
	configRaw, keysRaw := writeComposeKeysInDataDir(t, dir)
	options := DefaultOptions()
	options.Mode = "compose"
	options.Domain = "https://example.com"
	options.Output = dir
	options.NonInteractive = true
	options.Confirmed = true
	if runtime.GOOS == "windows" {
		options.ComposeUser = "1000:1000"
	}
	plan, err := BuildPlan(options)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Moves) == 0 {
		t.Fatal("plan did not record the credential relocation")
	}
	// 部署目录被普通文件占用，写入阶段失败，验证凭证迁移随事务回滚。
	if err := os.WriteFile(filepath.Join(dir, "deploy"), []byte("occupied"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := plan.Apply(context.Background()); err == nil {
		t.Fatal("apply succeeded despite an occupied deploy path")
	}
	restored, readErr := os.ReadFile(filepath.Join(dir, "backend", "data", "keys.json"))
	if readErr != nil || !bytes.Equal(restored, keysRaw) {
		t.Fatalf("failed apply did not restore the key file: %v", readErr)
	}
	backup, readErr := os.ReadFile(filepath.Join(dir, "backend", "data", "keys.json.bak"))
	if readErr != nil || !bytes.Equal(backup, keysRaw) {
		t.Fatalf("failed apply did not restore the key backup: %v", readErr)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "backend", "keys", "keys.json")); !os.IsNotExist(statErr) {
		t.Fatalf("failed apply left the relocation target behind: %v", statErr)
	}
	current, readErr := os.ReadFile(filepath.Join(dir, "config", "config.json"))
	if readErr != nil || !bytes.Equal(current, configRaw) {
		t.Fatalf("failed apply did not restore the configuration: %v", readErr)
	}
}

func TestSetupComposeRelocationMovesOldBackup(t *testing.T) {
	dir := t.TempDir()
	writeComposeKeysInDataDir(t, dir)
	// 备份内容与主文件不同，验证初始化写入不会覆盖迁移后的旧备份。
	staleBackup := []byte(`{"onetime_pool":[],"resident":null}`)
	if err := os.WriteFile(filepath.Join(dir, "backend", "data", "keys.json.bak"), staleBackup, 0o600); err != nil {
		t.Fatal(err)
	}
	arguments := append(composeWizardArguments(dir), "--yes")
	if err := Run(context.Background(), arguments, strings.NewReader(""), &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "backend", "data", "keys.json.bak")); !os.IsNotExist(statErr) {
		t.Fatalf("plaintext key backup remained in the readable directory: %v", statErr)
	}
	backup, readErr := os.ReadFile(filepath.Join(dir, "backend", "keys", "keys.json.pre-setup.bak"))
	if readErr != nil || !bytes.Equal(backup, staleBackup) {
		t.Fatalf("relocated key backup missing or changed: %v", readErr)
	}
}

func buildComposePlanForTest(t *testing.T, dir string) *Plan {
	t.Helper()
	options := DefaultOptions()
	options.Mode = "compose"
	options.Domain = "https://example.com"
	options.Output = dir
	options.NonInteractive = true
	options.Confirmed = true
	if runtime.GOOS == "windows" {
		options.ComposeUser = "1000:1000"
	}
	plan, err := BuildPlan(options)
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

func TestSecretMoveMidFailureLeavesNoTarget(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "data", "keys.json")
	if err := os.MkdirAll(filepath.Dir(source), 0o755); err != nil {
		t.Fatal(err)
	}
	raw := []byte(`{"onetime_pool":[]}`)
	if err := os.WriteFile(source, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(source+".bak", raw, 0o600); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "private", "keys.json")
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		t.Fatal(err)
	}
	// 备份目标被目录占用：校验阶段拒绝，主文件不得写入。
	if err := os.MkdirAll(secretBackupArchivePath(target), 0o700); err != nil {
		t.Fatal(err)
	}
	state, err := executeSecretMove(secretMove{Source: source, Target: target})
	if err == nil {
		t.Fatal("move succeeded despite an occupied backup target")
	}
	if state != nil {
		if rollbackErr := state.rollback(true); rollbackErr != nil {
			t.Fatalf("rollback failed: %v", rollbackErr)
		}
	}
	if _, statErr := os.Stat(target); !os.IsNotExist(statErr) {
		t.Fatalf("failed move left the target main file behind: %v", statErr)
	}
	restored, readErr := os.ReadFile(source)
	if readErr != nil || !bytes.Equal(restored, raw) {
		t.Fatalf("failed move changed the source file: %v", readErr)
	}
	backup, readErr := os.ReadFile(source + ".bak")
	if readErr != nil || !bytes.Equal(backup, raw) {
		t.Fatalf("failed move changed the source backup: %v", readErr)
	}
}

func TestSecretMoveRollbackKeepsPreexistingTargetBackup(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "data", "keys.json")
	if err := os.MkdirAll(filepath.Dir(source), 0o755); err != nil {
		t.Fatal(err)
	}
	raw := []byte(`{"onetime_pool":[]}`)
	if err := os.WriteFile(source, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(source+".bak", raw, 0o600); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "private", "keys.json")
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secretBackupArchivePath(target), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	state, err := executeSecretMove(secretMove{Source: source, Target: target})
	if err != nil {
		t.Fatal(err)
	}
	if err := state.rollback(true); err != nil {
		t.Fatalf("rollback failed: %v", err)
	}
	backup, readErr := os.ReadFile(secretBackupArchivePath(target))
	if readErr != nil || !bytes.Equal(backup, raw) {
		t.Fatalf("rollback deleted the pre-existing target backup: %v", readErr)
	}
	restored, readErr := os.ReadFile(source)
	if readErr != nil || !bytes.Equal(restored, raw) {
		t.Fatalf("rollback did not restore the source file: %v", readErr)
	}
	restoredBackup, readErr := os.ReadFile(source + ".bak")
	if readErr != nil || !bytes.Equal(restoredBackup, raw) {
		t.Fatalf("rollback did not restore the source backup: %v", readErr)
	}
	if _, statErr := os.Stat(target); !os.IsNotExist(statErr) {
		t.Fatalf("rollback kept the newly created target: %v", statErr)
	}
}

func TestSecretMoveRollbackFailureKeepsOnlyCopy(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "data", "keys.json")
	if err := os.MkdirAll(filepath.Dir(source), 0o755); err != nil {
		t.Fatal(err)
	}
	raw := []byte(`{"onetime_pool":[]}`)
	if err := os.WriteFile(source, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "private", "keys.json")
	state, err := executeSecretMove(secretMove{Source: source, Target: target})
	if err != nil {
		t.Fatal(err)
	}
	// 源位置被目录占用，恢复必然失败；此时不得删除目标中的唯一副本。
	if err := os.MkdirAll(source, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := state.rollback(true); err == nil {
		t.Fatal("rollback succeeded despite an occupied source path")
	}
	kept, readErr := os.ReadFile(target)
	if readErr != nil || !bytes.Equal(kept, raw) {
		t.Fatalf("rollback removed the only remaining copy: %v", readErr)
	}
}

func TestSetupComposeApplyRejectsChangedPlan(t *testing.T) {
	dir := t.TempDir()
	configRaw, keysRaw := writeComposeKeysInDataDir(t, dir)
	plan := buildComposePlanForTest(t, dir)
	if len(plan.Moves) == 0 {
		t.Fatal("plan did not record the credential relocation")
	}
	// 预览之后目标位置出现内容不同的凭证，Apply 必须在任何写入前停止。
	if err := os.MkdirAll(filepath.Join(dir, "backend", "keys"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "backend", "keys", "keys.json"), []byte(`{"onetime_pool":[{"other":true}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := plan.Apply(context.Background()); err == nil || !strings.Contains(err.Error(), "内容不同") {
		t.Fatalf("apply accepted a changed relocation plan: %v", err)
	}
	restored, readErr := os.ReadFile(filepath.Join(dir, "backend", "data", "keys.json"))
	if readErr != nil || !bytes.Equal(restored, keysRaw) {
		t.Fatalf("rejected apply moved the key file: %v", readErr)
	}
	current, readErr := os.ReadFile(filepath.Join(dir, "config", "config.json"))
	if readErr != nil || !bytes.Equal(current, configRaw) {
		t.Fatalf("rejected apply rewrote the configuration: %v", readErr)
	}
}

func TestSetupComposeRejectsSymlinkedSecretFile(t *testing.T) {
	dir := t.TempDir()
	writeComposeKeysInDataDir(t, dir)
	realKeys := filepath.Join(dir, "backend", "data", "keys.json")
	raw, err := os.ReadFile(realKeys)
	if err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(dir, "outside.json")
	if err := os.WriteFile(outside, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(realKeys); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, realKeys); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	arguments := append(composeWizardArguments(dir), "--yes")
	err = Run(context.Background(), arguments, strings.NewReader(""), &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "独立目录") {
		t.Fatalf("a symlinked credential file was auto-migrated: %v", err)
	}
	if _, statErr := os.Lstat(realKeys); statErr != nil {
		t.Fatalf("rejected installation removed the symlink: %v", statErr)
	}
	kept, readErr := os.ReadFile(outside)
	if readErr != nil || !bytes.Equal(kept, raw) {
		t.Fatalf("rejected installation changed the link target: %v", readErr)
	}
}

func TestSecretMoveWriteFailureRestoresWithoutExtraBackups(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "data", "keys.json")
	if err := os.MkdirAll(filepath.Dir(source), 0o755); err != nil {
		t.Fatal(err)
	}
	raw := []byte(`{"onetime_pool":[]}`)
	if err := os.WriteFile(source, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(source+".bak", raw, 0o600); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "private", "keys.json")
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		t.Fatal(err)
	}
	// 目标主文件写入成功后，备份写入失败；回滚不得在源目录新增备份。
	originalWriter := writeSecretTarget
	writeSecretTarget = func(path string, raw []byte) error {
		if path == secretBackupArchivePath(target) {
			return errors.New("backup write failed")
		}
		return originalWriter(path, raw)
	}
	t.Cleanup(func() { writeSecretTarget = originalWriter })
	state, err := executeSecretMove(secretMove{Source: source, Target: target})
	if err == nil {
		t.Fatal("move succeeded despite an occupied backup target")
	}
	if state == nil {
		t.Fatal("failed move did not return its recorded state")
	}
	if rollbackErr := state.rollback(true); rollbackErr != nil {
		t.Fatalf("rollback failed: %v", rollbackErr)
	}
	if _, statErr := os.Stat(target); !os.IsNotExist(statErr) {
		t.Fatalf("failed move left the target main file behind: %v", statErr)
	}
	entries, readErr := os.ReadDir(filepath.Dir(source))
	if readErr != nil {
		t.Fatal(readErr)
	}
	for _, entry := range entries {
		if entry.Name() != "keys.json" && entry.Name() != "keys.json.bak" {
			t.Fatalf("rollback created an extra file in the source directory: %s", entry.Name())
		}
	}
	restored, readErr := os.ReadFile(source)
	if readErr != nil || !bytes.Equal(restored, raw) {
		t.Fatalf("failed move changed the source file: %v", readErr)
	}
	backup, readErr := os.ReadFile(source + ".bak")
	if readErr != nil || !bytes.Equal(backup, raw) {
		t.Fatalf("failed move changed the source backup: %v", readErr)
	}
}

func TestSecretMoveRejectsSymlinkedTargetBackup(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "data", "keys.json")
	if err := os.MkdirAll(filepath.Dir(source), 0o755); err != nil {
		t.Fatal(err)
	}
	raw := []byte(`{"onetime_pool":[]}`)
	if err := os.WriteFile(source, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(source+".bak", raw, 0o600); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "private", "keys.json")
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(source+".bak", secretBackupArchivePath(target)); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	state, err := executeSecretMove(secretMove{Source: source, Target: target})
	if err == nil || !strings.Contains(err.Error(), "符号链接") {
		t.Fatalf("a symlinked target backup passed validation: %v", err)
	}
	if state != nil {
		t.Fatal("validation failure returned a mutable state")
	}
	if _, statErr := os.Stat(source + ".bak"); statErr != nil {
		t.Fatalf("rejected move removed the source backup: %v", statErr)
	}
	if _, statErr := os.Lstat(secretBackupArchivePath(target)); statErr != nil {
		t.Fatalf("rejected move removed the target backup link: %v", statErr)
	}
}

func TestSetupComposeApplyRejectsNewOutputFile(t *testing.T) {
	dir := t.TempDir()
	plan := buildComposePlanForTest(t, dir)
	composePath := filepath.Join(dir, "deploy", "compose.yaml")
	for _, file := range plan.Files {
		if file.Path == composePath && file.Existing {
			t.Fatal("fresh installation should create the compose file")
		}
	}
	// 预览之后部署文件被第三方创建，Apply 必须在任何写入前停止。
	if err := os.MkdirAll(filepath.Dir(composePath), 0o755); err != nil {
		t.Fatal(err)
	}
	occupied := []byte("# created after preview\n")
	if err := os.WriteFile(composePath, occupied, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := plan.Apply(context.Background()); err == nil || !strings.Contains(err.Error(), "重新运行向导") {
		t.Fatalf("apply accepted an output file created after preview: %v", err)
	}
	current, readErr := os.ReadFile(composePath)
	if readErr != nil || !bytes.Equal(current, occupied) {
		t.Fatalf("rejected apply overwrote the new output file: %v", readErr)
	}
}

func TestSetupNativeRejectsCredentialsInPublicDirectory(t *testing.T) {
	for _, key := range []string{"keys_path", "internal_token_path"} {
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, "config"), 0o755); err != nil {
			t.Fatal(err)
		}
		storage := map[string]any{
			"base_dir": "..", "perm_path": "backend/data/perm.json", "temp_path": "backend/data/temp.json",
			"keys_path": "backend/data/keys.json", "internal_token_path": "backend/data/internal_token",
		}
		storage[key] = "frontend/secret.json"
		configValue := map[string]any{
			"site":    map[string]any{"domain": "https://example.com"},
			"storage": storage,
		}
		raw, err := json.Marshal(configValue)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "config", "config.json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		arguments := []string{"--non-interactive", "--yes", "--mode", "native", "--domain", "https://example.com", "--output", dir}
		err = Run(context.Background(), arguments, strings.NewReader(""), &bytes.Buffer{})
		if err == nil || !strings.Contains(err.Error(), "HTTP 公开目录") {
			t.Fatalf("credentials inside the public directory were accepted (%s): %v", key, err)
		}
		if _, statErr := os.Stat(filepath.Join(dir, "deploy", "short-nurl.conf")); !os.IsNotExist(statErr) {
			t.Fatalf("rejected installation wrote the site configuration (%s): %v", key, statErr)
		}
	}
}

func TestSetupNativeRejectsPrivateKeyInPublicDirectory(t *testing.T) {
	dir := t.TempDir()
	publicDir := filepath.Join(dir, "frontend")
	if err := os.MkdirAll(publicDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cert := filepath.Join(dir, "tls.crt")
	key := filepath.Join(publicDir, "tls.key")
	for _, path := range []string{cert, key} {
		if err := os.WriteFile(path, []byte("placeholder"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	arguments := []string{"--non-interactive", "--yes", "--mode", "native", "--domain", "https://example.com", "--output", dir, "--tls", "certificate", "--certificate", cert, "--private-key", key}
	err := Run(context.Background(), arguments, strings.NewReader(""), &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "HTTP 公开目录") {
		t.Fatalf("a TLS private key inside the public directory was accepted: %v", err)
	}
}

func writeNativeConfigWithKeysPath(t *testing.T, dir, keysPath string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	configValue := map[string]any{
		"site": map[string]any{"domain": "https://example.com"},
		"storage": map[string]any{
			"base_dir": "..", "perm_path": "backend/data/perm.json", "temp_path": "backend/data/temp.json",
			"keys_path": keysPath, "internal_token_path": "backend/data/internal_token",
		},
	}
	raw, err := json.Marshal(configValue)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config", "config.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestSetupNativeRejectsSymlinkInsidePublicDirectory(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(dir, "outside.json")
	if err := os.WriteFile(outside, []byte(`{"onetime_pool":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	publicDir := filepath.Join(dir, "frontend")
	if err := os.MkdirAll(publicDir, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(publicDir, "keys.json")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	writeNativeConfigWithKeysPath(t, dir, "frontend/keys.json")
	arguments := []string{"--non-interactive", "--yes", "--mode", "native", "--domain", "https://example.com", "--output", dir}
	err := Run(context.Background(), arguments, strings.NewReader(""), &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "HTTP 公开目录") {
		t.Fatalf("a credential path inside the public directory was accepted despite its link target: %v", err)
	}
	kept, readErr := os.ReadFile(outside)
	if readErr != nil || string(kept) != `{"onetime_pool":[]}` {
		t.Fatalf("rejected installation changed the link target: %v", readErr)
	}
}

func TestSetupNativeRejectsSymlinkIntoPublicDirectory(t *testing.T) {
	dir := t.TempDir()
	publicDir := filepath.Join(dir, "frontend")
	if err := os.MkdirAll(publicDir, 0o755); err != nil {
		t.Fatal(err)
	}
	realKeys := filepath.Join(publicDir, "keys.json")
	if err := os.WriteFile(realKeys, []byte(`{"onetime_pool":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	privateDir := filepath.Join(dir, "private")
	if err := os.MkdirAll(privateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(privateDir, "keys.json")
	if err := os.Symlink(realKeys, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	writeNativeConfigWithKeysPath(t, dir, "private/keys.json")
	arguments := []string{"--non-interactive", "--yes", "--mode", "native", "--domain", "https://example.com", "--output", dir}
	err := Run(context.Background(), arguments, strings.NewReader(""), &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "HTTP 公开目录") {
		t.Fatalf("a credential linked into the public directory was accepted: %v", err)
	}
}

func TestSetupNativeRejectsLinkedPublicDirectory(t *testing.T) {
	dir := t.TempDir()
	realFrontend := filepath.Join(dir, "real-frontend")
	if err := os.MkdirAll(realFrontend, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realFrontend, filepath.Join(dir, "frontend")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	keys := filepath.Join(realFrontend, "keys.json")
	if err := os.WriteFile(keys, []byte(`{"onetime_pool":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	writeNativeConfigWithKeysPath(t, dir, "frontend/keys.json")
	arguments := []string{"--non-interactive", "--yes", "--mode", "native", "--domain", "https://example.com", "--output", dir}
	err := Run(context.Background(), arguments, strings.NewReader(""), &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "HTTP 公开目录") {
		t.Fatalf("credentials under a linked public directory were accepted: %v", err)
	}
}

func TestSetupNativeRejectsNestedLinkUnderPublicDirectory(t *testing.T) {
	dir := t.TempDir()
	publicDir := filepath.Join(dir, "frontend")
	if err := os.MkdirAll(publicDir, 0o755); err != nil {
		t.Fatal(err)
	}
	privateDir := filepath.Join(dir, "private")
	if err := os.MkdirAll(privateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(privateDir, filepath.Join(publicDir, "assets")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	keys := filepath.Join(privateDir, "keys.json")
	if err := os.WriteFile(keys, []byte(`{"onetime_pool":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	writeNativeConfigWithKeysPath(t, dir, "frontend/assets/keys.json")
	arguments := []string{"--non-interactive", "--yes", "--mode", "native", "--domain", "https://example.com", "--output", dir}
	err := Run(context.Background(), arguments, strings.NewReader(""), &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "HTTP 公开目录") {
		t.Fatalf("credentials reachable through a nested public link were accepted: %v", err)
	}
}

func TestSetupNativeRejectsIndexPageAsCredential(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte(`{"onetime_pool":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	writeNativeConfigWithKeysPath(t, dir, "index.html")
	arguments := []string{"--non-interactive", "--yes", "--mode", "native", "--domain", "https://example.com", "--output", dir}
	err := Run(context.Background(), arguments, strings.NewReader(""), &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "HTTP 公开目录") {
		t.Fatalf("the index page was accepted as a credential path: %v", err)
	}
}

func TestNativeConfigRestrictsSymlinksInStaticPaths(t *testing.T) {
	dir := t.TempDir()
	arguments := []string{"--non-interactive", "--yes", "--mode", "native", "--domain", "https://example.com", "--output", dir}
	if err := Run(context.Background(), arguments, strings.NewReader(""), &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "deploy", "short-nurl.conf"))
	if err != nil {
		t.Fatal(err)
	}
	content := string(raw)
	if runtime.GOOS == "windows" {
		if strings.Contains(content, "disable_symlinks") {
			t.Fatal("windows native configuration uses an unsupported directive")
		}
		return
	}
	if !strings.Contains(content, "disable_symlinks on from=$document_root;") {
		t.Fatal("static server does not reject symlinks in static paths")
	}
}

func TestSetupNativeWindowsRejectsPublicLinkToPrivateCredential(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows 公开目录链接检查")
	}
	for _, linkToDir := range []bool{false, true} {
		dir := t.TempDir()
		privateDir := filepath.Join(dir, "private")
		if err := os.MkdirAll(privateDir, 0o700); err != nil {
			t.Fatal(err)
		}
		keys := filepath.Join(privateDir, "keys.json")
		if err := os.WriteFile(keys, []byte(`{"onetime_pool":[]}`), 0o600); err != nil {
			t.Fatal(err)
		}
		publicDir := filepath.Join(dir, "frontend")
		if err := os.MkdirAll(publicDir, 0o755); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(publicDir, "leak")
		target := keys
		if linkToDir {
			target = privateDir
		}
		if err := os.Symlink(target, link); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		writeNativeConfigWithKeysPath(t, dir, "private/keys.json")
		arguments := []string{"--non-interactive", "--yes", "--mode", "native", "--domain", "https://example.com", "--output", dir}
		err := Run(context.Background(), arguments, strings.NewReader(""), &bytes.Buffer{})
		if err == nil || !strings.Contains(err.Error(), "公开目录不允许符号链接") {
			t.Fatalf("a public link to a private credential was accepted (dir=%v): %v", linkToDir, err)
		}
	}
}

func TestSetupNativeWindowsRejectsNestedLinkBehindPublicLink(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows 公开目录链接检查")
	}
	dir := t.TempDir()
	privateDir := filepath.Join(dir, "private")
	if err := os.MkdirAll(privateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	keys := filepath.Join(privateDir, "keys.json")
	if err := os.WriteFile(keys, []byte(`{"onetime_pool":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	bridge := filepath.Join(dir, "bridge")
	if err := os.MkdirAll(bridge, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(keys, filepath.Join(bridge, "leak")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	publicDir := filepath.Join(dir, "frontend")
	if err := os.MkdirAll(publicDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(bridge, filepath.Join(publicDir, "assets")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	writeNativeConfigWithKeysPath(t, dir, "private/keys.json")
	arguments := []string{"--non-interactive", "--yes", "--mode", "native", "--domain", "https://example.com", "--output", dir}
	err := Run(context.Background(), arguments, strings.NewReader(""), &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "公开目录不允许符号链接") {
		t.Fatalf("a nested link behind a public directory link was accepted: %v", err)
	}
}

func TestSetupNativeWindowsRejectsLinkToFutureCredential(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows 公开目录链接检查")
	}
	dir := t.TempDir()
	privateDir := filepath.Join(dir, "private")
	if err := os.MkdirAll(privateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	publicDir := filepath.Join(dir, "frontend")
	if err := os.MkdirAll(publicDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// 凭证尚未创建，公开链接已指向未来的凭证路径。
	if err := os.Symlink(filepath.Join(privateDir, "keys.json"), filepath.Join(publicDir, "leak")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	writeNativeConfigWithKeysPath(t, dir, "private/keys.json")
	arguments := []string{"--non-interactive", "--yes", "--mode", "native", "--domain", "https://example.com", "--output", dir}
	err := Run(context.Background(), arguments, strings.NewReader(""), &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "公开目录不允许符号链接") {
		t.Fatalf("a public link to a not-yet-created credential was accepted: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(privateDir, "keys.json")); !os.IsNotExist(statErr) {
		t.Fatalf("rejected installation initialized the credential: %v", statErr)
	}
}

func TestSetupComposeConfigRestoreFailureKeepsBothCopies(t *testing.T) {
	dir := t.TempDir()
	writeComposeKeysInDataDir(t, dir)
	plan := buildComposePlanForTest(t, dir)
	if len(plan.Moves) == 0 {
		t.Fatal("plan did not record the credential relocation")
	}
	// 配置写入成功后 logs 目录创建失败（被普通文件占用）；回滚前把配置换成指向目录的
	// 符号链接，恢复写入必然失败：两侧凭证副本都必须保留。
	if err := os.MkdirAll(filepath.Join(dir, "deploy"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "logs"), []byte("occupied"), 0o600); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dir, "config", "config.json")
	blocker := filepath.Join(dir, "blocker")
	if err := os.MkdirAll(blocker, 0o755); err != nil {
		t.Fatal(err)
	}
	probe := filepath.Join(dir, "probe-link")
	if err := os.Symlink(blocker, probe); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	_ = os.Remove(probe)
	beforeRestore := func() {
		if removeErr := os.Remove(configPath); removeErr != nil {
			t.Errorf("remove config: %v", removeErr)
		}
		if linkErr := os.Symlink(blocker, configPath); linkErr != nil {
			t.Errorf("link config: %v", linkErr)
		}
	}
	err := plan.applyBeforeRestore(context.Background(), beforeRestore)
	if err == nil {
		t.Fatal("apply succeeded despite an occupied deploy path")
	}
	if !strings.Contains(err.Error(), "配置状态无法确认") {
		t.Fatalf("apply did not report the unconfirmed configuration: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "backend", "data", "keys.json")); statErr != nil {
		t.Fatalf("source credential copy was removed: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "backend", "keys", "keys.json")); statErr != nil {
		t.Fatalf("relocated credential copy was removed: %v", statErr)
	}
}
