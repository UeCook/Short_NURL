# Short_NURL Installation and Concurrent Creation Implementation Plan

> **For agentic workers:** 使用 `superpowers:executing-plans` 逐项执行，由主代理完成实现、测试和检查。禁止使用子代理。任务使用复选框跟踪；本轮仅创建计划。

**Goal:** 提供可重复运行的交互式安装向导，并通过事务按需复制、URL 索引和批量提交改善并发创建。

**Architecture:** 保留 Go 管理、OpenResty 跳转、JSON 持久化结构。安装向导与非交互入口共用配置生成和初始化逻辑。写事务通过受限接口访问不可变快照，创建调度器将多个请求合并为一次存储提交，再分别完成热发布与响应。

**Tech Stack:** Go、OpenResty/Lua、JSON、Docker Compose、PowerShell 7。

**Spec:** 本文的“需求与范围”和“设计要求”记录本次用户要求及实施选择。

## 需求与范围

本次交付包含两个可以分别验证的功能：

1. 通用交互式安装向导：Docker Compose 和本机已有 OpenResty 两种方式；配置生成、首次初始化、已有安装识别、执行预览、运行检查。
2. 并发创建优化：事务按需复制、提交后更新快照、完整 URL 索引、有界创建队列、批量持久化、取消和关闭行为。

执行顺序为安装向导、事务优化、URL 索引、批量提交、综合验证。每个阶段完成必要测试后再进入下一阶段。

本次不包含数据库迁移、自动安装系统依赖、自动申请证书、系统服务自动注册和独立的到期时间索引。批次内过期清理复用现有规则。

当前工作目录为空项目目录；方案依据远端 `main` 源码。实施前需要取得仓库代码、读取适用的 AGENTS.md，并重新确认相关函数。保留本计划及用户后来添加的文件；不覆盖或回退用户修改，不自动创建分支或提交。

## Global Constraints

- 不使用子代理。
- 本地命令使用 PowerShell 7；涉及 Linux 容器内部命令时明确执行环境。
- 本轮只写计划，后续实施完成后必须实际运行相关测试。
- 不计算、生成、比较或验证哈希及校验和，不创建相关文件。
- 原有持久化写入包含摘要计算。执行涉及该路径的测试前，先在独立步骤中改为流式字节比较；不能直接运行旧路径作为性能对照。
- 保留现有 API 响应字段、短码规则、永久 URL 去重规则、配额、TTL 和一次性 Key 的业务行为。
- 保留跨进程文件锁；数据库与消息队列不作为新增依赖。
- 配置预览隐藏凭证；已有密钥默认保留；取消安装不修改现有文件。
- 部署文档、终端提示和测试报告只描述实际实现与实际测试结果。

## 源码位置

| 位置 | 与计划的关系 |
|---|---|
| `cmd/nurl/main.go:31` | 当前 CLI 参数分发；接入 `setup` 子命令 |
| `cmd/nurl/main.go:162` | 当前初始化操作；提取可复用且可重复执行的初始化逻辑 |
| `cmd/nurl-server/main.go:173` | 本地自检；补充安装和运行检查 |
| `internal/store/store.go:90` | 快照加载与失效检测 |
| `internal/store/store.go:226` | 两份存储的事务锁及提交 |
| `internal/store/store.go:299` | 现有递归复制 |
| `internal/store/io.go` | 写入准备、提交、回读和失败恢复 |
| `internal/link/create.go:129` | 创建事务、去重、冲突和配额检查 |
| `internal/link/delete.go` | 删除与热存储恢复；需同步检查创建竞争行为 |
| `internal/httpapi/server.go:127` | 一次性 Key 操作完成处理 |
| `internal/hot/client.go` | 现有连接复用和热发布重试 |
| `deploy/nginx.md` | 托管模式配置输入 |
| `tests/unit/httpapi/create_consistency_test.go` | 创建一致性测试 |
| `tests/unit/httpapi/delete_consistency_test.go` | 创建与删除交互测试 |

行号用于定位已读取版本；执行前以实际文件为准。

## 设计要求

### 安装向导

