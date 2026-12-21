# Execution：Python、JavaScript 与 Go 调用

本服务拥有 Function/Action 调用与执行记录，使用独立控制库，默认使用 MySQL。新空库可[显式选用 PostgreSQL 17.11](#构建与启动)。Metadata 继续拥有当前定义、账号、会话和策略；服务通过窄 HTTP 接口读取，不查询其他服务的私有表。公共运行设计见[执行与调度](../../docs/执行与调度.md)，权限规则见[权限设计](../../docs/权限/权限设计.md)，源码与参数协议见 [contracts](../../contracts/execution.go)。

## 当前能力

MySQL 旧库需显式应用 `010_execution_schedule_triggers`，再更新所有 Worker，以记录周期规则的最近触发结果并支持故障补试。首次处理规则前，列表省略最近触发结果。[周期触发与恢复](../../docs/执行与调度.md#6-周期触发)

定义生命周期影响检查使用调用目标及实现索引。MySQL 旧库显式应用 `009_execution_impact_indexes` 后，已有调用也会纳入索引。API 和 Worker 启动时核对相关列。回执和故障语义见[定义删除的执行影响检查](../../docs/执行与调度.md#定义删除的执行影响检查)。

默认要求 `ONTOLOGY_EXECUTION_ISOLATION=sandbox` 的rootless Docker、runsc及cgroup v2资源预算；仅受控开发显式设为 `trusted` 时兼容普通Docker。缺少沙盒条件不会自动降级；`-check-isolation` 可单独检查环境。隔离协议唯一见[Function](../../docs/模块/Function.md)，单机准备和未部署边界见[部署与运维](../../docs/部署与运维.md#后续安全加固代码尚未部署)。

- 同步执行已生效、`sideEffects: none`或显式声明`dataWrite`范围、配置`runtime`的Python、JavaScript、Go Function及直接源码Action。Action也可使用`functionId`绑定签名相同的已生效Function；绑定双方的中文参数名、类型、空值、默认值和必填语义须一致，参数ID可以各自独立。Action的内联源码、函数引用和制品引用互斥。
- 入口由作者声明：Python默认`main(inputs)`，JavaScript默认同步`main(inputs)`，Go默认`Main(inputs map[string]any) (map[string]any, error)`；Go源码为含标准库导入的完整`package main`文件。三种语言均接受并返回以声明中文参数名为键的对象，HTTP输入、输出使用稳定参数ID。int64、decimal始终以字符串传递，精确计算及输出转换由作者显式完成。
- 输入输出支持 string、text、longtext、uuid、int64、decimal、boolean、timestamp；字符串参数可通过enumId引用同租户当前Enum，新输入、默认值及输出按当前未废弃code校验。只读选项与依赖预算、废弃及当前态变化规则唯一见[Enum](../../docs/模块/Enum.md#当前实现协议2026-11-08)。单次输入/输出仍受256KiB总预算；存储映射与复杂参数类型明确拒绝。可选输入缺省时不注入键，有默认值则使用默认值；null仅在nullable时接受。
- 执行记录按租户与发起用户隔离；记录真实调用目标、实际源码、定义上下文、输入、源码SHA-256与实际容器image ID。直接源码Action保存自己的实现快照，绑定Action另外保存Function上下文。HTTP仅返回状态、输出、摘要及安全错误，不返回源码、原始输入、stdout、stderr或traceback。
- 已保存的Function/Action草稿可独立试运行；请求显式携带草稿`draftEtag`，不替换当前态，也不能运行任意客户端定义。未发布的纯计算草稿同样可用。草稿与当前态共用隔离容器、并发、参数校验和持久化协议，记录以`mode: draft/current`区分。
- 草稿试运行登记后，在启动运行器前通过 Metadata 的加锁读取再次确认草稿。缺少准入回执时拒绝启动。未发布草稿的删除、并发顺序和升级要求见[受控删除](../../docs/发布与迁移.md#受控删除lc-03)。
- `Callable.testCases`随定义草稿保存，发布后随当前定义可见；最多10项，总JSON最多64KiB，名称最多80个Unicode字符且不重复。样例输入使用参数稳定ID，可部分填写，已填写值须满足标量传输声明；运行时仍检查必填与默认值，不将样例当作执行授权。

记录流转事件可通过内部入口接纳纯计算任务，沿用公开任务列表与结果接口。持久 Worker 支持托管对象异步写入 Action，协议见[执行与调度](../../docs/执行与调度.md#job-01-首批持久计算任务)。当前浏览器会话可登记固定间隔、每日、每周和五字段 CRON 纯计算规则。开放日历规则前需升级全部 Worker，迁移与兼容条件见[周期触发](../../docs/执行与调度.md#6-周期触发)。长期调用委托及外部副作用仍在规划。Python 使用[启动确认](../../docs/模块/Function.md#python-容器启动确认)，仅在下发源码和参数前的启动等待超时且清理确认后，才可能在原时限内替换一次空容器。替换时记录不含输入的运行日志。当前计算容器使用运营方准备的镜像，禁用网络、依赖安装、直接写库和模型 API 调用。阶段绑定与身份复核见[执行与调度](../../docs/执行与调度.md#job-02-记录流转触发纯计算)。

## HTTP 入口

| 方法和路径 | 用途 |
| --- | --- |
| `GET /healthz` | 进程存活 |
| `GET /readyz` | 存储表、Docker 与至少一种本地运行镜像就绪 |
| `GET /execution/capabilities` | 已登录用户读取运行器实际可用状态；`actionInlineSource=true`表示支持Action直接源码 |
| `POST /execution/invocations` | 默认同步。纯计算可显式提交 `async:true`，必须带 `Idempotency-Key` |
| `GET /execution/invocations` | 分页查看本人后台任务摘要 |
| `GET /execution/invocations/{id}` | 当前发起用户按 ID 核对状态与读取结果。持久任务的可选 `firstClaimedAt` 为首次取得租约的 UTC 时间，重试保留原值 |
| `DELETE /execution/invocations/{id}` | 当前发起用户取消排队或运行中的持久任务 |
| `POST /execution/schedules` | 浏览器会话登记当前态纯计算规则，支持原会话内按请求标识重放。`maxScheduleDelegationDays` 声明可选的本人委托期限上限，`scheduleModes` 声明计时方式，`scheduleBacklogPolicies` 声明可选的积压处理策略。格式和副本升级顺序见[周期触发](../../docs/执行与调度.md#6-周期触发)，参数与响应见[公开类型](../../contracts/schedules.go) |
| `GET /execution/schedules` | 当前用户查看本人规则摘要及可选的最近触发结果。已入队时返回任务 ID，等待重试时返回原计划时刻和重试时间。 |
| `DELETE /execution/schedules/{id}` | 停止本人的规则，已进入队列的任务单独管理 |
| `POST /execution/source-tools` | 对已保存且可编辑的Function/Action临时Go源码解析或格式化，不执行、不保存 |

能力响应中的`actionRequiresFunctionInvoke=true`是旧兼容字段，仅指绑定Function的Action；直接源码Action的支持由`actionInlineSource`表达。

`draftInvocation`表示已保存草稿试运行实际可用；`sourceDiagnostics`与`testCases`说明源码坐标诊断、样例协议已接入。

`async` 表示首批持久计算任务可用。请求格式、状态、租约恢复、取消及迁移见[执行与调度](../../docs/执行与调度.md#job-01-首批持久计算任务)。

`boundActionRecordRead` 表示运行器与 Data 读取服务已配置，可调用带记录读取声明的绑定动作。声明读取的 Function 经匹配的生效 Action 运行。同步和异步沿用相同的临时输入和大小预算。[Function 记录读取协议](../../docs/模块/Function.md#action-读取当前记录)

`supportedRuntimes`固定列出`python/javascript/go`；`runtimes`仅列实际镜像及存储可用的语言，缺少单语言镜像不阻止其他语言调用，所选语言不可用时返回503而不会降级。`sourceTools`仅在Go运行器可用时列出`go`。

Go工具请求为`{"definitionId":"已保存定义ID","operation":"check或format","runtime":{"language":"go","source":"完整源码","entrypoint":"Main","timeoutSeconds":30}}`，响应含`source`与`diagnostics`。服务读取真实当前定义或草稿确认同租户Function/Action及`definition.edit`权限，无需invoke；交付前复查会话及编辑权限。未保存定义先保存草稿。工具通过容器内`go/parser`和`go/format`处理，不编译、不检查类型、不调用入口、不写草稿；固定10秒，与计算共用并发名额。JS静态工具由工作台本地实现，不调用此接口。

公共入口沿用HttpOnly Cookie、Origin与CSRF规则。服务凭据不能替代用户调用。Function、直接源码Action、绑定Action的调用授权统一见[权限设计](../../docs/权限/权限设计.md#首批纯计算调用2026-11-07已实现)；本服务在受理、启动及结果交付时执行对应检查，不根据源码编辑权限推导调用许可。未自动为已有租户策略追加授权。

MCP 外部 Bearer 另允许读取执行能力、发起当前态纯计算及读取本人结果，由 Metadata 核验 `ontology:invoke` 范围和真实用户；执行仍复用上述业务授权、幂等及交付前复核。外部凭据不允许草稿试运行或源码工具，禁止与 Cookie 混用，协议与配置见[MCP接入](../../docs/MCP接入.md)及[身份服务](../metadata/identity/README.md#外部连接与-mcp-oauth2026-11-08-已接入)。

受理、实际启动、结果交付、GET 和幂等重放均复核当前会话、当前权限和当前定义。退出注销即使账号仍启用，也不能交付旧会话的结果。定义上下文变化后，旧结果返回 `409 definition_changed`，保守拒绝整份结果；不按旧文本重新解析同名定义。此检查不等于跨服务原子即时撤权。

POST 请求使用 `contracts.InvocationRequest`，例如：

```json
{"definitionId":"已生效的定义稳定ID","input":{"输入参数稳定ID":"9007199254740993.10"}}
```

草稿请求在同一结构增加`"draftEtag":"已保存草稿的64位小写SHA-256凭证"`。Execution通过只读服务身份从Metadata精确GET草稿，同时检查真实调用者的`definition.edit`与根定义调用权限；绑定Action还检查其当前实现Function的调用权限。元数据服务凭据只允许读定义，不能写草稿或发布。ETag不一致返回`409 draft_changed`，读取结果和幂等重放同样重查；草稿发布后已不存在，旧草稿结果返回404。试运行不绕过发布时结构兼容与依赖校验。

失败响应可含`diagnostics`数组，返回受控`code/message`与源码内`line/column/endLine/endColumn`。行列从1开始，列按Unicode码点计数，非UTF-8字节；Python语法错误可给出范围，执行异常只给最深的用户源码行。坐标越界被丢弃，原异常文本、堆栈和源码片段不会返回；超时等没有可靠源码位置的错误不伪造行号。

首次完成返回 201，同键同请求重放返回 200，相同请求仍运行或提交待确认时返回 202；内容变化返回 `409 idempotency_conflict`。键限定 1～128 个字母、数字、`.`、`_`、`:` 或 `-`，在租户与发起用户范围内唯一。新计算使用新键，网络不确定时保留原键，不能为了重试生成新键。

每个进程默认最多同时执行 4 个计算，可通过 `ONTOLOGY_EXECUTION_MAX_CONCURRENT` 配置为1～4，非法配置使启动失败；不排队，实际值见能力响应 `maxConcurrent`。超限在保存执行记录前返回 429，可稍后使用原键重试。记录先持久保存为 running，之后成为 succeeded、failed、timed_out 或 canceled。浏览器断开仍以独立短事务上下文保存已知终态。写入结果不确定时只能用原键/ID核对，不自动再跑。

尚未准备事务的进程中断留下的 running 记录在执行时限加90秒后由当前有权读取它的请求标记为 interrupted，终态不可被迟到进程覆盖；这不是自动恢复执行。平台不自动删除历史记录或实现生产备份/保留策略。

## 受控事务写入

`Callable.sideEffects=dataWrite`与`dataWrite`声明允许Schema及四种基本写操作；绑定双方须一致。Python/JS使用`main(inputs,ctx)`，Go支持`Main(inputs,ctx *OntologyContext)`；八种SDK方法只暂存计划，完整签名与例子唯一见[Function](../../docs/模块/Function.md)。成功及合法输出后才交给Data统一提交，代码失败、取消、超时或输出非法不提交。草稿写入、MCP外部调用及业务读取均不开放。

Execution在请求Data前持久保存计划及待交付输出，以`committing`表示尚未核对的提交。GET仅查Data回执，原键POST恢复原计划；响应丢失或存储失败不会触发脚本重跑、不会误报回滚。`committing`不按计算deadline中断。实际状态与恢复语义唯一见[执行与调度](../../docs/执行与调度.md#同步事务写入与恢复2026-11-08已实现)，Data存储范围、预算、终态及幂等见[数据读写](../../docs/数据读写.md#跨schema对象事务2026-11-08已实现)。

2026-11-16补齐三语言SDK的可选结果ID引用参数及批量条目valueRefs（Go为ValueRefs），旧调用可省略；完整签名与构造示例唯一见[Function](../../docs/模块/Function.md#声明范围的事务写入2026-11-08)。复用2026-11-15的Data事务DTO，Execution持久计划与恢复保留原引用，不用解析后的UUID替换原意图；声明范围与原会话/CSRF校验继续适用。真实容器、隔离MySQL事务及完整会话/OPA恢复测试分项见[项目总览](../../docs/项目总览.md#当前实现与验证2026-11-06)。Go须显式重建可信启动器镜像后使用，不在服务启动或请求时构建。

三语言 SDK 支持按 `dataWrite` 的 `linkId` 声明暂存托管 Link 创建和删除，与对象写入共用原事务及回执恢复。部署须同步升级 Metadata、Data、Execution 及 Go 运行器镜像。签名与权限见 [Function](../../docs/模块/Function.md)。

Data内部桥接独立验证服务身份及原用户会话/CSRF、当前调用定义与声明，再复用逐项业务权限。容器不接收任何凭据或数据库句柄；不通过改写Origin调用公共Data接口。需显式Data迁移009和更新Go镜像，Execution记录沿既有JSON列保存，不增加自动迁移。能力`dataWriteTransactions`表示运行器、持久准备与Data客户端已配置；`dataWriteDraftInvocation=false`。

## 语言容器

运行器只使用管理员准备的本地Linux镜像：Python默认`python:3.12-alpine`，JavaScript默认`node:22-alpine`，Go默认`agentforge-go:1.26.10`。每次执行先解析实际image ID并按该ID创建容器，使用`--pull=never`，不会因用户定义下载镜像或安装依赖。代码及输入通过stdin传入，不挂载宿主目录、不传入服务凭据或宿主环境变量。

所有语言固定使用非root UID65534、只读根目录、禁用网络、移除Linux capabilities、no-new-privileges及1 CPU。Python/JS为64 PID、128 MiB内存、8 MiB不可执行tmpfs；Go编译与执行为128 PID、768 MiB内存、384 MiB可执行tmpfs。代码、入口与超时上限见契约校验；源码最多64KiB，运行时间1～30秒，Go预算包含编译。普通日志被丢弃，结果256KiB、诊断16KiB；错误不回传用户异常、编译器原文或路径。

Python使用`-I -S -u`。JS入口使用ECMAScript内建与静默console，不开放require/process、Node模块、ES模块或npm；只接受普通对象及标量JSON值，拒绝Promise、undefined、BigInt、NaN/Infinity、Date、数组、函数、Symbol键及getter，避免序列化静默丢失。

Go镜像的可信启动器在容器内校验`package main`、标准库导入与入口，拒绝main/init、平台保留标识、Go/line指令、cgo及非标准库。容器内复制镜像预热缓存到本次私有tmpfs后编译执行，子进程日志从包初始化起即丢弃；输出通过单独描述符传递。Go输入普通JSON数字为`json.Number`，int64/decimal仍为字符串。完整源码协议及示例统一见[Function](../../docs/模块/Function.md)。

容器分创建与附加启动两步；请求超时/取消后先停止 Docker 客户端，再以独立上下文确认回收该唯一容器。清理无法确认时返回安全错误并暂停该运行器接收新任务，后续 Ready 检查重试回收。持久 Worker 发现本地仍有待清理容器时，只领取到期的写入确认任务。没有可确认的写入时，在租约和并发名额之外重试清理，详见[任务领取](../../docs/执行与调度.md#job-01-首批持久计算任务)。容器带固定模块标记与期限，Ready 也回收本模块超过期限的遗留容器，不处理其他模块或仍在期限内的其他副本任务。

这套受限容器已提供本批隔离机制；容器仍共享宿主内核，不代表经过生产认证的恶意代码沙盒。进程或 daemon 不可用期间无法承诺立即清理，恢复检查必须成功才重新开放计算。

### 可选的本机 Docker 状态查询

默认沿用 Docker CLI。设置 `ONTOLOGY_EXECUTION_LOCAL_DOCKER_HOST` 后，服务通过该本机端点直接读取 Docker Engine API v1.44。所有 CLI 操作也显式指定同一端点。只在服务启动时配置，不允许定义、浏览器或任务指定。该选项要求受信任的本地 Docker 守护进程并支持对应 API 版本。Windows 接受 `npipe:////./pipe/dockerDesktopLinuxEngine` 和 `npipe:////./pipe/docker_engine`，其他平台接受绝对、规范的 Unix 套接字地址，例如专用 rootless 引擎的 `unix:///run/user/1001/docker.sock`（按实际服务账户核对）。不接受 TCP、SSH 或远程管道。仅在 Windows Docker Desktop 的 Linux 引擎上进行了实测。

- 单独设置本机端点时，直接访问仅使用 GET。关闭代理和重定向，单次响应正文上限 2 MiB。每次就绪检查均重新核对 Linux 镜像 ID、执行容器标签和过期时间，不缓存就绪结果。容器列表上限 256。无法确认回收或镜像时，拒绝进入计算。
- 容器默认由 CLI 创建。附加启动、标准输入、强制清理和隔离检查始终通过 CLI。附加启动正常结束后，先在原 5 秒清理预算内用至多 500 毫秒确认自动删除是否完成。仅当精确名称的全部容器查询成功且返回空数组才可直接确认。存在容器、响应错误或状态不明时，继续在剩余预算内执行原有强制删除与复查。创建或启动失败、超时和取消直接进入原清理流程。
- 直接访问引擎仅供运行器进程使用。计算容器不挂载 Docker 套接字，不能访问该连接或获得服务端配置。未配置时无需 Docker Engine API 版本适配。

### 可选的本机容器创建

已设置上述本机端点且另行设置 `ONTOLOGY_EXECUTION_LOCAL_DOCKER_CREATE=1` 时，运行器用 Engine v1.44 的 `POST /containers/create` 代替 `docker create`。默认为空或 `0`。开启但缺少端点、值不合法或端点不受支持时，服务拒绝启动。只允许本机受信任的 Docker 守护进程。此前仅启用状态查询的环境保持原行为。

- 先执行既有隔离检查。沙箱模式显式选择 `runsc`，沿用专用 rootless 引擎。镜像使用本次检查取得的 Linux 镜像 ID。三种语言与 CLI 共用固定命令、内存、进程数和临时目录预算。容器以非 root 身份运行，禁网、根文件系统只读、移除全部能力并禁止新增权限。源码和参数仅在创建成功后由附加启动的标准输入传入。
- 创建使用唯一名称和回收标签，独立超时 5 秒。仅接受 HTTP 201、合法容器 ID 且无告警的结果。回执不明时不再次创建、不发送任务输入，按原名称执行强制清理与复查。未确认清理时继续阻断后续计算。
- 仅在开启本机创建时，首次 CLI 强制删除最多等 2 秒。失败或无回执时，在原清理预算内用至多 500 毫秒向同一引擎查询精确容器名称。仅成功返回空数组才能直接确认。容器仍在或无法确认时，保留 CLI 复查及重试，全部清理操作共用原 5 秒预算。

## 构建与启动

在 `services/execution` 目录运行以下命令。先按下表配置所选驱动和连接地址。`-migrate` 只应用该驱动对应的 Execution 迁移，完成后退出。普通启动只检查所需表和列，启动和请求均不自动迁移。

```powershell
$env:GOWORK='off'
go test ./...
go vet ./...
go run ./cmd/server -migrate
go run ./cmd/server
```

- 默认沿用 [MySQL 迁移](migrations.go)。已有 MySQL 库按原迁移记录继续升级。
- 首次接入 PostgreSQL 时，先准备独立的 PostgreSQL 17.11 空库和可信的 `public` 模式，迁移账号须能在其中建表和建索引。设置 `ONTOLOGY_EXECUTION_DB_DRIVER=postgresql` 和 `ONTOLOGY_EXECUTION_POSTGRES_DSN` 后执行上面的 `-migrate`。[PostgreSQL 迁移](migrations_postgresql.go)使用独立编号，在一个事务内建立与 MySQL `001` 至 `010` 对应的表和索引。连接采用 UTC，地址参数和迁移约束见[存储适配器](../../libs/storage/README.md#显式注册-postgresql)。

同一部署的 `combined`、`api` 和 `worker` 进程须使用相同驱动并连接同一 Execution 库。驱动值无效、所选连接地址缺失或连接失败时直接报错，不回退到另一驱动。切换配置或执行 `-migrate` 都不会把 MySQL 中的调用、幂等键、待处理任务或周期规则转入 PostgreSQL。

| 变量 | 含义 |
| --- | --- |
| `ONTOLOGY_EXECUTION_DB_DRIVER` | 留空或 `mysql` 使用 MySQL，显式设为 `postgresql` 选择 PostgreSQL 17.11 |
| `ONTOLOGY_MYSQL_DSN` | 选择 MySQL 时必填，指向本服务独立 MySQL 库 |
| `ONTOLOGY_EXECUTION_POSTGRES_DSN` | 选择 PostgreSQL 时必填，使用包含用户名、主机和库名的 `postgres://` 或 `postgresql://` URL |
| `ONTOLOGY_METADATA_URL` | Metadata 地址 |
| `ONTOLOGY_DATA_URL` | Data地址；启用受控写计划必须配置，缺省仅开放纯计算 |
| `ONTOLOGY_SERVICE_TOKEN` | 至少32字节内部服务凭据 |
| `ONTOLOGY_LISTEN` | 默认 `127.0.0.1:18082` |
| `ONTOLOGY_PYTHON_IMAGE` | 已准备的可信镜像，建议正式环境固定内容摘要 |
| `ONTOLOGY_JAVASCRIPT_IMAGE` | 已准备的Node22镜像，默认`node:22-alpine` |
| `ONTOLOGY_GO_IMAGE` | 含可信启动器的Go镜像，默认`agentforge-go:1.26.10` |
| `ONTOLOGY_DOCKER_BINARY` | 可选的可信 Docker CLI 路径 |
| `ONTOLOGY_EXECUTION_LOCAL_DOCKER_HOST` | 可选，启用[本机 Docker 状态查询](#可选的本机-docker-状态查询)，同时固定 CLI 端点 |
| `ONTOLOGY_EXECUTION_LOCAL_DOCKER_CREATE` | 可选，设为 `1` 时启用[本机容器创建](#可选的本机容器创建)，要求同时指定本机端点 |
| `ONTOLOGY_EXECUTION_ISOLATION` | 默认sandbox；仅受控开发显式设trusted，具体边界见Function |
| `ONTOLOGY_EXECUTION_MAX_CONCURRENT` | 每进程计算及源码工具并发上限，默认4，仅接受1～4 |
| `ONTOLOGY_EXECUTION_JOB_TIMINGS` | 默认关闭。Worker 或 combined 进程启动时设为 `1` 开启后台任务分阶段计时 |
| `ONTOLOGY_TRUSTED_PROXY_CIDRS` | 可选的可信TLS终止代理网段，默认不信任；规则见[权限设计](../../docs/权限/权限设计.md#当前实现协议2026-11-07) |

在仓库根目录显式准备默认镜像：`docker pull python:3.12-alpine`、`docker pull node:22-alpine`、`docker build -t agentforge-go:1.26.10 -f deploy/execution/go/Dockerfile deploy/execution/go`。当前Dockerfile和默认标签均升级为Go 1.26.10；显式配置的旧镜像不会自动更新。`scripts/start-dev.ps1`包含这些准备步骤；`-DependenciesOnly`只启动数据库/OPA。管理员自选Go镜像须预先准备，普通服务启动和请求不构建镜像。

### 后台任务分阶段计时

诊断 JOB-01 时，在每个 Worker 启动前开启计时并采集该进程的标准错误日志。每次领取进入 `runJob` 后，在返回时输出一行 `execution job_timing`。只记录固定阶段、次数、耗时及处理标记，不含任务或租户标识、会话、源码、输入输出和底层错误。关闭时不创建计时记录。采集不增加数据库查询、容器命令或对外请求。

`total_us` 从进入任务处理到返回前计时，含结果落库，排除领取前的等待及领取事务。该时间与任务时间戳计算的领取至完成耗时起止点不同。`attempt` 是本次任务尝试序号，`resume=true` 表示领取了待确认的事务。`saved=true` 表示本轮的结果或重新排队状态保存成功，`succeeded=true` 仅表示已保存成功终态。分析首次成功的正常路径时筛选 `resume=false attempt=1 saved=true succeeded=true`，另列重试、恢复及未成功的样本。

各阶段的 `_us` 为本次领取内累计微秒数，`_n` 为次数，未完成计时的阶段省略。子阶段已计入上层耗时，不能重复相加。隔离检查通过后，`recovery` 与 `image` 并行执行，两者有重叠。分析就绪耗时请直接看 `ready_us`。

| 字段前缀 | 计时范围 |
| --- | --- |
| `access` | 各次任务会话、权限和定义复核合计 |
| `ready` | 运行器就绪检查，含遗留容器检查及回收 `recovery` 和本地镜像解析 `image` |
| `runner` | 运行器调用，含容器创建 `create`、附加启动至进程退出 `start` 和独立清理确认 `cleanup` |
| `python_ack` | `start` 内从发起启动到收到有效 Python 确认，仅确认成功时记录。输入前替换容器时，各次启动和清理耗时分别累计 |
| `prepare`、`data`、`finish` | 持久化待提交计划、调用 Data 事务或核对回执、保存本次结果或重新排队状态 |

后台事务遇到明确的 Data 准入限流时，按[执行与调度](../../docs/执行与调度.md#job-01-首批持久计算任务)有限重试。`data_n` 记录实际请求次数，`data_us` 累计各次请求耗时。请求之间的等待计入 `total_us`，复核计入 `access_us`。任务首次执行成功仍可能经历多次 Data 请求。

启用计时后，[稳态测试](../../tests/integration/execution_soak_test.go)在 Worker 停止后按轮汇总，包含预热和正式窗口首次成功的任务，排除单独的撤权探针。已排空并逐项核验的限流窗口也输出统计，仍按原门槛判失败。`soak_worker_timings` 核对样本总数，`soak_worker_stage` 按阶段报告任务样本数、调用总次数、逐任务耗时均值和 P95/P99（微秒）。按任务累计重复调用，不合并嵌套阶段。对账仅比较数量，不关联任务标识。

可用 `go test -p=1 -count=1 -short -run '^Test(JobTimings|WorkerReadiness)' .` 验证计时、恢复、撤权和清理失败路径。真实容量对照需固定 Worker 数、槽位、负载及采样窗口，同时核对限流、排队趋势和排空结果。日志本身带来额外开销，计时用例不证明吞吐提升。

## 验证

模块测试涵盖稳定参数映射、精确数值、类型拒绝、Action 双重授权、启动/结果/幂等重放的当前身份权限检查、源码变更后旧结果拒绝、并发限制、过期记录终态及容器清理失败阻断/恢复。

`TestExternalConnectionRejectsDraftExecutionReplayAndResults` 验证同一用户的外部凭据不能执行草稿、重放工作台草稿请求或读取其结果，当前态计算及结果仍可用；MCP 真实服务测试另验证直接 Execution 请求的草稿拒绝。

草稿专项覆盖未发布Function、Action绑定当前Function、edit与invoke联合授权、ETag变更/发布后的拒绝、当前态不受草稿影响、诊断坐标和受控消息；Metadata/identity测试覆盖样例保存发布与对应类型草稿资源授权。

`EXECUTION_TEST_DSN` 和 `EXECUTION_POSTGRES_TEST_DSN` 分别开启 MySQL 和 PostgreSQL 隔离测试。测试会应用对应迁移，须使用可丢弃的专用测试库。用例以随机租户检查唯一并发认领、重开仓库读取、用户/租户隔离及终态不可覆盖，只清理该次随机租户。`EXECUTION_TEST_DOCKER=1` 开启真实三语言容器测试，检查精确值、隔离、日志丢弃、严格标量输出、安全诊断、超时、取消、Go源码限制和解析格式化；使用相同镜像配置。测试入口不自动下载镜像。

跨服务真实 MySQL、OPA、会话与 Docker 的 HTTP 验证位于 [tests/integration](../../tests/integration)。模块测试或容器测试通过不代表完整调度、委托、生产隔离、三库或性能验收。

本轮[事务编排用例](data_transactions_test.go)覆盖准备后提交、响应丢失、未见回执只允许POST恢复、终态持久化失败、定义变化提示及无Data配置时不运行写代码；真实MySQL另验证running到committing的CAS与迟到中断保护。[SDK容器用例](data_sdk_test.go)及三服务TLS事务增量均通过，具体环境和分项结果统一记录于[项目总览](../../docs/项目总览.md#当前实现与验证2026-11-06)。
