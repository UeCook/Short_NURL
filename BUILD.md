# Short_NURL v3.1.7 编译与打包

以下命令均从源码根目录（`go.mod` 所在目录）执行。编译 `nurl-server`、`nurl` 和 `nurl-key` 需要 Go 1.24 或更高版本，项目只使用 Go 标准库。完整服务的 OpenResty 或 Nginx + Lua 配置见 [部署说明](README.md)。

## 编译当前平台

### Windows（PowerShell）

```powershell
$env:CGO_ENABLED = '0'
go build -trimpath -buildvcs=false -ldflags '-s -w -X main.version=3.1.7_GitHub' -o .\bin\ ./cmd/nurl-server ./cmd/nurl ./cmd/nurl-key
```

### Linux / macOS（Bash 或 POSIX shell）

```sh
CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags '-s -w -X main.version=3.1.7_GitHub' -o ./bin/ ./cmd/nurl-server ./cmd/nurl ./cmd/nurl-key
```

三个程序均输出到 `bin/`，Windows 文件带 `.exe` 后缀。手动交叉编译可设置 `GOOS` 和 `GOARCH`。例如，在 Bash 中编译 Linux ARMv7 并输出到单独目录。

```sh
GOOS=linux GOARCH=arm GOARM=7 CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags '-s -w -X main.version=3.1.7_GitHub' -o ./bin/linux-armv7/ ./cmd/nurl-server ./cmd/nurl ./cmd/nurl-key
```

## 生成发布包

使用 PowerShell 7.4 或更高版本运行 `build.ps1`。只选择 Windows 目标时，准备好 Go 即可。只要选择一个 Linux 目标，脚本就会为该目标生成 `tar.gz`、`deb` 和 `rpm`，需要 nFPM 以及写入 Linux 安装包元数据的公开维护者姓名和邮箱。

