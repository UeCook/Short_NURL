package setup

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/UeCook/Short_NURL/internal/config"
)

type CheckResult struct {
	Name, Message string
	OK            bool
}

func Check(ctx context.Context, options Options) ([]CheckResult, error) {
	var results []CheckResult
	add := func(name string, err error) {
		if err != nil {
			results = append(results, CheckResult{name, err.Error(), false})
		} else {
			results = append(results, CheckResult{name, "通过", true})
		}
	}
	cfg, err := loadSetupConfig(options)
	add("配置文件", err)
	if err != nil {
		return results, nil
	}
	return checkLoaded(ctx, options, cfg, results, add), nil
}

// loadSetupConfig 加载安装配置并返回宿主机视角的数据路径。
func loadSetupConfig(options Options) (*config.Config, error) {
	configPath := filepath.Join(options.Output, "config", "config.json")
	raw, err := os.ReadFile(configPath)
	if err != nil {
		return nil, err
	}
	stripped, err := config.StripJSONC(raw)
	if err != nil {
		return nil, err
	}
	cfg := config.Default()
	if err := config.UnmarshalWithDefaults(stripped, cfg); err != nil {
		return nil, err
	}
	cfg.PermPath = hostDataPath(options.Output, cfg.Storage.PermPath)
	cfg.TempPath = hostDataPath(options.Output, cfg.Storage.TempPath)
	cfg.KeysPath = hostDataPath(options.Output, cfg.Storage.KeysPath)
	cfg.InternalTokenPath = hostDataPath(options.Output, cfg.Storage.InternalTokenPath)
	cfg = hostConfig(options, cfg)
	cfg.ConfigPath = configPath
	cfg.ConfigDir = filepath.Dir(configPath)
	cfg.ResolveForSetup()
	return cfg, nil
}

// CheckConfig 使用已加载的配置执行安装检查，路径与运行服务一致。
func CheckConfig(ctx context.Context, options Options, cfg *config.Config) []CheckResult {
	var results []CheckResult
	add := func(name string, err error) {
		if err != nil {
			results = append(results, CheckResult{name, err.Error(), false})
		} else {
			results = append(results, CheckResult{name, "通过", true})
		}
	}
	return checkLoaded(ctx, options, cfg, results, add)
}

func checkLoaded(ctx context.Context, options Options, cfg *config.Config, results []CheckResult, add func(string, error)) []CheckResult {
	for _, path := range []string{cfg.PermPath, cfg.TempPath, cfg.KeysPath, cfg.InternalTokenPath} {
		var access error
		if info, err := os.Stat(path); err != nil || info.IsDir() {
			access = fmt.Errorf("文件缺失或不是普通文件：%s", path)
		} else if !config.CheckFileAccess(path) {
			access = fmt.Errorf("无法读写：%s", path)
		}
		add(filepath.Base(path), access)
	}
	token, err := os.ReadFile(cfg.InternalTokenPath)
	if err == nil && len(bytes.TrimSpace(token)) == 0 {
		err = fmt.Errorf("内部令牌为空")
	}
	add("内部令牌内容", err)
	raw, err := os.ReadFile(filepath.Join(options.Output, "deploy", "short-nurl.conf"))
	if err == nil && !bytes.Contains(raw, []byte("shorturl.internal")) {
		err = fmt.Errorf("缺少内部接口配置")
	}
	add("OpenResty 配置", err)
	if options.Mode == "native" && options.OpenResty != "" {
		if _, lookErr := exec.LookPath(options.OpenResty); lookErr == nil {
			add("OpenResty 配置语法", checkOpenRestySyntax(ctx, options))
		} else {
			results = append(results, CheckResult{Name: "OpenResty 配置语法", Message: "未检测到 OpenResty，启动前请运行 openresty -t", OK: true})
		}
	}
	return results
}

func checkOpenRestySyntax(ctx context.Context, options Options) error {
	executable := options.OpenResty
	if executable == "" {
		executable = "openresty"
	}
	path, err := exec.LookPath(executable)
	if err != nil {
		return fmt.Errorf("找不到 OpenResty：%w", err)
	}
	command := exec.CommandContext(ctx, path, "-p", options.Output, "-t", "-c", filepath.Join(options.Output, "deploy", "short-nurl.conf"))
	output, err := command.CombinedOutput()
	if err != nil {
		return fmt.Errorf("配置检查失败：%s", bytes.TrimSpace(output))
	}
	return nil
}

func PrintChecks(results []CheckResult, output io.Writer) bool {
	ok := true
	for _, result := range results {
		mark := "通过"
		if !result.OK {
			mark = "失败"
			ok = false
		}
		fmt.Fprintf(output, "[%s] %s：%s\n", mark, result.Name, result.Message)
	}
	return ok
}
