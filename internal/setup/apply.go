package setup

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/UeCook/Short_NURL/internal/apikey"
	"github.com/UeCook/Short_NURL/internal/config"
	"github.com/UeCook/Short_NURL/internal/store"
)

func filepathSeparator() rune { return os.PathSeparator }

type File struct {
	Path     string
	Content  []byte
	Mode     os.FileMode
	Existing bool
}

type Plan struct {
	Options     Options
	Files       []File
	Moves       []secretMove
	ResidentKey string
	OnetimeKeys []string
	ComposePath string
	NginxPath   string
}

// secretMove 记录一次凭证迁移；BuildPlan 只生成计划，Apply 在用户确认后执行。
type secretMove struct {
	Source string
	Target string
}

// validateExistingData 校验已有数据与密钥文件可读且未损坏。
func validateExistingData(loaded *config.Config) error {
	for _, path := range []string{loaded.PermPath, loaded.TempPath, loaded.KeysPath} {
		info, err := os.Stat(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if info.IsDir() {
			return fmt.Errorf("数据文件必须是普通文件：%s", path)
		}
		if path == loaded.KeysPath {
			raw, readErr := os.ReadFile(path)
			if readErr != nil {
				return readErr
			}
			if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
				return fmt.Errorf("已有密钥文件损坏，未覆盖：%s", path)
			}
			var keys apikey.File
			if jsonErr := json.Unmarshal(raw, &keys); jsonErr != nil {
				return fmt.Errorf("已有密钥文件损坏，未覆盖：%w", jsonErr)
			}
			continue
		}
		storage := store.New(path, "+08:00")
		if path == loaded.TempPath {
			storage = store.NewTemporary(path, "+08:00")
		}
		if _, readErr := storage.Read(); readErr != nil {
			return fmt.Errorf("已有数据文件损坏，未覆盖：%s：%w", path, readErr)
		}
	}
	return nil
}

func BuildPlan(options Options) (*Plan, error) {
	if err := options.normalize(); err != nil {
		return nil, err
	}
	configPath := filepath.Join(options.Output, "config", "config.json")
	loaded, encoded, moves, err := buildConfig(options)
	if err != nil {
		return nil, err
	}
	if err := validateExistingData(loaded); err != nil {
		return nil, err
	}
	plan := &Plan{Options: options, Moves: moves, NginxPath: filepath.Join(options.Output, "deploy", "short-nurl.conf"), ComposePath: filepath.Join(options.Output, "deploy", "compose.yaml")}
	plan.Files = append(plan.Files, File{Path: configPath, Content: encoded, Mode: 0o600})
	nginx, err := renderNginx(options, loaded)
	if err != nil {
		return nil, err
	}
	plan.Files = append(plan.Files, File{Path: plan.NginxPath, Content: nginx, Mode: 0o644})
	mime, err := templates.ReadFile("templates/mime.types")
	if err != nil {
		return nil, err
	}
	plan.Files = append(plan.Files, File{Path: filepath.Join(options.Output, "deploy", "mime.types"), Content: mime, Mode: 0o644})
	if options.Mode == "compose" {
		dockerfile, err := templates.ReadFile("templates/Dockerfile.tmpl")
		if err != nil {
			return nil, err
		}
		compose, err := renderCompose(options, loaded)
		if err != nil {
			return nil, err
		}
		plan.Files = append(plan.Files, File{Path: filepath.Join(options.Output, "deploy", "Dockerfile"), Content: dockerfile, Mode: 0o644})
		plan.Files = append(plan.Files, File{Path: plan.ComposePath, Content: compose, Mode: 0o644})
		environment := fmt.Sprintf("PUBLIC_PORT=%d\nSITE_DOMAIN=%s\n", options.Port, options.Domain)
		plan.Files = append(plan.Files, File{Path: filepath.Join(options.Output, "deploy", ".env"), Content: []byte(environment), Mode: 0o600})
	}
	for index := range plan.Files {
		if info, statErr := os.Stat(plan.Files[index].Path); statErr == nil {
			if info.IsDir() {
				return nil, fmt.Errorf("目标必须是文件：%s", plan.Files[index].Path)
			}
			plan.Files[index].Existing = true
		} else if !os.IsNotExist(statErr) {
			return nil, statErr
		}
	}
	return plan, nil
}