- 入口拟定为 `nurl setup`。无额外参数时进入交互流程；参数模式使用同一配置模型。
- 参数包含部署方式、站点地址、输出目录、数据目录、对外端口、本机 OpenResty 路径及 TLS 方式。
- TLS 支持已有反向代理终止 HTTPS，或用户提供证书和私钥。分别生成对应模板，避免只有 HTTPS 地址却缺少实际 TLS 入口。
- 向导顺序：检测环境、读取已有配置、填写参数、校验、预览、确认写入、初始化、检查、显示启动方式。
- 首次创建管理密钥；已有安装不新增或轮换密钥。数据损坏必须明确报告，不得当作首次安装覆盖。
- 写入前生成全部配置，校验后分阶段发布。覆盖既有配置前备份；失败恢复原配置，保留此前已有的数据和凭证。
- Compose 使用服务名通信；本机配置使用回环地址。内部接口不公开发布，代理信任范围与实际部署方式匹配。
- 对共享业务文件、锁文件和内部令牌分别设置所需权限；业务密钥文件不向 OpenResty 开放。
- 启动检查不创建业务记录；临时短链创建和删除属于单独的安装验证操作。

### 并发创建

- `Snapshot.Data` 只读。事务禁止取得可直接修改的共享记录；更新通过专用方法替换记录。
- 顶层记录表只在首次修改时复制，未修改的记录复用不可变对象。修改一条记录时只复制该条记录中需要修改的对象。
- 存储提交全部成功后，在仍持有文件锁时发布新快照与对应文件信息。失败不发布，外部文件变化仍触发重新加载。
- URL 索引以完整 URL 字符串为键，保留现有精确字符串比较；不新增 URL 规范化规则。
- 多个永久短码对应同一 URL 时返回字典序最小的有效候选；删除最小候选后选择下一个。临时记录不参与永久去重。
- 索引不单独持久化；加载时重建，事务内维护增量修改，成功提交后与数据同时发布。
- 有界队列只接收认证和参数检查通过的请求。保留现有 API 防刷配置，独立配置批量提交参数。
- 初始候选参数：队列容量 64、批次上限 16、收集窗口 3 ms、热发布并发 4。这些值需经测试后确定；关闭批量提交时也使用相同的事务和索引实现。
- 批次在两份存储锁内按入队顺序处理请求，后续请求能看到本批先前的短码占用和配额变化。
- 过期记录在批次开始时清理；处理单个请求时仍检查相应到期条件与有效数量，避免批次跨越到期时间产生错误结果。
- 单个业务错误只影响对应请求；存储提交失败影响本批全部待提交的新建记录。
- 每个被修改的 JSON 文件每批提交一次。不得把两文件替换称为进程终止时的原子事务；恢复行为单独验证。
- 已提交请求的 Key 完成处理独立于客户端连接。未提交取消释放预约；已经提交不能因断连释放已消费预约。
- 批次提交使用调度器管理的期限，不直接使用某个请求的 Context。一个请求取消不能取消其他请求；进入提交前再次排除已经取消的请求。
- 热发布在存储锁之外执行。短码操作锁保持至对应发布或恢复结束，避免删除与延迟发布交错。
- 同批相同 URL 共享创建结果及发布结果，不能因重复获取同一非阻塞操作锁导致整批失败。
- 排队超过现有等待期限、队列已满分别返回明确业务错误及 `Retry-After`；非幂等创建不能由客户端自动盲目重试。
- 关闭服务时停止接受新任务，取消尚未提交请求，完成已经开始的提交与 Key 完成处理，并受服务关闭期限约束。

## Review Focus

1. 同批相同 URL、自定义短码竞争，以及与删除同时发生：任务 5、6 检查最终记录、热数据和响应。
2. 客户端在排队、提交前后断开，一次性 Key 不能错误释放或重复消费：任务 6 检查各阶段。
3. 多个文件替换之间发生进程终止，不能遗漏不一致状态：任务 7 检查重启行为并处理发现的问题。
4. 安装路径含空格、配置值含特殊字符、已有配置包含未知字段：任务 2 检查参数传递、模板转义和字段保留。
5. 初始化中断后重跑、无写权限、无可用交互输入：任务 1、2、3 检查数据保留、明确错误和非交互行为。

## Task 1：取得源码与准备可运行的存储测试

**Files:** `internal/store/io.go`、`internal/store/io_test.go`、`tests/unit/store/store_test.go`。

**Interfaces:** 保持 `WriteFileAtomic` 的调用方式；写入回读通过流式字节比较确认预期内容，不使用摘要。

- [x] 取得源码到当前工作区，保留本计划和已有文件，读取适用说明，检查工作区修改。
- [x] 检查 Go、Node、Docker Compose 和 OpenResty 测试环境，记录可实际执行的部署方式。
- [x] 添加 `TestAtomicWriteByteComparison`：长度相同但内容不同必须失败；成功写入内容一致；额外字节或截断必须失败。
- [x] 将写入内容检查改为流式字节比较，保留临时文件、备份、同步和失败恢复行为。
- [x] 在确认测试执行路径不计算摘要后运行存储测试；该版本作为后续功能与性能比较的起点。

## Task 2：安装向导与配置生成

