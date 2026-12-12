# Linux 运行包与安装包

每个 Linux 架构均提供 tar.gz、deb、rpm 三种格式，内含相同的三个 Go 程序、默认配置、前端、Lua 后端、部署示例和许可证。完整网页服务仍需另行配置 OpenResty；Go 程序本身不依赖 Go 运行环境或系统 C 库。

| 发布目标 | 适用 CPU | deb 架构 | rpm 架构 |
| --- | --- | --- | --- |
| linux-386 | 32 位 x86，支持 SSE2 | i386 | i386 |
| linux-amd64 | 64 位 x86 | amd64 | x86_64 |
| linux-armv7 | ARMv7，支持硬浮点 | armhf | armv7hl |
| linux-arm64 | ARMv8 / AArch64 | arm64 | aarch64 |

## 选择安装方式

tar.gz 是便携完整目录，可解压到自己选择的位置。包内三个程序已有 0755 执行权限。

    tar -xzf Short_NURL_v3.1.7_GitHub_linux-amd64.tar.gz
    cd Short_NURL_v3.1.7_GitHub_linux-amd64
    ./bin/nurl-server -version

Debian / Ubuntu 使用与 CPU 对应的 deb 包：

    sudo dpkg -i ./Short_NURL_v3.1.7_GitHub_linux-amd64.deb

RPM 系统使用与 CPU 对应的 rpm 包：

    sudo rpm -Uvh ./Short_NURL_v3.1.7_GitHub_linux-amd64.rpm

deb/rpm 采用完整目录 /opt/short-nurl，保持与便携包相同的结构：

    /opt/short-nurl/
      bin/nurl-server
      bin/nurl
      bin/nurl-key
      config/config.json
      backend/data/
      backend/lua/
      frontend/
      deploy/
      index.html

安装包不创建服务用户、不生成密钥、不安装 OpenResty，也不自动启动或启用服务。包文件由 root 持有；运行前按自己的运行用户配置 backend/data/ 的读写权限，并为 OpenResty 配置所需读取权限。

## 首次运行

1. 切换到运行包根目录；deb/rpm 为 `cd /opt/short-nurl`。
2. 以实际运行用户执行 `./bin/nurl setup`，按向导选择部署方式并填写站点地址。
3. 妥善保存首次安装输出的密钥，按向导提示启动服务。
4. 运行 `./bin/nurl-server -check-runtime` 检查配置、文件和内部 Lua 服务。

自动化安装可执行 `./bin/nurl setup --non-interactive --yes --mode native --domain https://short.example.com --output /opt/short-nurl`。完整参数和 Compose 用法见[安装向导使用说明](../SETUP.md)。原有 `./bin/nurl -new` 和手动编辑配置的方式仍然可用。

数据和内部令牌路径默认相对于运行包根目录，原有的初始化、配置与命令行用法保持一致。

## 升级与卸载

升级前停止自己运行的 Go 服务和 OpenResty 进程，并备份 config/config.json 和 backend/data/。新旧版本的短码操作锁使用不同的锁槽编号，不要让两个版本的进程同时读写同一份数据。deb/rpm 将配置标为配置项：deb 按 conffile 规则处理修改，rpm 使用 %config(noreplace)；出现配置冲突时保留自己的配置并检查新版本默认值。

v3.1.7 及更早版本的密钥文件只保存摘要，升级后旧密钥不能继续认证。备份并移除旧 backend/data/keys.json，重新运行 `./bin/nurl setup` 生成新密钥，并更新使用旧密钥的客户端。

安装包创建空的 `backend/data/` 目录，不携带业务记录、密钥或内部令牌。没有删除运行数据的安装或卸载脚本。不要将不同架构或便携包与系统安装包混合覆盖。

本次安装包未做 GPG 签名。