func buildConfig(options Options) (*config.Config, []byte, []secretMove, error) {
	configPath := filepath.Join(options.Output, "config", "config.json")
	root := make(map[string]any)
	existing := false
	if raw, err := os.ReadFile(configPath); err == nil {
		existing = true
		stripped, stripErr := config.StripJSONC(raw)
		if stripErr != nil {
			return nil, nil, nil, fmt.Errorf("已有配置语法错误，未覆盖：%w", stripErr)
		}
		if err := json.Unmarshal(stripped, &root); err != nil {
			return nil, nil, nil, fmt.Errorf("已有配置损坏，未覆盖：%w", err)
		}
		if root == nil {
			return nil, nil, nil, fmt.Errorf("已有配置损坏，未覆盖：根值必须是 JSON 对象")
		}
	} else if !os.IsNotExist(err) {
		return nil, nil, nil, err
	}
	defaults, _ := json.Marshal(config.Default())
	var defaultRoot map[string]any
	if err := json.Unmarshal(defaults, &defaultRoot); err != nil {
		return nil, nil, nil, err
	}
	mergeMissing(root, defaultRoot)
	var moves []secretMove
	if options.Mode == "compose" {
		// 已有容器路径先还原为宿主机相对路径，再做安装目录检查。
		normalizeContainerStorage(root, configPath, options.Output)
		var planErr error
		moves, planErr = relocateComposeSecrets(root, options)
		if planErr != nil {
			return nil, nil, nil, planErr
		}
		if isDefaultTemplateConfig(configPath) {
			storage, _ := root["storage"].(map[string]any)
			if storage != nil {
				storage["keys_path"] = filepath.Join(options.Output, "backend", "keys", "keys.json")
			}
		}
	}
	if existing {
		if err := checkExistingStorage(root, configPath, options.Output); err != nil {
			return nil, nil, nil, err
		}
	} else {
		setPath(root, "storage.base_dir", "..")
		setPath(root, "storage.perm_path", "backend/data/perm.json")
		setPath(root, "storage.temp_path", "backend/data/temp.json")
		if options.Mode == "compose" {
			setPath(root, "storage.keys_path", "backend/keys/keys.json")
			setPath(root, "storage.internal_token_path", "backend/internal/internal_token")
		} else {
			setPath(root, "storage.keys_path", "backend/data/keys.json")
			setPath(root, "storage.internal_token_path", "backend/data/internal_token")
		}
	}
	setPath(root, "site.domain", options.Domain)
	setPath(root, "site.panel_origin", options.Domain)
	if options.Mode == "compose" {
		setPath(root, "server.listen", "0.0.0.0:8080")
		setPath(root, "internal.host", "http://openresty:18500")
		setPath(root, "abuse.trusted_proxies", []any{"127.0.0.1/32", "::1/128", "172.16.0.0/12"})
	} else {
		setPath(root, "server.listen", "127.0.0.1:18080")
		setPath(root, "internal.host", "http://127.0.0.1:18500")
	}
	encoded, err := store.EncodePretty(root)
	if err != nil {
		return nil, nil, nil, err
	}
	cfg := config.Default()
	if err := config.UnmarshalWithDefaults(encoded, cfg); err != nil {
		return nil, nil, nil, fmt.Errorf("生成的配置无效：%w", err)
	}
	cfg.ConfigPath = configPath
	cfg.ConfigDir = filepath.Dir(configPath)
	cfg.ResolveForSetup()
	if err := cfg.ValidateForSetup(); err != nil {
		return nil, nil, nil, fmt.Errorf("生成的配置无效：%w", err)
	}
	if options.Mode != "compose" {
		if err := checkNativeSecretPlacement(options, cfg); err != nil {
			return nil, nil, nil, err
		}
		return cfg, encoded, moves, nil
	}
	layout, err := buildComposeLayout(options, cfg)
	if err != nil {
		return nil, nil, nil, err
	}
	containerPaths := cloneJSONMap(root)
	containerConfigPaths(containerPaths, layout)
	containerEncoded, err := store.EncodePretty(containerPaths)
	if err != nil {
		return nil, nil, nil, err
	}
	if _, err := containerConfig(options, cfg); err != nil {
		return nil, nil, nil, err
	}
	return cfg, containerEncoded, moves, nil
}

func cloneJSONMap(source map[string]any) map[string]any {
	encoded, err := json.Marshal(source)
	if err != nil {
		return source
	}
	var cloned map[string]any
	if err := json.Unmarshal(encoded, &cloned); err != nil {
		return source
	}
	return cloned
}

// checkExistingStorage 保留已有安装的数据路径；自定义目录不在安装目录内时停止。
func checkExistingStorage(root map[string]any, configPath, output string) error {
	storage, _ := root["storage"].(map[string]any)
	if storage == nil {
		return nil
	}
	base, _ := storage["base_dir"].(string)
	if base == "" {
		base = ".."
	}
	if !filepath.IsAbs(base) {
		base = filepath.Join(filepath.Dir(configPath), base)
	}
	base = filepath.Clean(base)
	for _, key := range []string{"perm_path", "temp_path", "keys_path", "internal_token_path"} {
		value, _ := storage[key].(string)
		if value == "" {
			continue
		}
		resolved := value
		if !filepath.IsAbs(resolved) {
			resolved = filepath.Join(base, resolved)
		}
		resolved = filepath.Clean(resolved)
		relative, err := filepath.Rel(output, resolved)
		if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			return fmt.Errorf("已有数据位于安装目录之外，请先迁移到 %s 后重新运行向导：%s", filepath.Join(output, "backend", "data"), resolved)
		}
	}
	return nil
}

// isDefaultTemplateConfig 识别仓库自带的占位配置：站点域名仍为模板占位符。
func isDefaultTemplateConfig(configPath string) bool {
	raw, err := os.ReadFile(configPath)
	if err != nil {
		return false
	}
	stripped, err := config.StripJSONC(raw)
	if err != nil {
		return false
	}
	var value map[string]any
	if err := json.Unmarshal(stripped, &value); err != nil {
		return false
	}
	site, _ := value["site"].(map[string]any)
	domain, _ := site["domain"].(string)
	return domain == "{你的域名}"
}