**Files:** 修改 `cmd/nurl/main.go`；新增 `internal/setup/options.go`、`wizard.go`、`render.go`、`apply.go`、对应 `*_test.go`；在 `internal/setup/templates/` 添加模板。

**Interfaces:** 新增 `setup.Run(ctx context.Context, args []string, in io.Reader, out io.Writer) error`。内部 `Options` 表示输入；`Plan` 包含目标文件及待执行操作，收集输入和生成计划不修改磁盘。

- [x] 添加 `TestSetupCancelDoesNotWrite`、`TestSetupRepeatPreservesCredentials` 和 `TestSetupInvalidInput`，检查取消无写入、重复运行保留凭证、非法端口和站点地址报错。
- [x] 添加带空格目录、特殊字符参数、未知配置字段、无交互输入的测试。
- [x] 实现两种部署选择、参数输入、现有配置读取、输入校验和隐藏凭证的执行预览。
- [x] 实现备份和配置发布；异常中断后重跑能识别已有有效文件，不能重新创建管理密钥。
- [x] 接入 `nurl setup`，保留原 CLI 参数行为；为自动化调用提供同等参数能力。
- [x] 运行 `go test ./internal/setup ./cmd/nurl`，通过后检查两种生成配置。

## Task 3：部署模板、Compose 与运行检查

**Files:** 新增 `deploy/docker/Dockerfile`、`deploy/docker/compose.yaml`、`internal/setup/check.go`、`check_test.go`；修改 `cmd/nurl-server/main.go`、`deploy/nginx.md`、`deploy/linux/README.md`。

**Interfaces:** `setup.Check(ctx context.Context, opts Options) ([]CheckResult, error)` 返回检查名称、成功与否及可执行的处理提示。模板从任务 2 的参数生成，不新增第二套配置来源。

- [x] 添加 `TestNativeConfig`、`TestComposeConfig` 和 `TestTLSMode`，检查服务地址、静态资源路由、内部端口、数据路径和两种 TLS 配置。
- [x] 添加令牌缺失、权限不足、Lua 不可用的检查测试；必需条件失败时返回非零退出状态。
- [x] 完成 Compose 初始化和启动顺序；避免 Go 和 OpenResty 的健康状态互相等待。
- [x] 检查实际运行用户对数据、锁文件和令牌的访问，业务密钥维持独立权限。
- [ ] 实际执行生成配置检查、启动、首页访问、创建、跳转、删除、重启和重复初始化。
- [ ] 本机已有 OpenResty 模式实际检查配置并运行；Windows 本机与 Linux 容器的覆盖分别记录。

## Task 4：事务按需复制和快照发布

**Files:** 新增 `internal/store/transaction.go`、`transaction_test.go`；修改 `internal/store/store.go`、`internal/link/create.go`、`internal/link/delete.go` 及实际调用点。

**Interfaces:** 新增 `Tx`，提供 `Lookup(path, code)`、`Put(path, code, entry)`、`Delete(path, code)` 和只读遍历。读取接口返回只读字段访问器，不返回底层可修改的 map；`Put` 取得独立记录的所有权，调用者随后不能修改它。旧回调暂时保留兼容实现，逐项迁移调用点后再移除。

- [x] 添加 `TestTransactionDoesNotMutateSnapshot`、`TestTransactionRollbackPreservesSnapshot`、`TestCommittedSnapshotReused`。
- [x] 实现未修改记录共享、首次写入复制顶层表和条目按需复制。
- [x] 成功提交后发布快照；新增 `TestExternalFileChangeReloadsSnapshot` 检查 CLI 外部修改。
- [x] 迁移创建和删除，检查清理流程及其他写入调用点。
- [x] 运行存储、链接和现有创建/删除一致性测试，记录 `-benchmem` 的分配变化。

## Task 5：URL 索引

**Files:** 新增 `internal/store/url_index.go`、`url_index_test.go`；修改 `internal/store/transaction.go`、`internal/link/create.go`、`internal/link/delete.go`。

**Interfaces:** `Tx.LookupPermanentURL(url string) (code string, found bool)` 返回当前事务中符合现有去重条件的字典序最小短码。索引由存储内部维护，调用方不得直接修改。

- [x] 添加 `TestURLIndexSmallestCode`、`TestURLIndexDeleteSelectsNext`、`TestURLIndexExcludesTemporary`。
- [x] 添加缺少历史 `lurl` 字段的兼容测试，保持当前去重条件。
- [x] 实现加载重建、事务增量更新和提交后同步发布，失败不发布索引。
- [x] 验证同批读写、外部文件修改、重启后的索引结果。
- [x] 运行相关测试及存量规模下的重复 URL 创建性能测试。

