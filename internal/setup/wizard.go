package setup

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
)

func Run(ctx context.Context, args []string, input io.Reader, output io.Writer) error {
	options, err := parseOptions(args, output)
	if err != nil {
		return err
	}
	reader := bufio.NewReader(input)
	if !options.NonInteractive {
		options, err = collectOptions(options, reader, output)
		if err != nil {
			return err
		}
	}
	plan, err := BuildPlan(options)
	if err != nil {
		return err
	}
	fmt.Fprintf(output, "部署方式：%s\n站点地址：%s\n安装目录：%s\n公开端口：%d\nTLS：%s\n", options.Mode, options.Domain, options.Output, options.Port, options.TLS)
	for _, file := range plan.Files {
		action := "创建"
		if file.Existing {
			action = "更新并备份"
			if old, err := os.ReadFile(file.Path); err == nil && bytes.Equal(old, file.Content) {
				action = "保持不变"
			}
		}
		fmt.Fprintf(output, "%s：%s\n", action, file.Path)
	}
	for _, move := range plan.Moves {
		fmt.Fprintf(output, "迁移凭证：%s → %s\n", move.Source, move.Target)
	}
	fmt.Fprintln(output, "已有业务数据、管理密钥和内部令牌的内容保持不变。")
	if !options.Confirmed {
		fmt.Fprint(output, "确认执行？[y/N] ")
		answer, readErr := reader.ReadString('\n')
		if readErr != nil && !(errors.Is(readErr, io.EOF) && answer != "") {
			return errors.New("没有可用的确认输入")
		}
		if strings.ToLower(strings.TrimSpace(answer)) != "y" && strings.ToLower(strings.TrimSpace(answer)) != "yes" {
			return errors.New("安装已取消，未修改文件")
		}
	}
	if err := plan.Apply(ctx); err != nil {
		return err
	}
	if plan.ResidentKey != "" {
		fmt.Fprintf(output, "新管理密钥：%s\n请妥善保存，重复安装不会再次显示。\n", plan.ResidentKey)
	}
	for _, key := range plan.OnetimeKeys {
		fmt.Fprintf(output, "新一次性密钥：%s\n", key)
	}
	results, err := Check(ctx, options)
	if err != nil {
		return err
	}
	if !PrintChecks(results, output) {
		return errors.New("安装检查未通过")
	}
	if options.Mode == "compose" {
		fmt.Fprintf(output, "启动：docker compose -f %q up --build -d\n", plan.ComposePath)
	} else {
		fmt.Fprintf(output, "检查配置：%s -p %q -t -c %q\n", options.OpenResty, options.Output, plan.NginxPath)
		fmt.Fprintf(output, "启动管理：nurl-server -config %q\n", filepathConfig(options.Output))
	}
	fmt.Fprintln(output, "运行检查：nurl-server -check-runtime")
	return nil
}

func collectOptions(options Options, reader *bufio.Reader, output io.Writer) (Options, error) {
	ask := func(label, fallback string) (string, error) {
		fmt.Fprintf(output, "%s [%s]：", label, fallback)
		value, err := reader.ReadString('\n')
		if err != nil && !(errors.Is(err, io.EOF) && value != "") {
			return "", errors.New("没有可用的交互输入，请使用 --non-interactive 和命令行参数")
		}
		value = strings.TrimSpace(value)
		if value == "" {
			return fallback, nil
		}
		return value, nil
	}
	var err error
	if options.Mode, err = ask("部署方式 compose/native", options.Mode); err != nil {
		return options, err
	}
	if options.Domain, err = ask("站点地址", options.Domain); err != nil {
		return options, err
	}
	if options.Output, err = ask("安装目录", options.Output); err != nil {
		return options, err
	}
	port, err := ask("公开端口", strconv.Itoa(options.Port))
	if err != nil {
		return options, err
	}
	if options.Port, err = strconv.Atoi(port); err != nil {
		return options, errors.New("端口必须为整数")
	}
	if options.TLS, err = ask("TLS proxy/certificate", options.TLS); err != nil {
		return options, err
	}
	if options.TLS == "certificate" {
		if options.Certificate, err = ask("证书文件", options.Certificate); err != nil {
			return options, err
		}
		if options.PrivateKey, err = ask("私钥文件", options.PrivateKey); err != nil {
			return options, err
		}
	}
	if options.Mode == "native" {
		if options.OpenResty, err = ask("OpenResty 可执行文件", options.OpenResty); err != nil {
			return options, err
		}
		command, err := exec.LookPath(options.OpenResty)
		if err != nil {
			return options, fmt.Errorf("找不到 OpenResty：%w；安装后可再次运行向导", err)
		}
		options.OpenResty = command
	}
	if options.Mode == "compose" && runtime.GOOS == "windows" && options.ComposeUser == "" {
		if options.ComposeUser, err = ask("容器运行身份 UID:GID（与数据目录属主一致）", ""); err != nil {
			return options, err
		}
	}
	if err := options.normalize(); err != nil {
		return options, err
	}
	return options, nil
}

func filepathConfig(root string) string {
	return root + string(filepathSeparator()) + "config" + string(filepathSeparator()) + "config.json"
}