// normalizeContainerStorage 把已有配置中的容器数据路径还原为相对配置文件的路径。
func normalizeContainerStorage(root map[string]any, configPath, output string) {
	storage, _ := root["storage"].(map[string]any)
	if storage == nil {
		return
	}
	base, _ := storage["base_dir"].(string)
	if base == "" {
		base = ".."
	}
	base = hostDataPath(output, base)
	if !filepath.IsAbs(base) {
		base = filepath.Join(filepath.Dir(configPath), base)
	}
	base = filepath.Clean(base)
	relativeBase, err := filepath.Rel(filepath.Dir(configPath), base)
	if err == nil && relativeBase != ".." && !strings.HasPrefix(relativeBase, ".."+string(filepath.Separator)) {
		storage["base_dir"] = filepath.ToSlash(relativeBase)
	} else {
		storage["base_dir"] = filepath.ToSlash(base)
	}
	for _, key := range []string{"perm_path", "temp_path", "keys_path", "internal_token_path"} {
		value, _ := storage[key].(string)
		if value == "" {
			continue
		}
		resolved := hostDataPath(output, value)
		if !filepath.IsAbs(resolved) {
			resolved = filepath.Join(base, filepath.FromSlash(resolved))
		}
		resolved = filepath.Clean(resolved)
		relative, err := filepath.Rel(base, resolved)
		if err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			storage[key] = filepath.ToSlash(relative)
		} else {
			storage[key] = filepath.ToSlash(resolved)
		}
	}
}

// relocateComposeSecrets 为位于 OpenResty 可读取目录内的凭证文件生成迁移计划：
// 冷库等公开目录内的密钥与内部令牌移动到安装目录的 backend/keys 与 backend/internal，
// 文件内容与旧备份保持不变；公开目录内的 TLS 私钥无法自动迁移，直接停止安装。
// 本函数只修改配置数据并返回迁移清单，实际移动由 Apply 在用户确认后执行。
func relocateComposeSecrets(root map[string]any, options Options) ([]secretMove, error) {
	storage, _ := root["storage"].(map[string]any)
	if storage == nil {
		return nil, nil
	}
	output := options.Output
	base, _ := storage["base_dir"].(string)
	if base == "" {
		base = ".."
	}
	if !filepath.IsAbs(base) {
		base = filepath.Join(output, "config", base)
	}
	resolve := func(value string) string {
		if !filepath.IsAbs(value) {
			value = filepath.Join(base, filepath.FromSlash(value))
		}
		return filepath.Clean(value)
	}
	writeStoragePath := func(key, resolved string) {
		relative, err := filepath.Rel(base, resolved)
		if err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			storage[key] = filepath.ToSlash(relative)
		} else {
			storage[key] = filepath.ToSlash(resolved)
		}
	}
	coldDir := filepath.Dir(resolve(stringValue(storage["perm_path"])))
	if err := checkPrivateKeyPlacement(options, coldDir); err != nil {
		return nil, err
	}
	readable := append(hostReadableDirs(options, coldDir), filepath.Dir(resolve(stringValue(storage["internal_token_path"]))))
	var moves []secretMove
	for _, item := range []struct {
		key       string
		targetDir string
	}{
		{key: "keys_path", targetDir: filepath.Join(output, "backend", "keys")},
		{key: "internal_token_path", targetDir: filepath.Join(output, "backend", "internal")},
	} {
		value := stringValue(storage[item.key])
		if value == "" {
			continue
		}
		resolved := resolve(value)
		secretPath, err := resolveHostPath(resolved)
		if err != nil {
			return nil, fmt.Errorf("无法解析 %s 的实际路径：%w", item.key, err)
		}
		if !pathInReadableDirs(secretPath, readable) {
			continue
		}
		if info, lstatErr := os.Lstat(resolved); lstatErr == nil && info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("%s 是符号链接，无法自动迁移，请手动处理：%s", item.key, resolved)
		}
		target := filepath.Join(item.targetDir, filepath.Base(resolved))
		if filepath.Clean(resolved) == filepath.Clean(target) {
			continue
		}
		if err := validateSecretMove(resolved, target); err != nil {
			return nil, err
		}
		moves = append(moves, secretMove{Source: resolved, Target: target})
		writeStoragePath(item.key, target)
	}
	return moves, nil
}

func stringValue(value any) string {
	text, _ := value.(string)
	return text
}

// hostReadableDirs 列出 OpenResty 可读取的宿主机目录：冷库目录、内部令牌目录、
// 静态资源、Lua、日志与 Nginx 临时目录。令牌目录会挂载给 OpenResty，同样视为公开。
func hostReadableDirs(options Options, coldDir string) []string {
	output := options.Output
	readable := []string{coldDir, filepath.Join(output, "frontend"), filepath.Join(output, "backend", "lua"), filepath.Join(output, "logs")}
	for _, name := range []string{"client_body_temp", "proxy_temp", "fastcgi_temp", "uwsgi_temp", "scgi_temp"} {
		readable = append(readable, filepath.Join(output, name))
	}
	return readable
}

