package config

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// 检查实际文件身份，避免 Key、令牌或冷库写入覆盖其他数据或配置。
// 不创建文件；尚不存在的文件也会解析其已存在父目录中的符号链接。
func (c *Config) validateStoragePaths() error {
	paths := []struct {
		name, path string
	}{
		{"storage.perm_path", c.PermPath},
		{"storage.temp_path", c.TempPath},
		{"storage.keys_path", c.KeysPath},
		{"storage.internal_token_path", c.InternalTokenPath},
		{"配置文件", c.ConfigPath},
	}
	type identity struct {
		name, path string
		info       os.FileInfo
	}
	var seen []identity
	for _, item := range paths {
		if strings.TrimSpace(item.path) == "" {
			return fmt.Errorf("%s 不能为空", item.name)
		}
		canonical, err := canonicalPath(item.path)
		if err != nil {
			return fmt.Errorf("%s 无法解析: %w", item.name, err)
		}
		info, err := os.Stat(canonical)
		if err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("%s 无法访问: %w", item.name, err)
		}
		if info != nil && info.IsDir() {
			return fmt.Errorf("%s 必须指向文件", item.name)
		}
		for _, previous := range seen {
			samePath := canonical == previous.path
			if runtime.GOOS == "windows" {
				samePath = strings.EqualFold(canonical, previous.path)
			}
			if samePath || (info != nil && previous.info != nil && os.SameFile(info, previous.info)) {
				return fmt.Errorf("存储路径冲突: %s 与 %s 指向同一文件", item.name, previous.name)
			}
		}
		seen = append(seen, identity{item.name, canonical, info})
	}
	return nil
}

func canonicalPath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	current := abs
	var suffix []string
	for {
		resolved, err := filepath.EvalSymlinks(current)
		if err == nil {
			for i := len(suffix) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, suffix[i])
			}
			return filepath.Clean(resolved), nil
		}
		if !os.IsNotExist(err) {
			return "", err
		}
		parent := filepath.Dir(current)
		if parent == current {
			return "", err
		}
		suffix = append(suffix, filepath.Base(current))
		current = parent
	}
}
