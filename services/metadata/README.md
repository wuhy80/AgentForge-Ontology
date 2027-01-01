# Metadata 开发入口

## 建模建议

工作台通过 `GET /metadata/capabilities` 的 `schemaSuggestions` 判断单模型服务是否已配置，另以 `schemaBundleSuggestions` 判断是否提供多模型建议。未配置或旧版本缺少相应字段时隐藏对应入口。标记不表示当前用户有编辑权限，也不保证模型在线。

`POST /metadata/schema-suggestions` 接收 `{"prompt":"管理图书，书名必填"}`，请求体上限 16 KiB，需求去除首尾空白后须为 1～1000 个字符。要求工作台会话、CSRF 和新建 Schema 的 `definition.edit` 权限，调用模型前与返回建议前复核身份及权限。服务凭据及外部连接不可调用。

成功返回示例为 `{"name":"图书","properties":[{"name":"书名","dataType":"string","required":true}]}`。支持 1～20 个属性，名称按现有命名规则规范化，属性不可重名。`dataType` 仅允许 `string`、`text`、`int64`、`decimal`、`boolean`、`timestamp`，必须显式提供布尔值 `required`。仅作[表单预览](../../docs/模块/Schema.md#ai-辅助建模)。

每个 Metadata 进程独立限制建模请求，最多 4 个并发，同租户同账号一次只允许 1 个请求，首个请求起一分钟内最多 8 次。超额返回 429，未配置或上游不可用返回 503，模型内容不完整或不符合建议结构返回 502。不会返回上游错误正文。场景配置见[模型服务](../../docs/模型服务.md#场景配置)。

### 多模型建议

同一接口接收 `{"prompt":"设计读者借阅图书的模型，图书有借阅状态","scope":"bundle"}`。省略 `scope` 仍按单模型处理，其他范围值返回 422。多模型请求在调用前和交付前均校验 Schema、Enum、Link 三类新建定义的 `definition.edit`，与单模型共用限流和服务配置。只发送需求和固定规则，不读取目录或写入草稿。

成功响应示例

```json
{
  "schemas": [
    {"name":"图书","properties":[{"name":"状态","dataType":"string","required":true,"enumName":"借阅状态"}]},
    {"name":"读者","properties":[{"name":"姓名","dataType":"string","required":true}]}
  ],
  "enums": [{"name":"借阅状态","items":[{"code":"available","label":"可借"},{"code":"borrowed","label":"已借"}]}],
  "links": [{"name":"借阅","sourceName":"读者","targetName":"图书","cardinality":"1:N"}]
}
```

三个数组必须齐全，允许 1～6 个对象、0～6 个枚举、0～12 个关系。单个对象的属性沿用单模型限制，只有 `string` 可以用 `enumName` 引用本批枚举。每个枚举包含 1～20 项，编码最多 128 字节，编码与标签分别唯一。关系两端只引用本批对象，基数允许 `1:1`、`1:N`、`N:1`、`N:M`，名称应为默认反向名预留 4 字符。建议中的定义跨类型不得重名。服务端按定义名称规范化引用，模型生成的 JSON 超过 32 KiB、存在无效引用或其他不合法项时拒绝整份建议。返回值没有稳定 ID，选用后仍按[建模流程](../../docs/模块/Schema.md#ai-辅助建模)逐项处理。

## PostgreSQL 空库迁移

默认或显式设置 `ONTOLOGY_METADATA_DB_DRIVER=mysql` 时，原有服务启动、管理员初始化和 MySQL 迁移流程保持不变。使用全新独立的 PostgreSQL 17.11 库时，设置 `ONTOLOGY_METADATA_DB_DRIVER=postgresql`，从本目录显式执行 `go run ./cmd/server -migrate`。通过 `ONTOLOGY_METADATA_POSTGRES_DSN` 提供专用地址，连接要求见[存储模块](../../libs/storage/README.md#显式注册-postgresql)。未提供地址或连接失败时直接退出，不会改用 MySQL。

空库迁移在一个事务中执行 14 项元数据 DDL 和 24 项身份 DDL，初始化注册控制行与登录限流密钥。重放时核对已有记录，不重置密钥。初始化失败则整批回滚，已迁移但初始化记录缺失时须检查恢复，禁止直接覆盖。参见[隔离复验](../../docs/开发指南.md#metadata-控制表迁移复验)。

[身份模块](identity/README.md#postgresql-浏览器会话验证)已单独完成 PostgreSQL 浏览器会话、账号管理、业务授权和外部连接验证。该迁移路径不复制已有定义、用户或会话。在 PostgreSQL 上按以下顺序启动。

1. 单独运行迁移命令。迁移和初始化管理员不可合并执行。
2. 首次使用时，配置与 MySQL 相同的服务凭据、OPA、Data、工作台来源及管理员环境变量，运行 `go run ./cmd/server -bootstrap-admin`。完成后移除初始化账号和密码变量。
3. 保持驱动、数据库地址及服务配置一致，运行 `go run ./cmd/server`。普通启动和管理员初始化都先在同一只读快照中核对全部 38 项迁移的标识、状态、校验和以及两条初始化记录。空库或记录不匹配时退出。检查不自动补表、重置限流密钥或修复迁移记录。

实际验证范围见[独立进程和 HTTP 联调](../../docs/帮助/performance.md#metadata-service)。另已验证[两种平台的 Data 独立进程](../../docs/帮助/performance.md#data-process)，Metadata 与 Data 分别连接自己的独立数据库。部署和恢复边界见[运维说明](../../docs/部署与运维.md#metadata-选择独立控制库)。

## 定义与发布双库测试

`NewHandler` 根据已验证的 Engine 使用 MySQL 或 PostgreSQL。连接池和事务共用相同的参数绑定规则，传入身份模块的策略检查复用当前事务。目录删除同时检查当前目录和草稿去向。继承族发现包含当前与草稿的祖先关系，组合归属检查只采纳当前启用的托管组合关系。保存查询引用的枚举被锁定时返回 HTTP 409 和 `enum_admission_busy`，释放锁后可重试。

[复验步骤](../../docs/开发指南.md#metadata-控制表迁移复验)涵盖两库的定义与发布处理器。离线存储搬迁工具仍仅支持 MySQL。参见[两轮分项数据](../../docs/帮助/performance.md#metadata-definitions)。

## Schema 与继承

单继承首批通过 `baseSchemaRef` 和 `abstract` 声明，保存及发布时产生带 `inheritedFrom`、`ancestorIds` 的完整有效快照；客户端仅编辑本地声明，不能覆盖派生字段。`GET /internal/schemas/{id}/family` 仅供有效服务身份及明确租户调用，返回当前生效根和后代，不向公开网关开放，也不授予业务查询权限。结构约束和当前迁移阻断见[Schema](../../docs/模块/Schema.md#单继承首批实施)与[定义生效与迁移](../../docs/发布与迁移.md#单继承的首批发布边界)。

本模块实现组织管理、五类定义草稿与当前态、名称解析、方向发现、与 Data 协作的持久发布操作，以及本地账号、会话和权限管理。身份及管理接口协议见 [identity](identity/README.md)，公共权限规则以[权限设计](../../docs/权限/权限设计.md)为主要说明；架构、组织及定义生效分别见[总体架构](../../docs/总体架构.md)、[组织与隔离](../../docs/组织与隔离.md)及[发布与迁移](../../docs/发布与迁移.md)。

`schemaFamilyMigrations` 能力及 `family-preview`、`family-publish`、`schema-family-publications/{id}` 状态/恢复接口提供[继承族安全追加](../../docs/发布与迁移.md#继承族安全追加)。若发布响应丢失，可使用 `GET /metadata/definitions/{id}/family-publication?planETag=...` 唯一定位原操作。完整子树及祖先摘要在租户锁内复核。全体有效快照、依赖和审计在一个事务内切换。新增显式迁移 `008_schema_family_publications`，不由启动或普通请求自动创建。

`schemaFamilyChanges` 区分 `safe-additions` 与[展示名/虚拟公式更新](../../docs/发布与迁移.md#继承族展示名与虚拟公式更新)的 `metadata-v1`。后者沿同一管理接口返回 `changeKind`，只传播根的本地声明差异；历史缺省清单保持原追加语义及摘要，无新控制表迁移。

`alteration-v1` 提供[整族普通字段无损扩型与索引字段切换](../../docs/发布与迁移.md#继承族无损扩型与索引字段切换)，正式登记及提交复核完整候选视图的影响。策略接纳检查持久族清单全部成员的受影响字段；普通单模型也覆盖类型变化及移除的在途引用。该种类不混合退役或删除。

`retirement-v1` 与 `removal-v1` 分别提供[普通字段退役和已退役列物理移除](../../docs/发布与迁移.md#继承族字段退役与物理移除)，沿原接口、清单和状态机恢复，无新控制表。删除须逐成员核对字段的全记录修改权。`inheritedDroppedFields` 由当前父链推导，保留原声明者，客户端可省略或精确回送，不能变成本地删除或复用已删ID。这两种kind不混合基类/抽象变化或复制回填，后续能力见下段。

`copy-v1` / `abstract-v1` 已分别验证：[复制](../../docs/发布与迁移.md#继承族逐成员复制回填)将一次性指令逐成员固定于私有清单，额外核对每成员来源字段全记录读取权；[抽象性质转换](../../docs/发布与迁移.md#继承族抽象性质转换)仅根切换，后代快照可以保持同摘要但完整参与授权/恢复。普通发布不因此放开基类/抽象直接修改。无新表或路由。

`reparent-v1` 提供[受控更换父类](../../docs/发布与迁移.md#继承族受控更换父类)。保存草稿后由服务端编译完整有效字段；`retainedDeclarations`保留旧来源字段/索引及永久删除ID，不能伪造或改成本地声明。预览与恢复核对完整移动子树和新旧祖先，返回已授权祖先角色/摘要，撤权后清空详情；Metadata一次切换全部移动定义、依赖及审计。新旧祖先结构预留释放前不能被另一迁移接管，失败沿原清单恢复。

帮助服务通过 `GET /metadata/help` 返回当前静态帮助目录摘要和AI可用状态，`POST /metadata/help/ask` 只接主动问题与该修订。当前会话/CSRF及交付前会话复核不放宽，返回本次检索中可精确核对的连续原文和小节；不读取业务定义/记录，不调用动作。未配置或故障保持普通帮助搜索，服务不保存对话。资料、预算和验证唯一见[帮助中心](../../docs/帮助中心.md)，独立provider变量见[模型服务](../../docs/模型服务.md)。

## 构建与运行

2026-12-17，托管 Link 定义支持 `composition`。正反向关系目录均返回该标记、[级联删除配置](../../docs/模块/Link.md#显式级联删除) `cascadeDeleteParts` 和本关系的[强制归属声明](../../docs/模块/Link.md#强制归属) `requiredOwner`。整体和部件按定义方向判断，见[托管组合归属](../../docs/模块/Link.md#托管组合归属)。

2026-11-15：公开 `GET /metadata/schemas/{schemaId}/links` 在原方向/基数目录中增加逻辑 `storageMode`（managed/junction/foreign_key）。它不返回数据源凭据、物理映射或授予关系写权；OntoApp据此排除不支持事务维护的关系。创建/删除及两端行权限仍由Data独立校验，详见[数据读写](../../docs/数据读写.md#6-对象和-link-一起保存)。

目录另提供 `hasStorageBinding`，用于区分已配置存储的托管 Link 与仅有定义的 Link。正向和反向条目的 `topology` 返回已生效的树或 DAG 类型，普通关系取空字符串。

正向和反向条目均提供 `hasProperties`，供文件导入筛除带属性的关系。字段详细信息及每项读写权限由 Data 按原接口返回。

本批增加默认平台Schema安全追加准入与Enum使用闭环。能力响应 `definitionUpdates=display-and-safe-additions`、`schemaMigrations={addFields:true,addIndexes:true,destructive:false}`、`enumReferences=true`；`callableRuntimes` 声明可保存的三语言，实际执行就绪仍以Execution能力接口为准，Metadata自身 `invocation=false`。新增属性/索引的准入和Data物理编译共用[追加校验](../../contracts/schema_migration.go)；完整范围、默认值及恢复规则见所属主要说明。能力 `schemaMigrations.fieldAlteration` 表示托管单表可进行限定的字段扩型、索引绑定切换与已退役普通列的物理删除，具体准入见[Schema](../../docs/模块/Schema.md#字段扩型索引切换与物理移除)。能力 `schemaMigrations.storedCalculation` 表示可为托管单表配置[同步存储计算属性](../../docs/模块/Schema.md#同记录同步存储与回填)。

属性持久化只接受 `enumId`；GET当前/草稿及授权最小调用签名可附加服务端解析的 `enumValues`、`enumEtag`。这些为只读派生元数据，客户端保存前须移除，服务器拒绝伪造上下文；原定义ETag不因只读展开变为业务版本。Enum更新对当前依赖默认值执行检查，实际编码/废弃规则唯一见[Enum](../../docs/模块/Enum.md#当前实现协议2026-11-08)。

内部 `POST /internal/metadata/saved-query-enums` 使用服务凭据、`X-Tenant-ID` 和 `{"enumIds":[...]}`。提供的枚举全部生效且可加锁读取时返回 204。Data 在保存查询的写事务内调用，详见[Enum 停用与恢复](../../docs/发布与迁移.md#enum-停用与恢复)。

能力 `storageRecovery` 允许拥有定义读取和发布权限的用户[核对与修复存储状态](../../docs/发布与迁移.md#核对与修复存储状态)。模型和关系编辑页可在停用或恢复中断后对齐当前定义与 Data 的访问状态。

本模块使用独立 `go.mod`，可以在 `GOWORK=off` 下构建。

```powershell
$env:GOWORK='off'
go test ./...
go vet ./...
```

启动入口读取以下环境变量；不要把凭据提交到 Git。

| 变量 | 用途 |
| --- | --- |
| `ONTOLOGY_MYSQL_DSN` | 本服务拥有的 MySQL 数据库连接，连接字符集使用 utf8mb4 |
| `ONTOLOGY_SERVICE_TOKEN` | Data/Metadata 内部通信凭据，至少32字节 |
| `ONTOLOGY_OPA_URL` | OPA 服务地址 |
| `ONTOLOGY_OPA_TOKEN` | 可选的 OPA 服务凭据 |
| `ONTOLOGY_DATA_URL` | Data 服务地址 |
| `ONTOLOGY_PUBLIC_ORIGIN` | 工作台允许的完整来源，默认 `http://127.0.0.1:5173`；须与浏览器实际地址一致 |
| `ONTOLOGY_AUTH_ISSUER` | OAuth 对外 issuer；本地 MCP 为 `http://127.0.0.1:18084`，须与网关配置一致 |
| `ONTOLOGY_MCP_RESOURCE` | 外部凭据绑定的资源，默认 `http://127.0.0.1:18084/mcp`，须与网关配置一致 |
| `ONTOLOGY_LISTEN` | 监听地址，默认 `127.0.0.1:18080` |
| `ONTOLOGY_TRUSTED_PROXY_CIDRS` | 可选的可信TLS终止代理网段，默认不信任；规则见[权限设计](../../docs/权限/权限设计.md#当前实现协议2026-11-07) |
| `ONTOLOGY_BOOTSTRAP_TENANT`、`ONTOLOGY_BOOTSTRAP_USERNAME`、`ONTOLOGY_BOOTSTRAP_PASSWORD` | 仅显式执行 `-bootstrap-admin` 时使用的初始租户及管理员账号 |

```powershell
# 显式迁移后退出；普通启动不创建平台表。
go run ./cmd/server -migrate
# 首次使用时配置上述三个 BOOTSTRAP 变量，再显式初始化空租户。
go run ./cmd/server -bootstrap-admin
go run ./cmd/server
```

仓库的 `scripts/start-dev.ps1` 会显式迁移并初始化本地管理员，首次生成的账号保存在忽略目录 `.cache/dev/admin.json`。重复启动及重复初始化不会覆盖已有账号或密码；首次登录后可在工作台修改密码。正常使用不需要手工签发或粘贴 Bearer 凭证。

## HTTP 入口

用户通过租户、用户名和密码登录，浏览器使用可撤销的 HttpOnly Cookie 会话；每次请求核对当前账号、有效期及角色。登录后的非安全方法请求，包括 POST 预览，必须发送匹配的 `Origin` 与 `X-CSRF-Token`，CLI 也须显式携带这两项；登录请求校验来源，不要求已有会话的 CSRF。会话与密码规则、吊销行为及管理接口详见 [identity](identity/README.md)。

定义管理使用整份定义的 `definition.read`、`definition.edit`、`definition.publish` 授权；组织管理使用 `organization.read`、`organization.edit`。Metadata 从数据库读取当前用户、角色绑定及已生效策略，向 OPA 提供受控运行时授权；不以示例静态授权替代当前账号策略。带行条件的定义管理授权返回422，不忽略条件继续访问。

| 方法和路径 | 用途 |
| --- | --- |
| `GET /healthz`、`GET /readyz` | 存活与数据库就绪探针 |
| `GET /metadata/capabilities` | 当前开放能力与限制；Schema双向模式、安全追加迁移、Enum引用及可保存源码语言 |
| `POST /metadata/auth/login`、`GET /metadata/auth/session`、`POST /metadata/auth/logout` | 账号登录、恢复当前会话及服务端注销 |
| `PUT /metadata/auth/password` | 核对当前密码、修改密码并旋转会话 |
| `GET/POST /metadata/auth/connections`、`DELETE /metadata/auth/connections/{id}` | 当前用户查看、创建和撤销个人外部连接；密钥仅在创建响应中返回一次 |
| `GET /.well-known/oauth-authorization-server`、`/oauth/authorize`、`/oauth/register`、`/oauth/token`、`/oauth/revoke` | OAuth 发现、PKCE 授权及撤销；具体方法和协议见 [identity](identity/README.md#外部连接与-mcp-oauth2026-11-08-已接入) |
| `POST /metadata/auth/oauth/preview`、`POST /metadata/auth/oauth/authorize` | 当前 Cookie 会话预览并决定外部应用授权，沿用 Origin 与 CSRF |
| `/metadata/admin/users`、`/metadata/admin/roles` | 当前租户的用户、启停、密码重置及角色管理 |
| `/metadata/admin/user-groups`、`/metadata/admin/user-groups/{id}` | 租户用户组、组角色及成员；列表/创建使用GET/POST，详情/更新使用GET/PUT，更新须带强If-Match |
| `/metadata/admin/policy`、`POST /metadata/admin/policy/publish` | 权限策略草稿及显式生效 |
| `POST /metadata/admin/simulate`、`GET /metadata/admin/audit` | 策略试算及最近200条审计；审计响应声明 `hasMore` |
| `POST/GET /metadata/categories` | 创建和分页读取分类 |
| `POST/GET /metadata/groups` | 创建和分页读取分组；读取指定 categoryId |
| `POST /metadata/definitions` | 创建定义及首份草稿，返回服务端生成的定义/字段 ID |
| `GET /metadata/definitions` | 默认分页读取已生效定义；`view=draft` 发现未发布草稿，支持 categoryId、kind |
| `GET /metadata/definitions/{id}` | 读取当前定义；只有草稿的对象返回404 |
| `GET /metadata/definitions/{id}/dependencies?view=current\|draft` | 查看所选视图的直接引用与当前/草稿引用方；逐项授权的逻辑摘要，不读取实例或开放生命周期写操作 |
| `GET/PUT /metadata/definitions/{id}/draft` | 读取/保存草稿；PUT 必须带强 If-Match |
| `DELETE /metadata/definitions/{id}/draft` | 按草稿强 If-Match 放弃已生效定义的修改，成功返回 204。详见[草稿撤销协议](../../docs/发布与迁移.md#放弃已生效定义的修改草稿) |
| `POST /metadata/definitions/{id}/preview` | 预览草稿，缺少草稿时预览当前；显式来源会读取实时目录、验证映射并编译对应计划，不创建发布操作、修改源库或占用发布状态 |
| `POST /metadata/definitions/{id}/publish` | 按草稿强 If-Match 生效，或恢复同一持久操作 |
| `GET /metadata/publications/{id}` | 核对操作状态及恢复进度 |
| `GET /metadata/resolve?category=分类名&name=定义名&kind=schema` | 中文名称解析；kind 可选 |
| `GET /metadata/schemas/{id}/links` | 发现正反方向，按 Link ID 与 direction 定位 |
| `GET /metadata/callables`、`GET /metadata/callables/{id}` | 按当前调用权限发现最小 Action/Function 签名，不返回源码或私有实现 |

`GET current`、`GET draft` 和 `GET resolve` 是内部服务凭据唯一可访问的业务路径；必须同时提供 `X-Tenant-ID`。精确草稿读取供Execution试运行，Execution独立复核真实调用者的编辑与调用权限；服务凭据不能编辑、发布或替代普通用户发起计算。内部身份核对及权限决策分别通过受服务凭据保护的 `/internal/identity/session`、`/internal/authorization/decision` 提供给Data/Execution。JSON `etag` 为裸并发凭证，HTTP `ETag` 和 `If-Match` 使用双引号包围凭证。

MCP 外部 Bearer 仅开放受限发现、查询和当前纯计算路由，每次由身份服务恢复真实用户并核验范围，继续执行业务权限。`POST /internal/metadata/query-directory` 是 Data 使用的窄内部目录桥，同时校验服务凭据和真实调用者；它不授予外部凭据读取完整定义、源码或物理映射的权限。外部认证协议见 [identity](identity/README.md#外部连接与-mcp-oauth2026-11-08-已接入)，客户端配置见 [MCP 服务](../mcp/README.md)。

Function/Action正文支持`sideEffects=dataWrite`及`dataWrite:[{schemaId,operations}]`。声明1～32个不同的同租户已生效Schema，每项1～4种基本操作create/update/delete/upsert，SDK bulk使用同一基本操作范围；保存时按Schema和操作排序，草稿保存与发布分别检查引用并登记依赖。none/externalWrite不接受写入声明，externalWrite源码不可执行；绑定Action须与Function副作用及写入范围完全相同。已生效 dataWrite 可更新源码、收窄旧声明或重绑对象字段，见[调用字段迁移](../../docs/模块/Function.md#调用字段迁移)。MCP最小调用发现始终仅公开纯计算实现，不能通过发现或外部Bearer调用dataWrite。源码、编辑器及SDK规则唯一见[Function](../../docs/模块/Function.md#声明范围的事务写入2026-11-08)，本服务不执行脚本或提交业务事务。

普通业务目录另使用 `POST /internal/metadata/business-directory`，同时校验服务令牌、原始Cookie/MCP会话及当前instance.query，不要求definition.read/organization.read；此内部响应含Data裁剪所需的私有定义，不得直接公开。Metadata.Config.SessionChecker须显式接入权威身份服务，未配置拒绝；实际DTO见[business_directory.go](../../contracts/business_directory.go)，公开目录/表单见[Data](../data/README.md)，授权与裁剪边界唯一见[权限设计](../../docs/权限/权限设计.md#当前实现协议2026-11-07)。

组织及定义列表默认100条、最多200条，使用返回的 `nextCursor` 作为下一次 `after`。这与 Data 的查询游标分别处理。

定义依赖查看是独立的有界快照，不采用上述目录分页。能力声明 `dependencyImpact=direct-definitions`，公开结构为[dependency_impact.go](../../contracts/dependency_impact.go)；范围、原因码、预算和拒绝语义唯一见[直接定义依赖查看](../../docs/发布与迁移.md#直接定义依赖查看2026-11-16已实现)。实现从同一租户只读事务快照中的当前/草稿计算引用，不用仅维护当前态的af_meta_dependencies推断草稿；不返回完整定义或隐藏对象计数，交付前逐项复核read/edit。纯计算 Action 和 Function 支持停用与恢复预览。路径、权限和预检范围见[已支持的停用与恢复预览](../../docs/发布与迁移.md#已支持的停用与恢复预览)。

Link 增加可选 `storageBinding`：支持平台托管关联表、同外部数据源关联表和外键映射，字段及边界统一见 [Link](../../docs/模块/Link.md#当前关系数据库实现2026-11-07)。保存及发布均核对两端为同租户已生效 Schema、映射形状及同源约束，Data 继续核验真实表列和索引。已生效无绑定 Link 允许一次性追加绑定并通过同一 prepare/activate 流程生效；之后绑定、端点和基数不可修改。无绑定仍仅为定义，发布不会自动生成关系事实。方向发现接口返回定义与方向，实际邻接数据由 Data 的 `QuerySpec.via` 执行。

属性协议支持独立的 `longtext` 类型，单字段上限为 4 MiB 解码后 UTF-8 字节，`text` 仍为 65535 字节；Metadata 校验两类文本默认值，拒绝普通索引及唯一索引。符合条件的普通文本属性可声明[全文索引](../../docs/数据查询/全文检索.md)，Data 的实际存储和请求预算见 [Data 服务](../data/README.md)。Metadata 定义与身份管理 JSON 请求体仍为 1 MiB，因此定义中默认值和权限行条件还受管理请求总预算约束；正文应通过 Data 实例接口读写。既有属性从 `text` 改为 `longtext` 仍触发结构变更拒绝，不能通过草稿保存或展示修改绕过迁移边界。

Schema 的 `storageBinding` 声明主数据源、命名空间、表、稳定标识列及可选租户列；每个属性的 `mapping` 声明来源和物理列，跨表/跨源另外声明唯一关联键。Metadata 归一继承的绑定信息、保持稳定字段ID，并拒绝同来源列重复、关联键不一致及跨来源索引；Data 在预览、发布和执行时重新校验实际目录、类型、租户范围及唯一键。连接配置与密码仅由Data持有，定义中不保存凭据，来源配置协议见[数据源](../../docs/数据源.md)，模型语义统一见[Schema](../../docs/模块/Schema.md#2-建模方向与预览)。

Action 正文支持可选 `targetSchemaIds` 数组，为动作详情和 Schema 详情的关联发现保存最多32个同租户已生效 Schema 稳定 ID；空数组或省略表示未关联，不表示对所有 Schema 生效。保存草稿及发布均校验目标类型与状态，发布将目标写入当前依赖；已有 Action 可经草稿/发布修改这一关联，签名、实现和副作用仍保持原有变更限制。Function 不接受该字段。关联仅是定义元数据，不授予执行或实例权限，详细规则以 [Action](../../docs/模块/Action.md#当前对象关联协议2026-11-07) 为主要说明。

Function与直接源码Action支持可选`runtime`内联Python、JavaScript、Go实现，字段及参数规则以[Function](../../docs/模块/Function.md)为主要说明。保存校验语言、源码预算、入口、超时与副作用及写入范围声明，不在Metadata执行、编译或解析源码；runtime与artifactRef或其他Function引用不能并存。Action也可绑定同租户已生效Function，发布校验双方中文参数签名、副作用及写入范围；Function重发布还检查当前引用它的Action。已生效Function/直接源码Action可经草稿发布修改源码语言、入口及超时，签名、副作用、写入范围和实现模式继续受结构限制。Metadata仍不执行用户代码，能力中的`invocation:false`只描述本服务，真实运行及Go源码工具可用性通过[Execution](../execution/README.md)查询。

Function与Action的`testCases`随定义草稿保存，最多10项、总JSON最多64KiB；名称最多80个Unicode字符且不重复，输入仅使用声明参数稳定ID与相应标量传输格式。样例可部分填写，运行时由Execution检查必填和默认值。已有定义可经草稿/发布修改样例；该编辑不改变可执行签名或调用授权，发布后样例按定义读取权限可见。草稿试运行使用已保存ETag，不写当前态；源码诊断与运行记录由Execution负责。

定义目录的 `view` 只接受 `current` 或 `draft`，未提供时保持读取当前态。草稿视图只返回实际有草稿的对象，包括从未生效的定义和生效后重新编辑的草稿；结果 `status` 为 `draft`，内容与 ETag 均来自该草稿。草稿目录同时检查全局及逐对象的 `definition.edit` 授权，当前目录保持 `definition.read` 授权；无权对象不会成为续页标记。目录仅用于当前身份可管理内容的发现，不将拥有当前定义读取权限等同于拥有草稿编辑权限。

## 测试与当前限制

默认存储迁入专用来源使用[独立离线工具](../../tools/storage_relocation/README.md)，不通过普通 HTTP 发布重绑。Metadata 提供固定清单的只读校验、整批当前定义及发布证据事务提交和提交后核验；Data 独立负责物理复制及 gate，协调器在两侧验证完成后才激活。完整范围、停机要求、拒绝条件与恢复规则统一见[默认存储迁入专用源](../../docs/发布与迁移.md#默认存储迁入专用源2026-11-07)，普通草稿与发布的绑定限制不因此放宽。

`go test ./...` 覆盖名称归一、定义/类型校验、身份隔离、错误关闭、并发凭证及 Data 操作确认。设置 `METADATA_TEST_DSN` 可运行真实 MySQL 测试，显式应用本模块迁移，并以随机租户验证生命周期、失败恢复、outbox 去重、中文名称多轮往返修改、同操作并发恢复和结构变更拒绝；测试不会删除既有数据。

对象关联回归 `TestMySQLActionTargetsLifecycleAndIsolation` 使用真实 MySQL Metadata 存储及隔离 Data 确认接口，覆盖 Action 关联创建、生效、ETag 冲突、跨租户/未生效/错误类型目标拒绝、发布前再次校验、目标变更及解除关联；测试只清理本次生成的随机租户。该用例不代表 Action 业务执行或 Data 实例写入已验收。

2026-11-08事务写入批次已在临时独立MySQL库运行`go test -count=1 ./...`及`go vet ./...`通过，含Metadata与identity真实MySQL/OPA测试。`TestMySQLPythonPublicationAndActionBinding`增加dataWrite Function、等范围绑定Action及源码重发布，拒绝错误类型与不存在的Schema引用；单元覆盖声明规范化、依赖、范围结构锁、三语言及MCP发现过滤。发布用例的Data确认接口使用隔离HTTP模拟，实际Data事务和三语言容器执行分别见项目总览。

2026-11-07 的 `TestMySQLDefaultStorageRelocationAtomicityAndEvidence` 已通过真实 MySQL 定向验证，覆盖固定旧定义、整批原子提交及幂等证据，以及草稿、未恢复发布、绑定依赖、来源摘要变化、混合新旧态和证据篡改的拒绝；后续合法 Link 绑定不使已完成迁移证据失效。个人知识库实际迁移及只读核对见[场景记录](../../docs/应用场景/个人知识库.md#配置复核与专用来源迁移当前)，不据此宣称自动恢复或生产迁移验收通过。

设置 `IDENTITY_TEST_DSN` 运行身份管理的真实MySQL生命周期测试，额外设置 `IDENTITY_TEST_OPA_URL` 可连接真实OPA。用户组、会话吊销、策略草稿/生效、审计、登录限流及并发管理员保护的验证入口和结果见[identity](identity/README.md)与项目总览。管理员标记只开放租户内管理，不自动授予业务数据权限；初始管理员通过显式角色获得业务授权。当前提供本地账号、平面用户组和受限角色策略；外部身份目录、组嵌套、委托管理、逐行掩码和完整调用授权仍未交付。

发布操作身份独立于候选内容摘要：A→B→A 的最后一步创建新操作，只有候选已与当前内容相同时才清理相同草稿并幂等返回已有成功操作。并发重试按持久阶段推进，较早网络请求的迟到失败不能覆盖已提交或成功状态。

五类定义支持通过草稿及发布移动分类和分组。当前定义的停用、恢复与受控删除范围见[定义生效与迁移](../../docs/发布与迁移.md#受控删除lc-03)。除上述Function runtime更新、Action对象关联与无绑定Link首次追加绑定外，无显式来源绑定的已生效定义仍只接受保留身份的展示修改；显式来源模型额外允许保留已有绑定、类型与约束的可空属性及索引追加，由Data继续校验实时来源。`schema_2_db`以Schema生成安全追加计划，`db_2_schema`以数据库目录为准验证已有列，不反向更改源结构。模式、主绑定、已有属性物理映射、类型与约束不能借追加接口改写。外部源当前支持读取及跨来源投影，实例组合写入明确拒绝；PostgreSQL数据源不表示Metadata平台存储已支持PostgreSQL。outbox当前仅持久记录，没有消费者。发布故障须通过同一接口和已保存的并发凭证显式恢复；跨服务自动恢复及进行中操作的即时撤权尚未验收。
## 定义停用与恢复

五类定义按能力接口公布的范围开放停用与恢复。Enum 由 `enumLifecycle=true` 声明，正式停用复查当前定义、草稿及 Data 保存查询引用。权限、状态和并发约束见[定义生效与迁移](../../docs/发布与迁移.md#enum-停用与恢复)。

### 账号提及目标校验

内部服务调用 `POST /internal/identity/mention-targets`，提交 `actor` 和最多 20 个去重的 `targetIds`。接口使用服务凭据，调用方从可信会话取得 actor。成功返回 204，目标不可提及时整批返回 403。校验复用账号提及目录的同租户、启用状态和共享组规则。该接口只确认账号范围，记录读取权限由 Data 单独校验。

隔离 MySQL 验证管理员、共享组成员、未启用共享目录、停用组及跨租户拒绝。Metadata 测试及构建通过。

端点关系目录通过 `includeContexts=true` 包含具备上下文模型读取权限的拓扑关系。定义约束见[Link](../../docs/模块/Link.md#业务上下文内的拓扑)。