// pathInReadableDirs 判断实际路径是否位于任一公开目录内；目录按实际路径解析后比较。
func pathInReadableDirs(secretPath string, readable []string) bool {
	secretDir := filepath.Dir(secretPath)
	for _, dir := range readable {
		publicDir, err := resolveHostDir(dir)
		if err != nil {
			continue
		}
		if hostDirContains(publicDir, secretDir) || hostDirContains(publicDir, secretPath) {
			return true
		}
	}
	return false
}

// checkNativeSecretPlacement 拒绝 native 模式把凭证放在 HTTP 公开目录内：
// 生成的站点配置直接提供 frontend 目录中的文件，密钥、内部令牌与 TLS 私钥
// 位于其中时可能通过 HTTP 读取明文。配置路径、父目录解析后的写入位置与
// 符号链接最终目标任一落入公开目录都拒绝。
func checkNativeSecretPlacement(options Options, loaded *config.Config) error {
	publicDirs := []string{filepath.Join(options.Output, "frontend")}
	indexPath := filepath.Join(options.Output, "index.html")
	indexTargets := []string{indexPath}
	if resolved, err := resolveHostPath(indexPath); err == nil {
		indexTargets = append(indexTargets, resolved)
	}
	secrets := []struct {
		label string
		path  string
	}{
		{label: "keys_path", path: loaded.KeysPath},
		{label: "internal_token_path", path: loaded.InternalTokenPath},
	}
	if options.TLS == "certificate" && options.PrivateKey != "" {
		privateKey := options.PrivateKey
		if !filepath.IsAbs(privateKey) {
			privateKey = filepath.Join(options.Output, privateKey)
		}
		secrets = append(secrets, struct {
			label string
			path  string
		}{label: "private_key", path: privateKey})
	}
	for _, secret := range secrets {
		lexical, err := filepath.Abs(secret.path)
		if err != nil {
			return fmt.Errorf("无法解析 %s 的路径：%w", secret.label, err)
		}
		parentResolved, err := resolveHostDir(filepath.Dir(lexical))
		if err != nil {
			return fmt.Errorf("无法解析 %s 所在目录：%w", secret.label, err)
		}
		writePath := filepath.Join(parentResolved, filepath.Base(lexical))
		target, err := resolveHostPath(lexical)
		if err != nil {
			return fmt.Errorf("无法解析 %s 的实际路径：%w", secret.label, err)
		}
		exposed := false
		for _, candidate := range []string{lexical, writePath, target} {
			if nativePathExposed(candidate, publicDirs) {
				exposed = true
			}
			candidateTargets := []string{candidate}
			if resolved, resolveErr := resolveHostPath(candidate); resolveErr == nil {
				candidateTargets = append(candidateTargets, resolved)
			}
			for _, candidateTarget := range candidateTargets {
				for _, indexTarget := range indexTargets {
					if filepath.Clean(candidateTarget) == filepath.Clean(indexTarget) {
						exposed = true
					}
				}
			}
		}
		if exposed {
			return fmt.Errorf("native 模式要求 %s 位于 HTTP 公开目录之外：%s", secret.label, secret.path)
		}
		if runtime.GOOS == "windows" {
			if err := rejectWindowsSymlinks(secret.path); err != nil {
				return fmt.Errorf("native 模式不支持符号链接形式的 %s：%w", secret.label, err)
			}
		}
	}
	if runtime.GOOS == "windows" {
		if err := checkWindowsPublicLinks(options.Output); err != nil {
			return err
		}
	}
	return nil
}

// checkWindowsPublicLinks 拒绝 Windows 原生部署的公开静态目录中出现符号链接
// 与重解析点：标准 Windows 构建的 Nginx 无法在请求时限制链接越界，
// 链接目标可能指向凭证文件、凭证目录或尚未创建的凭证路径。
func checkWindowsPublicLinks(output string) error {
	publicDirs := []string{filepath.Join(output, "frontend")}
	indexPath := filepath.Join(output, "index.html")
	if info, err := os.Lstat(indexPath); err == nil && (info.Mode()&os.ModeSymlink != 0 || isReparsePoint(info)) {
		return fmt.Errorf("native 模式的首页文件是符号链接，请手动处理：%s", indexPath)
	}
	for _, dir := range publicDirs {
		err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, walkErr error) error {
			if walkErr != nil {
				if os.IsNotExist(walkErr) {
					return nil
				}
				return walkErr
			}
			info, infoErr := entry.Info()
			if infoErr != nil {
				return infoErr
			}
			if info.Mode()&os.ModeSymlink != 0 || isReparsePoint(info) {
				return fmt.Errorf("native 模式的公开目录不允许符号链接或目录联接，请手动处理：%s", path)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// rejectWindowsSymlinks 拒绝 Windows 原生部署中凭证路径上的符号链接与目录联接：
// 标准 Windows 构建的 Nginx 不支持 disable_symlinks，无法在请求时限制链接越界。
func rejectWindowsSymlinks(path string) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	current := filepath.Clean(abs)
	for {
		info, statErr := os.Lstat(current)
		if statErr == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("路径包含符号链接：%s", current)
			}
			if isReparsePoint(info) {
				return fmt.Errorf("路径包含目录联接或重解析点：%s", current)
			}
		} else if !os.IsNotExist(statErr) {
			return statErr
		}
		parent := filepath.Dir(current)
		if parent == current {
			return nil
		}
		current = parent
	}
}