## Task 6：创建请求批量提交

**Files:** 新增 `internal/link/create_queue.go`、`create_queue_test.go`、`create_batch.go`、`create_batch_test.go`；修改 `internal/link/create.go`、`link.go`、`internal/config/config.go`、`config/config.json`、`cmd/nurl-server/main.go`、必要的 HTTP 响应和 Key 完成处理。

**Interfaces:** 保留 `Services.CreateContext` 外部签名；新增 `CreateQueue.Submit(ctx, request)` 和 `Shutdown(ctx)`。内部结果包含持久化是否已经提交，HTTP 层据此完成一次性 Key 操作。

- [x] 添加 `TestBatchWritesEachChangedFileOnce`、`TestBatchDuplicateURL`、`TestBatchCodeConflict` 和 `TestBatchQuotaBoundary`。
- [x] 添加 `TestQueueFullRetryAfter`、`TestCancelBeforeCommit`、`TestDisconnectAfterCommitConsumesKey` 和 `TestShutdownDrainsCommittedRequests`。
- [x] 实现有界队列、候选批次参数、批次共享事务和逐请求业务结果。
- [x] 同批重复 URL 合并热发布；热发布限制并发，保留与删除协调的短码锁。
- [x] 对照当前 API 防刷上限测试队列行为；仅在独立测试配置中提高负载限制，不改变公开部署默认保护。
- [x] 运行创建和删除一致性测试，以及支持的平台上的 Go 竞争检测。

## Task 7：综合验证、性能比较和使用说明

**Files:** 扩展 `tests/unit/httpapi/create_consistency_test.go`、`delete_consistency_test.go`、`tests/interop/openresty.test.cjs`；新增 `tests/performance/create_test.go`、`deploy/SETUP.md`；更新 `README.md`。

**Interfaces:** 性能测试记录请求数、成功数、错误分类、P50/P95/P99、排队时间、持锁时间、文件写入次数、内存分配和跳转延迟。

- [x] 依次比较任务 1、任务 4、任务 5、任务 6 的实现；关闭批量提交作为单请求对照。
- [ ] 测试空库、1 万条和 4 万条存量，并发 1、8、32；4 万条场景使用独立测试配置，保留发布版本容量限制。
- [ ] 分别测试唯一 URL、重复 URL、永久与临时混合、创建与删除混合、创建与跳转混合。
- [ ] 每组预热 10 秒，测量 60 秒，运行 3 次；保持机器资源、链接长度、TLS、连接复用和限流配置相同。
- [x] 注入写入失败、热发布失败及不同提交阶段的进程终止；检查文件解析、冷/热数据、Key 状态及重启行为，修复本次改动范围内的问题。
- [ ] 完成两种部署方式的首次安装、重复安装、配置修改、取消安装和重启验证。
- [x] 文档只记录已实现参数、已执行命令、测得结果和实际覆盖环境。

## 执行记录

- 已完成：任务 1、2、4、5、6 的全部条目；任务 3 的模板、检查与启动顺序条目；任务 7 的单请求对照、故障注入与文档条目。
- 验证命令：`go build ./...`、`go vet ./...`、`go test ./... -count=1`、`node --test tests/frontend/*.test.cjs tests/lua/lua.test.cjs`、`go test ./tests/performance -run TestCreateBatchReducesCommitWork`、`go test ./tests/performance -bench BenchmarkDuplicateURLWithStock -benchmem -benchtime=200x`；安装向导在 Windows 上以交互方式完成 compose 首装与重复运行验证。
- 环境限制：Docker daemon 未运行、未安装 OpenResty、无 LuaJIT、Windows 缺少 C 编译器。容器启动、OpenResty 实际运行、Lua 真机测试、Go 竞争检测与 PHP 对照未执行；任务 3 与任务 7 中依赖这些环境的条目保留未勾选。
- 实测数字见 `deploy/SETUP.md` 的验证记录。

## 完成标准

- 安装向导可以生成并验证两种部署配置；重复运行保留已有业务数据和凭证。
- 同批请求不会产生重复短码、错误去重、超额创建或错误的 Key 消费状态。
- 每批每个受影响 JSON 文件最多提交一次；事务失败不会污染内存快照与 URL 索引。
- 在明确的测试环境中证明复制与解析开销下降，并测得批量提交的吞吐量、延迟和资源消耗。
- 若吞吐量没有改善或延迟明显增加，检查持锁时间、队列参数和热发布，调整后复测，不预先承诺倍数。
- 已有链接跳转、现有 API 行为和配置加载测试通过。
- 实现、运行、测试和文档全部完成后再报告最终结果。
