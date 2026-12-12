package setup

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/UeCook/Short_NURL/internal/config"
)

const containerRoot = "/opt/short-nurl"

// composeLayout 从已解析的配置推导容器内路径与目录挂载。
// 数据文件通过所在目录整体挂载，保证同目录临时文件加 rename 的原子写入可用。
type composeLayout struct {
	User          string
	ColdDir       string
	ColdMount     string
	PermFile      string
	TempFile      string
	KeysDir       string
	KeysMount     string
	KeysFile      string
	TokenDir      string
	TokenMount    string
	TokenFile     string
	TokenReadOnly bool
}

func buildComposeLayout(options Options, loaded *config.Config) (*composeLayout, error) {
	user, err := options.composeUser()
	if err != nil {
		return nil, err
	}
	permDir := composeDir(loaded.PermPath, options.Output)
	tempDir := composeDir(loaded.TempPath, options.Output)
	if permDir != tempDir {
		return nil, fmt.Errorf("compose 模式要求 perm_path 与 temp_path 位于同一目录：%s 与 %s", loaded.PermPath, loaded.TempPath)
	}
	keysDir := composeDir(loaded.KeysPath, options.Output)
	tokenDir := composeDir(loaded.InternalTokenPath, options.Output)
	if err := checkKeyIsolation(keysDir, permDir, tokenDir, loaded.KeysPath); err != nil {
		return nil, err
	}
	if err := checkHostSecretIsolation(options, loaded); err != nil {
		return nil, err
	}
	for _, dir := range []string{permDir, keysDir, tokenDir} {
		if dir == containerRoot {
			return nil, fmt.Errorf("compose 模式的数据目录不能是程序根目录 %s", containerRoot)
		}
	}
	layout := &composeLayout{
		User:          user,
		ColdDir:       permDir,
		ColdMount:     composeMountSource(permDir, options.Output),
		PermFile:      path.Base(filepath.ToSlash(loaded.PermPath)),
		TempFile:      path.Base(filepath.ToSlash(loaded.TempPath)),
		KeysDir:       keysDir,
		KeysMount:     composeMountSource(keysDir, options.Output),
		KeysFile:      path.Base(filepath.ToSlash(loaded.KeysPath)),
		TokenDir:      tokenDir,
		TokenMount:    composeMountSource(tokenDir, options.Output),
		TokenFile:     path.Base(filepath.ToSlash(loaded.InternalTokenPath)),
		TokenReadOnly: tokenDir != permDir,
	}
	return layout, nil
}

// checkKeyIsolation 保证 OpenResty 可访问的目录都不包含密钥文件：
// 冷库与令牌目录、静态资源与 Lua 目录、日志和 Nginx 临时目录。
func checkKeyIsolation(keysDir, permDir, tokenDir, keysPath string) error {
	if keysDir == containerRoot {
		return fmt.Errorf("compose 模式要求 keys_path 位于独立目录，避免 OpenResty 读取密钥：%s", keysPath)
	}
	readable := []string{permDir, tokenDir}
	for _, name := range []string{"frontend", "backend/lua", "logs", "client_body_temp", "proxy_temp", "fastcgi_temp", "uwsgi_temp", "scgi_temp"} {
		readable = append(readable, path.Join(containerRoot, name))
	}
	for _, dir := range readable {
		if keysDir == dir || strings.HasPrefix(keysDir+"/", dir+"/") {
			return fmt.Errorf("compose 模式要求 keys_path 位于 OpenResty 不可访问的独立目录：%s", keysPath)
		}
	}
	return nil
}

// checkHostSecretIsolation 按宿主机实际路径检查凭证位置：解析符号链接与目录联接，
// 使用平台的大小写规则比较目录包含关系。内部令牌与 TLS 私钥同样不能位于 OpenResty 可读取的目录。
func checkHostSecretIsolation(options Options, loaded *config.Config) error {
	tokenDir := filepath.Dir(loaded.InternalTokenPath)
	readable := append(hostReadableDirs(options, filepath.Dir(loaded.PermPath)), tokenDir)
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
		secretPath, err := resolveHostPath(secret.path)
		if err != nil {
			return fmt.Errorf("无法解析 %s 的实际路径：%w", secret.label, err)
		}
		for _, dir := range readable {
			if secret.label == "internal_token_path" && filepath.Clean(dir) == filepath.Clean(tokenDir) {
				continue
			}
			publicDir, err := resolveHostDir(dir)
			if err != nil {
				return fmt.Errorf("无法解析目录 %s：%w", dir, err)
			}
			if hostDirContains(publicDir, filepath.Dir(secretPath)) || hostDirContains(publicDir, secretPath) {
				return fmt.Errorf("compose 模式要求 %s 位于 OpenResty 不可访问的独立目录：%s", secret.label, secret.path)
			}
		}
	}
	return nil
}