// nativePathExposed 同时按原始公开路径与解析后的公开路径判断包含关系，
// 公开目录本身或其子目录为符号链接时也不放行。
func nativePathExposed(candidate string, publicDirs []string) bool {
	for _, dir := range publicDirs {
		absDir, err := filepath.Abs(dir)
		if err == nil && hostDirContains(absDir, candidate) {
			return true
		}
		resolved, err := resolveHostDir(dir)
		if err != nil {
			continue
		}
		if hostDirContains(resolved, candidate) {
			return true
		}
		if resolvedCandidate, resolveErr := resolveHostPath(candidate); resolveErr == nil && hostDirContains(resolved, resolvedCandidate) {
			return true
		}
	}
	return false
}

// checkPrivateKeyPlacement 拒绝把 TLS 私钥放在 OpenResty 可读取的目录内。
func checkPrivateKeyPlacement(options Options, coldDir string) error {
	if options.TLS != "certificate" || options.PrivateKey == "" {
		return nil
	}
	privateKey := options.PrivateKey
	if !filepath.IsAbs(privateKey) {
		privateKey = filepath.Join(options.Output, privateKey)
	}
	resolved, err := resolveHostPath(privateKey)
	if err != nil {
		return fmt.Errorf("无法解析 private_key 的实际路径：%w", err)
	}
	if pathInReadableDirs(resolved, hostReadableDirs(options, coldDir)) {
		return fmt.Errorf("compose 模式要求 TLS 私钥位于 OpenResty 不可访问的独立目录：%s", options.PrivateKey)
	}
	return nil
}

