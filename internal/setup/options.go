package setup

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

type Options struct {
	Mode           string
	Domain         string
	Output         string
	Port           int
	TLS            string
	Certificate    string
	PrivateKey     string
	OpenResty      string
	NonInteractive bool
	Confirmed      bool
	// ComposeUser 为容器运行身份（"UID:GID"）；Linux/macOS 默认宿主机当前用户，
	// Windows 无法读取 POSIX 身份，必须显式指定。
	ComposeUser string
}

func DefaultOptions() Options {
	return Options{Mode: "compose", Port: 8080, TLS: "proxy", OpenResty: "openresty"}
}

func parseOptions(args []string, output io.Writer) (Options, error) {
	options := DefaultOptions()
	flags := flag.NewFlagSet("setup", flag.ContinueOnError)
	flags.SetOutput(output)
	flags.StringVar(&options.Mode, "mode", options.Mode, "compose 或 native")
	flags.StringVar(&options.Domain, "domain", "", "完整站点地址，例如 https://short.example.com")
	flags.StringVar(&options.Output, "output", ".", "安装目录")
	flags.IntVar(&options.Port, "port", options.Port, "公开 HTTP 端口")
	flags.StringVar(&options.TLS, "tls", options.TLS, "proxy 或 certificate")
	flags.StringVar(&options.Certificate, "certificate", "", "TLS 证书文件")
	flags.StringVar(&options.PrivateKey, "private-key", "", "TLS 私钥文件")
	flags.StringVar(&options.OpenResty, "openresty", options.OpenResty, "本机 OpenResty 可执行文件")
	flags.StringVar(&options.ComposeUser, "compose-user", "", "Compose 容器运行身份 UID:GID，默认宿主机当前用户")
	flags.BoolVar(&options.NonInteractive, "non-interactive", false, "只使用参数")
	flags.BoolVar(&options.Confirmed, "yes", false, "确认预览中的安装操作")
	if err := flags.Parse(args); err != nil {
		return options, err
	}
	if flags.NArg() != 0 {
		return options, fmt.Errorf("未知参数：%s", strings.Join(flags.Args(), " "))
	}
	if options.Domain != "" {
		if err := options.normalize(); err != nil {
			return options, err
		}
	}
	return options, nil
}

func (options *Options) normalize() error {
	if options.Mode != "compose" && options.Mode != "native" {
		return errors.New("部署方式必须为 compose 或 native")
	}
	if options.Port < 1 || options.Port > 65535 {
		return errors.New("端口必须介于 1 和 65535")
	}
	if options.TLS != "proxy" && options.TLS != "certificate" {
		return errors.New("TLS 方式必须为 proxy 或 certificate")
	}
	parsed, err := url.Parse(options.Domain)
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" ||
		parsed.Path != "" && parsed.Path != "/" || parsed.Scheme != "https" && parsed.Scheme != "http" {
		return errors.New("站点地址必须为不包含用户信息、查询或片段的 HTTP(S) 地址")
	}
	options.Domain = strings.TrimRight(options.Domain, "/")
	options.Output, err = filepath.Abs(options.Output)
	if err != nil {
		return err
	}
	if options.TLS == "certificate" {
		if options.Certificate == "" || options.PrivateKey == "" {
			return errors.New("certificate 模式需要证书和私钥文件")
		}
		options.Certificate, err = filepath.Abs(options.Certificate)
		if err != nil {
			return err
		}
		options.PrivateKey, err = filepath.Abs(options.PrivateKey)
		if err != nil {
			return err
		}
		if options.Port == 443 {
			return errors.New("certificate 模式的公开端口不能占用 TLS 端口 443")
		}
	}
	if options.ComposeUser != "" {
		parts := strings.Split(options.ComposeUser, ":")
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			return errors.New("compose-user 必须为 UID:GID")
		}
		for _, part := range parts {
			for _, character := range part {
				if character < '0' || character > '9' {
					return errors.New("compose-user 必须为数字 UID:GID")
				}
			}
		}
	}
	return nil
}

func (options Options) hostname() string {
	parsed, _ := url.Parse(options.Domain)
	return parsed.Hostname()
}

// composeUser 返回容器运行身份；默认使用宿主机当前用户，绑定挂载权限一致。
func (options Options) composeUser() (string, error) {
	if options.ComposeUser != "" {
		return options.ComposeUser, nil
	}
	if runtime.GOOS == "windows" {
		return "", errors.New("Windows 上运行 compose 模式需要用 --compose-user 指定容器身份 UID:GID，并与数据目录的属主一致")
	}
	return fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()), nil
}
