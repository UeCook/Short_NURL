# 安装向导使用说明

`nurl setup` 提供两种部署方式：

- `compose`：生成 Docker Compose 配置，由容器运行 Go 服务和 OpenResty。
- `native`：为本机已有的 OpenResty 生成配置，Go 服务在本机运行。

向导按检测环境、读取已有配置、填写参数、校验、预览、确认写入、初始化、检查的顺序执行。重复运行保留已有业务数据、管理密钥和内部令牌；配置文件内容变化时写入 `.setup-backup` 备份，首次备份在后续更新中保留。

Compose 方式的全部初始化在宿主机向导中完成：向导生成 `config/config.json`、`deploy/short-nurl.conf`、`deploy/mime.types`、`deploy/Dockerfile`、`deploy/compose.yaml` 和 `deploy/.env`，并创建数据文件、管理密钥和内部令牌。容器启动时只运行 Go 服务和 OpenResty，OpenResty 等待 Go 服务健康检查通过后启动。

Compose 构建上下文是安装目录，需要完整源码（`go.mod`、`cmd/`、`internal/`、`frontend/`、`backend/lua/`、`index.html`）。请在源码根目录运行向导并把安装目录设为源码根目录；运行包不含 Go 源码，只支持 `native` 方式。

两个容器以宿主机当前用户（`UID:GID`）运行，可用 `--compose-user UID:GID` 指定其他身份；Windows 无法读取 POSIX 身份，compose 方式必须显式提供该参数（交互模式会询问），并保证身份与数据目录属主一致。数据文件按所在目录整体绑定挂载，原子写入的同目录临时文件与重命名在容器内可用；`perm_path` 与 `temp_path` 必须位于同一目录。密钥文件默认放在独立目录 `backend/keys/keys.json`，内部令牌默认放在 `backend/internal/internal_token`，两者只挂载给 Go 服务，OpenResty 只读取冷库数据、锁目录和内部令牌文件。已有安装的密钥或令牌位于 OpenResty 可读取的目录（冷库目录、静态资源、Lua、日志、Nginx 临时目录或令牌挂载目录）时，向导在预览中列出迁移清单，确认后把文件移动到上述独立目录并更新配置，内容保持不变；旧 `.bak` 备份随主文件一起迁移，保存为独立目录中的 `<文件名>.pre-setup.bak`。迁移按宿主机实际路径判断，解析目录与文件的符号链接；凭证文件本身是符号链接时向导停止并提示手动处理。TLS 私钥必须位于 OpenResty 不可访问的目录。配置文件保存容器内的绝对数据路径；向导在宿主机执行初始化、检查和重复安装时自动把这些路径映射回安装目录，两侧无需手工改配置。

`native` 方式下 Go 服务监听 `127.0.0.1:18080`，OpenResty 监听所填公开端口并反向代理到该地址；本机端口冲突时可修改 `server.listen` 并同步更新 Nginx 配置中的 `proxy_pass`。站点配置直接提供 `frontend/` 目录中的文件，密钥文件、内部令牌和 TLS 私钥必须位于该目录之外，向导在生成计划前按实际路径校验并拒绝违规配置。Linux 与 compose 部署的站点配置启用 `disable_symlinks on from=$document_root`，静态路径中的任何符号链接都会被拒绝，公开目录中的独立链接无法读取私有凭证。标准 Windows 构建的 Nginx 不支持该指令，Windows 原生部署改为在向导中拒绝凭证路径上的符号链接与目录联接，并拒绝公开静态目录内出现任何符号链接或目录联接。

Compose 方式为 `abuse.trusted_proxies` 加入 Docker 常用的私有网段，Go 服务才会接受 OpenResty 转发的 `X-Real-IP`。如果 Docker 使用了其他网段，请按实际网络调整该列表。

Compose 部署的管理命令（`nurl -svc`、`nurl -full`、`nurl -itk`、`nurl-server -check-runtime` 等）在容器内执行，例如 `docker compose -f deploy/compose.yaml exec nurl-server nurl -svc`；镜像同时包含 `nurl` 与 `nurl-server`。宿主机上这些命令按配置文件中的容器路径无法定位数据文件。向导的安装检查在宿主机执行，不受此限制。