// validateSecretMove 在任何写入前校验迁移的源与目标：
// 源文件为符号链接、源与目标指向同一实际文件、目标已存在且内容不同时停止。
func validateSecretMove(source, target string) error {
	if filepath.Clean(source) == filepath.Clean(target) {
		return nil
	}
	if info, err := os.Lstat(source); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("凭证文件是符号链接，无法自动迁移，请手动处理：%s", source)
	} else if err != nil && !os.IsNotExist(err) {
		return err
	}
	if info, err := os.Lstat(source + ".bak"); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("凭证备份是符号链接，无法自动迁移，请手动处理：%s", source+".bak")
	} else if err != nil && !os.IsNotExist(err) {
		return err
	}
	if info, err := os.Lstat(target); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("凭证迁移目标是符号链接，请手动处理：%s", target)
	} else if err != nil && !os.IsNotExist(err) {
		return err
	}
	if info, err := os.Lstat(secretBackupArchivePath(target)); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("凭证备份迁移目标是符号链接，请手动处理：%s", secretBackupArchivePath(target))
	} else if err != nil && !os.IsNotExist(err) {
		return err
	}
	sourceInfo, sourceErr := os.Stat(source)
	if sourceErr != nil && !os.IsNotExist(sourceErr) {
		return sourceErr
	}
	targetInfo, targetErr := os.Stat(target)
	if targetErr != nil && !os.IsNotExist(targetErr) {
		return targetErr
	}
	if sourceErr == nil && targetErr == nil && os.SameFile(sourceInfo, targetInfo) {
		return fmt.Errorf("凭证迁移的源与目标指向同一文件，请手动处理：%s", target)
	}
	sourceBackupInfo, sourceBackupErr := os.Stat(source + ".bak")
	if sourceBackupErr != nil && !os.IsNotExist(sourceBackupErr) {
		return sourceBackupErr
	}
	targetBackupInfo, targetBackupErr := os.Stat(secretBackupArchivePath(target))
	if targetBackupErr != nil && !os.IsNotExist(targetBackupErr) {
		return targetBackupErr
	}
	if sourceBackupErr == nil && targetBackupErr == nil && os.SameFile(sourceBackupInfo, targetBackupInfo) {
		return fmt.Errorf("凭证备份迁移的源与目标指向同一文件，请手动处理：%s", secretBackupArchivePath(target))
	}
	if sourceErr == nil {
		raw, err := os.ReadFile(source)
		if err != nil {
			return err
		}
		if targetErr == nil {
			existing, readErr := os.ReadFile(target)
			if readErr != nil {
				return readErr
			}
			if !bytes.Equal(existing, raw) {
				return fmt.Errorf("凭证迁移目标已存在且内容不同，请手动处理：%s", target)
			}
		}
	}
	if raw, err := os.ReadFile(source + ".bak"); err == nil {
		if existing, readErr := os.ReadFile(secretBackupArchivePath(target)); readErr == nil {
			if !bytes.Equal(existing, raw) {
				return fmt.Errorf("凭证备份迁移目标已存在且内容不同，请手动处理：%s", secretBackupArchivePath(target))
			}
		} else if !os.IsNotExist(readErr) {
			return readErr
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	return nil
}

// secretBackupArchivePath 返回迁移备份的保存路径：独立于主文件的 .bak，
// 密钥初始化的原子写入不会覆盖该文件。
func secretBackupArchivePath(target string) string {
	return target + ".pre-setup.bak"
}

// movedSecret 记录一次凭证迁移中每个文件的初始状态与已执行的变更，
// 中途失败时按记录逐项恢复；主文件与旧备份分别跟踪。
type movedSecret struct {
	move                secretMove
	sourceRaw           []byte
	sourceMode          os.FileMode
	sourceHad           bool
	targetHad           bool
	targetCreated       bool
	sourceRemoved       bool
	backupRaw           []byte
	backupMode          os.FileMode
	backupHad           bool
	backupTargetHad     bool
	backupTargetCreated bool
	backupRemoved       bool
}

// executeSecretMove 执行一次凭证迁移：先完成全部校验，再写入目标、删除源。
// 任何一步失败都返回已记录的状态，调用方据此回滚已执行的变更。
var writeSecretTarget = func(path string, raw []byte) error {
	return store.WriteFileAtomic(path, raw, 0o600, false)
}

func executeSecretMove(move secretMove) (*movedSecret, error) {
	if err := validateSecretMove(move.Source, move.Target); err != nil {
		return nil, err
	}
	state := &movedSecret{move: move}
	if info, err := os.Stat(move.Source); err == nil {
		state.sourceHad = true
		state.sourceMode = info.Mode().Perm()
		raw, readErr := os.ReadFile(move.Source)
		if readErr != nil {
			return state, readErr
		}
		state.sourceRaw = raw
	} else if !os.IsNotExist(err) {
		return state, err
	}
	if _, err := os.Stat(move.Target); err == nil {
		state.targetHad = true
	} else if !os.IsNotExist(err) {
		return state, err
	}
	if info, err := os.Stat(move.Source + ".bak"); err == nil {
		state.backupHad = true
		state.backupMode = info.Mode().Perm()
		raw, readErr := os.ReadFile(move.Source + ".bak")
		if readErr != nil {
			return state, readErr
		}
		state.backupRaw = raw
	} else if !os.IsNotExist(err) {
		return state, err
	}
	if _, err := os.Stat(secretBackupArchivePath(move.Target)); err == nil {
		state.backupTargetHad = true
	} else if !os.IsNotExist(err) {
		return state, err
	}
	if state.sourceHad && !state.targetHad {
		if err := os.MkdirAll(filepath.Dir(move.Target), 0o700); err != nil {
			return state, err
		}
		if err := writeSecretTarget(move.Target, state.sourceRaw); err != nil {
			return state, err
		}
		state.targetCreated = true
	}
	if state.backupHad && !state.backupTargetHad {
		if err := os.MkdirAll(filepath.Dir(move.Target), 0o700); err != nil {
			return state, err
		}
		if err := writeSecretTarget(secretBackupArchivePath(move.Target), state.backupRaw); err != nil {
			return state, err
		}
		state.backupTargetCreated = true
	}
	if state.backupHad {
		if err := os.Remove(move.Source + ".bak"); err != nil && !os.IsNotExist(err) {
			return state, err
		}
		state.backupRemoved = true
	}
	if state.sourceHad {
		if err := os.Remove(move.Source); err != nil && !os.IsNotExist(err) {
			return state, err
		}
		state.sourceRemoved = true
	}
	return state, nil
}

// rollback 恢复源文件与源备份；只有对应源恢复成功或本就存在时才删除本次新建的目标，
// 避免恢复失败时丢失磁盘上的唯一副本。原有目标文件一律保留。
// removeTargets 为 false 时（配置状态无法确认）保留新建目标，两侧副本都不删除。
func (state *movedSecret) rollback(removeTargets bool) error {
	var failures []error
	sourceRestored := !state.sourceRemoved
	if state.sourceRemoved {
		if err := os.MkdirAll(filepath.Dir(state.move.Source), 0o700); err != nil {
			failures = append(failures, fmt.Errorf("恢复失败：%s：%w", state.move.Source, err))
		} else if err := store.WriteFileAtomic(state.move.Source, state.sourceRaw, state.sourceMode, false); err != nil {
			failures = append(failures, fmt.Errorf("恢复失败：%s：%w", state.move.Source, err))
		} else {
			sourceRestored = true
		}
	}
	backupRestored := !state.backupRemoved
	if state.backupRemoved {
		if err := store.WriteFileAtomic(state.move.Source+".bak", state.backupRaw, state.backupMode, false); err != nil {
			failures = append(failures, fmt.Errorf("恢复失败：%s：%w", state.move.Source+".bak", err))
		} else {
			backupRestored = true
		}
	}
	if state.targetCreated && sourceRestored && removeTargets {
		if err := os.Remove(state.move.Target); err != nil && !os.IsNotExist(err) {
			failures = append(failures, fmt.Errorf("恢复失败：%s：%w", state.move.Target, err))
		}
	}
	if state.backupTargetCreated && backupRestored && removeTargets {
		if err := os.Remove(secretBackupArchivePath(state.move.Target)); err != nil && !os.IsNotExist(err) {
			failures = append(failures, fmt.Errorf("恢复失败：%s：%w", secretBackupArchivePath(state.move.Target), err))
		}
	}
	return errors.Join(failures...)
}

func (plan *Plan) Apply(ctx context.Context) error {
	return plan.applyBeforeRestore(ctx, nil)
}

// applyBeforeRestore 在回滚前调用 beforeRestore（仅供测试注入故障）。
func (plan *Plan) applyBeforeRestore(ctx context.Context, beforeRestore func()) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	loaded, encoded, moves, err := buildConfig(plan.Options)
	if err != nil {
		return err
	}
	// 预览之后磁盘状态可能变化：迁移清单或生成配置与确认内容不同时停止。
	if len(moves) != len(plan.Moves) {
		return errors.New("凭证迁移清单已变化，请重新运行向导")
	}
	for index, move := range moves {
		if move != plan.Moves[index] {
			return errors.New("凭证迁移清单已变化，请重新运行向导")
		}
	}
	configCurrent := false
	for _, file := range plan.Files {
		if file.Path == filepath.Join(plan.Options.Output, "config", "config.json") {
			configCurrent = true
			if !bytes.Equal(file.Content, encoded) {
				return errors.New("生成的配置已变化，请重新运行向导")
			}
		}
		info, statErr := os.Stat(file.Path)
		exists := statErr == nil
		if statErr != nil && !os.IsNotExist(statErr) {
			return statErr
		}
		if exists && info.IsDir() {
			return fmt.Errorf("目标必须是文件：%s", file.Path)
		}
		if exists != file.Existing {
			return errors.New("输出文件状态已变化，请重新运行向导")
		}
	}
	if !configCurrent {
		return errors.New("安装计划缺少配置文件")
	}
	if err := validateExistingData(loaded); err != nil {
		return err
	}
	type writtenFile struct {
		path     string
		previous []byte
		mode     os.FileMode
		existed  bool
	}
	var written []writtenFile
	var moved []*movedSecret
	configPath := filepath.Join(plan.Options.Output, "config", "config.json")
	var configPrevious []byte
	configExisted := false
	configTouched := false
	// configRestored 确认磁盘配置已回到预览前状态；无法确认时保留迁移两侧副本。
	configRestored := func() bool {
		if !configTouched {
			return true
		}
		if !configExisted {
			_, err := os.Stat(configPath)
			return os.IsNotExist(err)
		}
		raw, err := os.ReadFile(configPath)
		return err == nil && bytes.Equal(raw, configPrevious)
	}
	restore := func() error {
		if beforeRestore != nil {
			beforeRestore()
		}
		var failures []error
		for index := len(written) - 1; index >= 0; index-- {
			file := written[index]
			if !file.existed {
				if err := os.Remove(file.path); err != nil && !os.IsNotExist(err) {
					failures = append(failures, fmt.Errorf("恢复失败：%s：%w", file.path, err))
				}
				continue
			}
			if err := store.WriteFileAtomic(file.path, file.previous, file.mode, false); err != nil {
				failures = append(failures, fmt.Errorf("恢复失败：%s：%w", file.path, err))
			}
		}
		if !configRestored() {
			failures = append(failures, fmt.Errorf("配置状态无法确认，保留迁移两侧副本，请核对：%s", configPath))
		}
		for index := len(moved) - 1; index >= 0; index-- {
			if err := moved[index].rollback(configRestored()); err != nil {
				failures = append(failures, err)
			}
		}
		return errors.Join(failures...)
	}
	fail := func(cause error) error {
		return errors.Join(cause, restore())
	}
	track := func(path string, previous []byte, mode os.FileMode, existed bool) {
		written = append(written, writtenFile{path: path, previous: previous, mode: mode, existed: existed})
	}
	for _, move := range plan.Moves {
		if err := ctx.Err(); err != nil {
			return fail(err)
		}
		state, moveErr := executeSecretMove(move)
		if state != nil {
			moved = append(moved, state)
		}
		if moveErr != nil {
			return fail(moveErr)
		}
	}
	for _, file := range plan.Files {
		if err := ctx.Err(); err != nil {
			return fail(err)
		}
		// 以实际写入前的状态登记回滚，预览之后出现的文件按已有文件恢复。
		var previous []byte
		mode := os.FileMode(0o600)
		existed := false
		if info, statErr := os.Stat(file.Path); statErr == nil {
			if info.IsDir() {
				return fail(fmt.Errorf("目标必须是文件：%s", file.Path))
			}
			existed = true
			mode = info.Mode().Perm()
			old, readErr := os.ReadFile(file.Path)
			if readErr != nil {
				return fail(readErr)
			}
			previous = old
		} else if !os.IsNotExist(statErr) {
			return fail(statErr)
		}
		if err := os.MkdirAll(filepath.Dir(file.Path), 0o755); err != nil {
			return fail(err)
		}
		if existed && bytes.Equal(previous, file.Content) {
			continue
		}
		if file.Path == configPath {
			configPrevious, configExisted, configTouched = previous, existed, true
		}
		if existed {
			backup := file.Path + ".setup-backup"
			if _, err := os.Stat(backup); os.IsNotExist(err) {
				if err := store.WriteFileAtomic(backup, previous, 0o600, false); err != nil {
					return fail(err)
				}
			} else if err != nil {
				return fail(err)
			}
		}
		if err := store.WriteFileAtomic(file.Path, file.Content, file.Mode, false); err != nil {
			return fail(err)
		}
		track(file.Path, previous, mode, existed)
	}
	if err := os.MkdirAll(filepath.Join(plan.Options.Output, "logs"), 0o755); err != nil {
		return fail(err)
	}
	if plan.Options.Mode == "compose" {
		for _, name := range []string{"client_body_temp", "proxy_temp", "fastcgi_temp", "uwsgi_temp", "scgi_temp"} {
			dir := filepath.Join(plan.Options.Output, name)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return fail(err)
			}
			if err := os.Chmod(dir, 0o777); err != nil && runtime.GOOS != "windows" {
				return fail(err)
			}
		}
	}
	if err := os.MkdirAll(filepath.Join(filepath.Dir(loaded.PermPath), ".operations"), 0o700); err != nil {
		return fail(err)
	}
	if plan.Options.Mode == "compose" {
		for _, dir := range []string{filepath.Dir(loaded.PermPath), filepath.Join(filepath.Dir(loaded.PermPath), ".operations")} {
			if err := os.Chmod(dir, 0o755); err != nil && runtime.GOOS != "windows" {
				return fail(err)
			}
		}
		keysDir := filepath.Dir(loaded.KeysPath)
		if err := os.MkdirAll(keysDir, 0o700); err != nil {
			return fail(err)
		}
		if err := os.Chmod(keysDir, 0o700); err != nil && runtime.GOOS != "windows" {
			return fail(err)
		}
		tokenDir := filepath.Dir(loaded.InternalTokenPath)
		if err := os.MkdirAll(tokenDir, 0o750); err != nil {
			return fail(err)
		}
		if err := os.Chmod(tokenDir, 0o750); err != nil && runtime.GOOS != "windows" {
			return fail(err)
		}
	}
	for _, path := range []string{loaded.PermPath, loaded.TempPath} {
		_, err := os.Stat(path)
		if os.IsNotExist(err) {
			if err := store.WriteFileAtomic(path, []byte(`{"v":1,"d":{}}`), 0o640, true); err != nil {
				return fail(err)
			}
			track(path, nil, 0o640, false)
		} else if err != nil {
			return fail(err)
		} else {
			storage := store.New(path, loaded.Site.TzOffset)
			if path == loaded.TempPath {
				storage = store.NewTemporary(path, loaded.Site.TzOffset)
			}
			if _, err := storage.Read(); err != nil {
				return fail(err)
			}
		}
	}
	tokenPath := loaded.InternalTokenPath
	raw, err := os.ReadFile(tokenPath)
	if err != nil && !os.IsNotExist(err) {
		return fail(err)
	}
	if err != nil || len(bytes.TrimSpace(raw)) == 0 {
		var previous []byte
		mode := os.FileMode(0o640)
		existed := err == nil
		if existed {
			previous = raw
			if info, statErr := os.Stat(tokenPath); statErr == nil {
				mode = info.Mode().Perm()
			}
		}
		token, err := randomHex(32)
		if err != nil {
			return fail(err)
		}
		if err := store.WriteFileAtomic(tokenPath, []byte(token), 0o640, false); err != nil {
			return fail(err)
		}
		track(tokenPath, previous, mode, existed)
	}
	keys := apikey.New(loaded.KeysPath, loaded.Site.TzOffset, loaded.Keys.TTLDays, loaded.Keys.OnetimePoolSize)
	keysPrevious, keysExisted := []byte(nil), false
	if raw, readErr := os.ReadFile(loaded.KeysPath); readErr == nil {
		keysPrevious, keysExisted = raw, true
	} else if !os.IsNotExist(readErr) {
		return fail(readErr)
	}
	if _, err := keys.ReadOnlyStatus(); err != nil {
		return fail(fmt.Errorf("已有密钥文件损坏，未生成替代密钥：%w", err))
	}
	plan.ResidentKey, plan.OnetimeKeys, err = keys.Initialize()
	if err != nil {
		return fail(fmt.Errorf("密钥初始化失败：%w", err))
	}
	if plan.ResidentKey != "" || len(plan.OnetimeKeys) > 0 {
		track(loaded.KeysPath, keysPrevious, 0o600, keysExisted)
	}
	return nil
}

func mergeMissing(target, defaults map[string]any) {
	for key, value := range defaults {
		current, exists := target[key]
		if !exists || current == nil {
			target[key] = value
			continue
		}
		if child, ok := current.(map[string]any); ok {
			if fallback, ok := value.(map[string]any); ok {
				mergeMissing(child, fallback)
			}
		}
	}
}

func setPath(root map[string]any, path string, value any) {
	parts := splitPath(path)
	for _, part := range parts[:len(parts)-1] {
		child, ok := root[part].(map[string]any)
		if !ok {
			child = map[string]any{}
			root[part] = child
		}
		root = child
	}
	root[parts[len(parts)-1]] = value
}

func splitPath(path string) []string {
	var parts []string
	for _, part := range bytes.Split([]byte(path), []byte{'.'}) {
		parts = append(parts, string(part))
	}
	return parts
}

func randomHex(length int) (string, error) {
	raw := make([]byte, length)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", raw), nil
}
