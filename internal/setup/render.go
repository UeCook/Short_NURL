package setup

import (
	"embed"
	"encoding/json"
	"net"
	"path/filepath"
	"runtime"
	"strings"
	"text/template"

	"github.com/UeCook/Short_NURL/internal/config"
)

//go:embed templates
var templates embed.FS

type nginxOptions struct {
	Options
	Root           string
	Hostname       string
	GoHost         string
	PermPath       string
	TempPath       string
	TokenPath      string
	TzOffset       string
	LuaRoot        string
	InternalListen string
	SymlinkGuard   bool
}

func renderNginx(options Options, loaded *config.Config) ([]byte, error) {
	containerLoaded, err := containerConfig(options, loaded)
	if err != nil {
		return nil, err
	}
	loaded = containerLoaded
	values := nginxOptions{
		Options: options, Root: options.Output, Hostname: options.hostname(),
		PermPath: loaded.PermPath, TempPath: loaded.TempPath, TokenPath: loaded.InternalTokenPath,
		TzOffset: loaded.Site.TzOffset, LuaRoot: options.Output,
		InternalListen: "127.0.0.1:18500",
	}
	if options.Mode == "compose" {
		values.Root = "/opt/short-nurl"
		values.LuaRoot = "/opt/short-nurl"
		values.InternalListen = "18500"
		_, port, err := net.SplitHostPort(loaded.Server.Listen)
		if err != nil {
			return nil, err
		}
		values.GoHost = "nurl-server:" + port
		if options.TLS == "certificate" {
			values.Certificate = "/opt/short-nurl/deploy/tls.crt"
			values.PrivateKey = "/opt/short-nurl/deploy/tls.key"
		}
		values.SymlinkGuard = true
	} else {
		values.Root = filepath.ToSlash(options.Output)
		values.GoHost = loaded.Server.Listen
		values.SymlinkGuard = runtime.GOOS != "windows"
	}
	functions := template.FuncMap{
		"luaPath":   func(path string) string { return luaString(filepath.ToSlash(path)) },
		"nginxPath": func(path string) string { return nginxString(filepath.ToSlash(path)) },
	}
	tmpl, err := template.New("managed.conf.tmpl").Funcs(functions).ParseFS(templates, "templates/managed.conf.tmpl")
	if err != nil {
		return nil, err
	}
	var output strings.Builder
	if err := tmpl.Execute(&output, values); err != nil {
		return nil, err
	}
	return []byte(output.String()), nil
}

func renderCompose(options Options, loaded *config.Config) ([]byte, error) {
	layout, err := buildComposeLayout(options, loaded)
	if err != nil {
		return nil, err
	}
	values := struct {
		Options
		*composeLayout
		Certificate string
		PrivateKey  string
	}{Options: options, composeLayout: layout,
		Certificate: filepath.ToSlash(options.Certificate), PrivateKey: filepath.ToSlash(options.PrivateKey)}
	tmpl, err := template.New("compose.yaml.tmpl").Funcs(template.FuncMap{"yaml": yamlString}).ParseFS(templates, "templates/compose.yaml.tmpl")
	if err != nil {
		return nil, err
	}
	var output strings.Builder
	if err := tmpl.Execute(&output, values); err != nil {
		return nil, err
	}
	return []byte(output.String()), nil
}

func yamlString(value string) string {
	encoded, _ := json.Marshal(strings.ReplaceAll(value, "$", "$$"))
	return string(encoded)
}

func luaString(value string) string {
	encoded, _ := json.Marshal(value)
	return string(encoded[1 : len(encoded)-1])
}

func nginxString(value string) string {
	return strings.NewReplacer("\\", "\\\\", "\"", "\\\"", "$", "\\$", ";", "\\;").Replace(value)
}