`certificate` 方式下，向导把证书和私钥只读挂载到容器固定路径，Nginx 同时监听公开 HTTP 端口和 443 TLS 端口；公开端口不能设为 443。

## 交互安装

在源码或运行包根目录执行：

```powershell
go run ./cmd/nurl setup
```

运行包使用对应的可执行文件：

```powershell
.\bin\nurl.exe setup
```

依次填写部署方式、站点地址、安装目录、公开端口和 TLS 方式。`certificate` 方式需要提供证书和私钥文件；`proxy` 方式由现有反向代理终止 HTTPS。预览确认后才会写入文件。

## 非交互安装

Compose 示例：

```powershell
go run ./cmd/nurl setup --non-interactive --yes --mode compose --domain https://short.example.com --output . --port 18080 --compose-user 1000:1000
docker compose -f deploy/compose.yaml --env-file deploy/.env up --build -d
```

Linux/macOS 可省略 `--compose-user`，默认使用当前用户；Windows 必须提供与数据目录属主一致的 `UID:GID`。

本机 OpenResty 示例：

```powershell
go run ./cmd/nurl setup --non-interactive --yes --mode native --domain https://short.example.com --output D:\short-nurl --port 8080 --openresty C:\openresty\openresty.exe
go run ./cmd/nurl-server -config D:\short-nurl\config\config.json
```

启动 OpenResty：

```powershell
C:\openresty\openresty.exe -p D:\short-nurl -t -c D:\short-nurl\deploy\short-nurl.conf
C:\openresty\openresty.exe -p D:\short-nurl -c D:\short-nurl\deploy\short-nurl.conf
```

## 参数

| 参数 | 说明 |
| --- | --- |
| `--mode` | `compose` 或 `native` |
| `--domain` | 完整 HTTP(S) 站点地址 |
| `--output` | 安装目录，默认当前目录 |
| `--port` | 对外 HTTP 端口，1 到 65535 |
| `--tls` | `proxy` 或 `certificate` |
| `--certificate`、`--private-key` | `certificate` 方式的证书和私钥文件 |
| `--openresty` | 本机 OpenResty 可执行文件 |
| `--compose-user` | Compose 容器运行身份 `UID:GID`，默认宿主机当前用户；Windows 必填 |
| `--non-interactive` | 只使用命令行参数 |
| `--yes` | 确认执行预览中的安装操作 |

## 检查与数据

安装检查验证配置、数据文件、密钥文件和内部令牌。本机模式检测到 OpenResty 时同时执行配置语法检查。服务启动后运行：

```powershell
go run ./cmd/nurl-server -config D:\short-nurl\config\config.json -check-runtime
```

该命令还会检查内部 Lua 服务是否可访问。首次安装输出的新密钥只显示一次，请自行保存。已有密钥文件损坏时向导会报错并停止，不会生成替代密钥。

## 升级

升级前停止旧版本的 Go 服务和 OpenResty 进程，再替换程序并重新运行向导。新旧版本的短码操作锁使用不同的锁槽编号，两个版本的进程同时运行会失去互斥保护。

v3.1.7 及更早版本的 `keys.json` 只保存密钥摘要，无法恢复明文。升级到本版本后旧密钥不能继续认证：请备份并移除旧 `keys.json`，重新运行向导生成新密钥，并更新所有使用旧密钥的客户端。向导保留已有短链数据和内部令牌。

## 验证记录

本工作区已通过 `go test ./...`、`go vet ./...` 以及前端 Node 测试。安装向导覆盖配置生成、取消、重复运行、未知字段保留、损坏数据拒绝、备份保留和检查逻辑。

创建性能对比在本机 Windows 环境执行：4,000 条存量记录、128 个自动短码创建请求、8 个并发请求。单请求事务总耗时 7.52 秒，批量提交总耗时 1.48 秒。重复 URL 创建基准为每次约 11.9 毫秒、148,791 字节、2,705 次分配（200 次运行，Intel Core Ultra 7 255HX）。这些数字只描述本次测试环境。

当前环境未运行 Docker daemon，也未安装 OpenResty，容器启动、本机 OpenResty 运行和 Lua 真机测试未执行。Windows 环境缺少 C 编译器，Go 竞争检测未执行。