可使用 nFPM 预编译程序，或用 Go 1.26.4 或更高版本从源码安装 nFPM v2.48.0。[nFPM 发布页](https://github.com/goreleaser/nfpm/releases/tag/v2.48.0)

```powershell
go install github.com/goreleaser/nfpm/v2/cmd/nfpm@v2.48.0
```

替换示例中的维护者信息后运行完整打包。若 nFPM 未加入 `PATH`，在命令末尾加上 `-NfpmPath 'C:\Tools\nfpm.exe'`，并换成实际路径。

```powershell
.\build.ps1 -Maintainer 'Your Name <email@example.com>'
```

只打包 Windows，或选择特定目标时，使用 `-Target`。

```powershell
.\build.ps1 -Target windows-386,windows-amd64,windows-arm64 -OutputDir '..\Short_NURL_v3.1.7-windows'
.\build.ps1 -Target windows-amd64,linux-amd64 -OutputDir '..\Short_NURL_v3.1.7-selected' -Maintainer 'Your Name <email@example.com>'
```

默认版本为 `3.1.7_GitHub`，默认输出到源码目录旁的 `Short_NURL_v3.1.7-release`。可用 `-Version` 指定版本，`deb` 和 `rpm` 的包内版本会去掉末尾的 `_GitHub`。输出目录必须位于源码目录之外。脚本遇到同名展开目录或归档会停止，重跑时用 `-OutputDir` 指定新目录。

| 发布目标 | Go 架构设置 | 发布格式 | deb 架构 | rpm 架构 |
| --- | --- | --- | --- | --- |
| `windows-386` | `GOARCH=386`、`GO386=sse2` | ZIP | — | — |
| `windows-amd64` | `GOARCH=amd64`、`GOAMD64=v1` | ZIP | — | — |
| `windows-arm64` | `GOARCH=arm64`、`GOARM64=v8.0` | ZIP | — | — |
| `linux-386` | `GOARCH=386`、`GO386=sse2` | tar.gz、deb、rpm | `i386` | `i386` |
| `linux-amd64` | `GOARCH=amd64`、`GOAMD64=v1` | tar.gz、deb、rpm | `amd64` | `x86_64` |
| `linux-armv7` | `GOARCH=arm`、`GOARM=7` | tar.gz、deb、rpm | `armhf` | `armv7hl` |
| `linux-arm64` | `GOARCH=arm64`、`GOARM64=v8.0` | tar.gz、deb、rpm | `arm64` | `aarch64` |

所有目标均以 `CGO_ENABLED=0` 编译。完整发布生成 15 个运行包、1 个源码 ZIP 和 `SHA256SUMS.txt`。部分打包也生成源码 ZIP，校验清单按所选目标命名，例如 `SHA256SUMS-windows-amd64_linux-amd64.txt`。脚本保留各目标及源码包的展开目录。

运行包包含 `bin/` 下的三个程序、默认配置、前端、Lua 后端、部署说明和许可证。运行包和源码包均包含空的 `backend/data/` 目录，源码 ZIP 按 `build.ps1` 中列出的路径收集文件。打包会复制源码树中的 `config/`，发布前请使用默认配置。

Linux 运行包将目录和程序的权限设为 `0755`，其余文件设为 `0644`。`deb` 和 `rpm` 安装到 `/opt/short-nurl`，并将 `config/config.json` 标为配置文件以便升级时保留修改。安装后需手动配置和初始化服务。[Linux 安装与升级说明](deploy/linux/README.md)

## 验证源码

```sh
go test ./...
go vet ./...
node --test tests/frontend/auth-warnings.test.cjs tests/frontend/clipboard.test.cjs tests/frontend/actions.test.cjs
```

前端测试需要 Node.js。验证 Lua 改动时，可另跑 LuaJIT 单测和 OpenResty 集成测试。下面是 Bash 示例，请替换为实际的可执行文件绝对路径。

```sh
LUA_BIN=/path/to/luajit node --test tests/lua/lua.test.cjs
OPENRESTY_BIN=/path/to/nginx node --test tests/interop/openresty.test.cjs
```

在 PowerShell 中先用 `$env:LUA_BIN` 或 `$env:OPENRESTY_BIN` 设置路径，再运行相应的 `node --test` 命令。未设置对应变量时，测试会显示跳过。LuaJIT 需要 `cjson.safe`，可通过 `LUA_CPATH` 补充模块搜索路径，例如 Linux 上的 `/path/to/openresty/lualib/?.so;;`。手工模式测试需要 OpenResty 或 LuaJIT 能访问支持 SHA3-256 和 SM3 的 OpenSSL `libcrypto`（1.1.1 或更高版本）。OpenResty 集成测试使用临时目录和本机随机端口，涉及 Linux `flock` 的用例在 Linux 上运行。

## 核对版本与校验值

在源码根目录或已解压的运行包根目录检查三个程序的版本。默认输出均应包含 `3.1.7_GitHub`。

```sh
./bin/nurl-server -version
./bin/nurl -v
./bin/nurl-key -v
```

```powershell
.\bin\nurl-server.exe -version
.\bin\nurl.exe -v
.\bin\nurl-key.exe -v
```

在含归档文件及校验清单的发布目录中执行下列命令。若只打包了部分目标，将 `SHA256SUMS.txt` 换成对应的清单文件名。

```sh
sha256sum -c SHA256SUMS.txt
```

```powershell
foreach ($line in Get-Content -LiteralPath 'SHA256SUMS.txt' -ErrorAction Stop) {
    $expected, $file = $line -split '  ', 2
    $actual = (Get-FileHash -LiteralPath $file -Algorithm SHA256 -ErrorAction Stop).Hash
    if ($actual -ine $expected) { throw "SHA-256 校验失败：$file" }
    Write-Output "$file OK"
}
```

脚本生成的 `deb` 和 `rpm` 默认未签署 GPG 签名。配置和数据在运行时读取，首次部署按 [获取与部署](README.md#获取与部署) 设置域名并初始化。