// resolveHostPath 解析文件路径的实际位置：先解析已存在的祖先目录，
// 文件本身存在时再解析其符号链接，避免文件级链接绕过目录检查。
// 文件本身存在时再解析其符号链接，避免文件级链接绕过目录检查。
func resolveHostPath(path string) (string, error) {
	dir, err := resolveHostDir(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	candidate := filepath.Join(dir, filepath.Base(path))
	resolved, err := filepath.EvalSymlinks(candidate)
	if err == nil {
		return resolved, nil
	}
	if os.IsNotExist(err) {
		return candidate, nil
	}
	return "", err
}

// resolveHostDir 逐段解析已存在的祖先目录中的符号链接，允许目录尚未创建。
func resolveHostDir(dir string) (string, error) {
	dir = filepath.Clean(dir)
	var missing []string
	current := dir
	for {
		resolved, err := filepath.EvalSymlinks(current)
		if err == nil {
			for index := len(missing) - 1; index >= 0; index-- {
				resolved = filepath.Join(resolved, missing[index])
			}
			return resolved, nil
		}
		if !os.IsNotExist(err) {
			return "", err
		}
		parent := filepath.Dir(current)
		if parent == current {
			return "", err
		}
		missing = append(missing, filepath.Base(current))
		current = parent
	}
}

// hostDirContains 判断 parent 是否包含 child（含相同目录），按平台比较大小写。
func hostDirContains(parent, child string) bool {
	relative, err := filepath.Rel(parent, child)
	if err != nil {
		if runtime.GOOS == "windows" {
			parent, child = strings.ToLower(parent), strings.ToLower(child)
		}
		return child == parent || strings.HasPrefix(child, parent+string(filepath.Separator))
	}
	if runtime.GOOS == "windows" {
		relative = strings.ToLower(relative)
	}
	return relative == "." || relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

// hostConfig 返回宿主机视角的配置副本：安装目录内的数据路径改写为相对路径，
// 宿主机初始化与检查使用该副本，避免在 Windows 上解析容器 POSIX 绝对路径。
func hostConfig(options Options, container *config.Config) *config.Config {
	if options.Mode != "compose" {
		return container
	}
	cfg := *container
	toHost := func(containerPath string) string {
		return hostDataPath(options.Output, containerPath)
	}
	cfg.PermPath = toHost(container.PermPath)
	cfg.TempPath = toHost(container.TempPath)
	cfg.KeysPath = toHost(container.KeysPath)
	cfg.InternalTokenPath = toHost(container.InternalTokenPath)
	cfg.Storage.BaseDir = ".."
	for _, item := range []struct {
		containerPath string
		target        *string
	}{
		{container.PermPath, &cfg.Storage.PermPath},
		{container.TempPath, &cfg.Storage.TempPath},
		{container.KeysPath, &cfg.Storage.KeysPath},
		{container.InternalTokenPath, &cfg.Storage.InternalTokenPath},
	} {
		hostPath := toHost(item.containerPath)
		relative, err := filepath.Rel(options.Output, hostPath)
		if err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			*item.target = filepath.ToSlash(relative)
		} else {
			*item.target = hostPath
		}
	}
	return &cfg
}

// hostDataPath 把容器数据路径映射回宿主机路径；非容器路径按原样返回。
func hostDataPath(output, value string) string {
	slashPath := filepath.ToSlash(value)
	if slashPath == containerRoot {
		return output
	}
	if strings.HasPrefix(slashPath, containerRoot+"/") {
		return filepath.Join(output, filepath.FromSlash(strings.TrimPrefix(slashPath, containerRoot+"/")))
	}
	return filepath.FromSlash(slashPath)
}

// containerConfig 返回容器视角的配置副本；宿主机配置保持不变。
func containerConfig(options Options, loaded *config.Config) (*config.Config, error) {
	if options.Mode != "compose" {
		return loaded, nil
	}
	root := map[string]any{}
	for key, value := range map[string]string{
		"perm_path": loaded.PermPath, "temp_path": loaded.TempPath,
		"keys_path": loaded.KeysPath, "internal_token_path": loaded.InternalTokenPath,
	} {
		relative, relErr := filepath.Rel(options.Output, value)
		inside := relErr == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
		if !inside && !strings.HasPrefix(filepath.ToSlash(value), "/") {
			return nil, fmt.Errorf("compose 模式不支持带盘符的数据路径，请在容器宿主机上运行向导：%s=%s", key, value)
		}
		setPath(root, "storage."+key, composeDir(value, options.Output)+"/"+path.Base(filepath.ToSlash(value)))
	}
	setPath(root, "storage.base_dir", containerRoot)
	cfg := config.Default()
	storage := root["storage"].(map[string]any)
	cfg.PermPath = storage["perm_path"].(string)
	cfg.TempPath = storage["temp_path"].(string)
	cfg.KeysPath = storage["keys_path"].(string)
	cfg.InternalTokenPath = storage["internal_token_path"].(string)
	return cfg, nil
}

// composeDir 把宿主机数据目录映射为容器路径；安装目录内的路径映射到程序根目录下。
func composeDir(hostPath, output string) string {
	dir := filepath.Dir(hostPath)
	relative, err := filepath.Rel(output, dir)
	if err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return path.Join(containerRoot, filepath.ToSlash(relative))
	}
	return filepath.ToSlash(dir)
}

func composeMountSource(containerDir, output string) string {
	if containerDir == containerRoot {
		return "../"
	}
	if strings.HasPrefix(containerDir, containerRoot+"/") {
		return "../" + strings.TrimPrefix(containerDir, containerRoot+"/")
	}
	return containerDir
}

// containerConfigPaths 将配置中的存储路径改写为容器内路径。
func containerConfigPaths(root map[string]any, layout *composeLayout) {
	setPath(root, "storage.base_dir", containerRoot)
	setPath(root, "storage.perm_path", layout.ColdDir+"/"+layout.PermFile)
	setPath(root, "storage.temp_path", layout.ColdDir+"/"+layout.TempFile)
	setPath(root, "storage.keys_path", layout.KeysDir+"/"+layout.KeysFile)
	setPath(root, "storage.internal_token_path", layout.TokenDir+"/"+layout.TokenFile)
}
