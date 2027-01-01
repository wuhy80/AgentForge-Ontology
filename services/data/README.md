# Data 服务

平台存储默认使用 MySQL，也可为新建的独立库显式选择 [PostgreSQL 17.11](#postgresql-独立进程)。无 `storageBinding` 的默认 Schema 保留有类型实体表、受控发布、八种内置写操作和单Schema QuerySpec；显式绑定的数据源增加 `schema_2_db` / `db_2_schema`、MySQL/PostgreSQL 连接目录及按唯一键聚合的跨来源属性投影。Data 支持 PostgreSQL 外部来源，另有独立的[平台空库迁移](#postgresql-平台空库迁移)。服务通过 Metadata HTTP 接口核对会话、获取当前授权及读取权威当前定义，不读取 Metadata 私有表。本地账号和会话协议见 [Metadata identity](../metadata/identity/README.md)，公共权限规则见[权限设计](../../docs/权限/权限设计.md)；连接配置见[数据源](../../docs/数据源.md)，建模及映射规则以[Schema](../../docs/模块/Schema.md)为主要说明，查询规则仍见[数据读写](../../docs/数据读写.md)及[DataSet](../../docs/数据查询/DataSet.md)。

## PostgreSQL 平台空库迁移

默认及 `ONTOLOGY_DATA_DB_DRIVER=mysql` 仍沿用 MySQL。仅在新建的独立 PostgreSQL 17.11 测试库上，设置 `ONTOLOGY_DATA_DB_DRIVER=postgresql` 和 `ONTOLOGY_DATA_POSTGRES_DSN`，在本目录运行 `go run ./cmd/server -migrate`。专用连接配置见[存储模块](../../libs/storage/README.md#显式注册-postgresql)。缺少专用连接配置或指定未知驱动时拒绝继续，不回落到 MySQL。

PostgreSQL 平台迁移共 57 项，包含 34 张控制表、相应索引和[全文分词函数](../../docs/数据查询/全文检索.md#postgresql-托管单表)，逐项登记校验和。第 57 项 `data_048_managed_bigrams` 只在显式迁移时创建函数，重放时核对实现。已登记且校验一致的操作可重放，遇到冲突会回滚同批变更。该路径不创建业务模型的实体或关系表，不初始化外部来源，也不复制存量数据。参见[本机隔离复验](../../docs/开发指南.md#data-平台控制表迁移复验)和[手册数据](../../docs/帮助/performance.md#data-fulltext-migration)。

## PostgreSQL 独立进程

完成[显式迁移](#postgresql-平台空库迁移)后，保留相同的驱动和专用连接配置。按下文配置 Metadata 地址、服务密钥及独立游标密钥，在本目录运行 `go run ./cmd/server`。建立连接和启动自检共用 15 秒期限。自检复用[就绪检查](#data-平台能力发现与就绪检查)的只读核对，未通过时进程退出，不开始监听，也不启动快照、通知、阶段计算、CSV 导入或审批催办工作器。启动和业务请求均不执行平台迁移。

2026-12-26，已在本机隔离环境用真实 OPA、Metadata 和 Data 验证[双库进程启动和重启](../../docs/帮助/performance.md#data-process)，两服务分别使用同种驱动的不同库。覆盖登录、发布、写入、子类型读取、整族追加、字段授权与注销。另见[运行路径复验](../../docs/帮助/performance.md#data-runtime)，包括权限对象取值、执行当前记录、物理映射、邻域与关系汇总。目录、表单和查询绑定按平台支持的模型及关系形状校验，托管表单还复查存储就绪状态以决定写提示。

PostgreSQL 平台支持[托管全文检索与重建、外部 MySQL 单表全文检索](#全文检索入口)，并可显式配置[语义检索及问答](#语义检索与知识问答)。普通单表来源可按模型[显式初始化写入](#映射单表的显式写初始化)。其余平台差异见下节。此处不涉及已有库转换、线上部署或生产恢复。

## Data 平台能力发现与就绪检查

2026-12-26，`GET /data/capabilities` 在 PostgreSQL 平台按实际驱动返回 `backend=postgresql`。保留顶层键和类型，模型写能力仍需逐项查询。[数据质量扫描](../../docs/数据质量.md#数据质量扫描双库复验)已在两种平台复验，`dataQuality` 返回 `true`。外部映射支持[跨来源只读投影](../../docs/模块/Schema.md#属性跨源映射2026-11-07-已确认)，返回 `crossSourceProjection=true`、`maxMappedTables=8`。写入限显式初始化的单表，关系声明 `managed`、`junction` 和 `foreign_key`。`mappedLinkOperations=["query"]`、`mappedRelationFilter=true` 适用于[同源单表映射关系](../../docs/模块/Link.md#postgresql-平台同源外部关系)及[跨来源关联表](../../docs/模块/Link.md#postgresql-平台跨来源关系)。托管模型开放 `schemaInheritance`、`subtypeQueries` 和 `schemaFamilyMigrations`，`schemaFamilyChanges` 列出[八类变更](../../docs/发布与迁移.md#postgresql-继承族迁移)。两种平台声明相同的有界跨来源关系查询能力和预算。语义检索与知识问答按各自的服务配置返回能力。映射及多目标 CSV、保存查询快照仍要求同时配置引擎和会话校验器。能力查询需要当前身份，不代替业务操作的逐次授权。

`GET /healthz` 只表示进程可响应。`GET /readyz` 在 2 秒预算内检查连接。PostgreSQL 还在同一只读快照中检查 public 下的 34 张持久普通控制表及迁移日志表，核对分词函数实现，要求 Data 迁移 ID 集合、状态与校验和匹配当前清单。其他服务的记录不影响结果。异常只返回 503 和 `not_ready`，不返回数据库诊断，不创建或修复任何表。此检查不核对每个列、索引、约束、业务表或来源连通性。MySQL 维持既有连接检查。

两库[专项](../../docs/开发指南.md#data-平台能力发现与就绪检查)使用临时测试库，见[实测数据](../../docs/帮助/performance.md#data-capabilities)。

## 数据源登记双库复验

数据源配置仓储已按平台库选择参数绑定、租户与专属目标锁、引用检查及兼容性信息写回。平台库驱动与来源驱动分别选择。MySQL 26.7.0 和 PostgreSQL 17.11 的四种组合通过了[独立测试](../../docs/开发指南.md#数据源登记双库复验)。本专项使用 HTTP 处理器和真实库。见[耗时与并发结果](../../docs/帮助/performance.md#data-registry)。

## 保存查询与共享快照双库复验

[后台刷新](saved_snapshot_worker.go)在两个平台库通过实际轮询、并发领取、撤权、分批清理和损坏参数恢复复验。全局队列测试仅在空的专用临时库运行。见[开发指南](../../docs/开发指南.md#共享查询快照后台刷新复验)及[手册](../../docs/帮助/performance.md#data-snapshot-worker)。

已在 MySQL 26.7.0 和 PostgreSQL 17.11 验证模板保存、强更新条件、列表筛选、原子字段替换、组共享、定义引用检查和用户配额。快照覆盖订阅存储、租约接管、过期清理和撤权处理。测试使用真实数据库和模拟身份，快照的成功结果直接传入持久化层。[复验命令](../../docs/开发指南.md#保存查询与共享快照双库复验)和[各轮耗时](../../docs/帮助/performance.md#data-saved)分别记录。

## PostgreSQL 托管表首次发布

[发布处理器](postgres_publication.go)已通过 PostgreSQL 17.11 新库的首次发布、激活及原操作重试测试。[建表计划](postgres_managed_ddl.go)与[物理目录复核](postgres_managed_catalog.go)共用同一表结构描述。规则见[定义生效与迁移](../../docs/发布与迁移.md#postgresql-托管表首次发布)。[隔离测试](../../docs/开发指南.md#postgresql-托管表首次发布复验)使用模拟 Metadata 和真实数据库。[手册](../../docs/帮助/performance.md#data-managed)记录各轮耗时。

## PostgreSQL 托管单表退役与移除

[变更计划](postgres_retirement_plan.go)分开处理标记退役和物理删列，预览与准备均检查依赖。适用范围、锁及回滚边界见[定义生效与迁移](../../docs/发布与迁移.md#postgresql-托管单表退役与移除)、[复验命令](../../docs/开发指南.md#postgresql-托管单表退役与移除复验)与[手册](../../docs/帮助/performance.md#data-retirement)。

## PostgreSQL 托管单表扩型与索引切换

[变更计划](postgres_alteration_plan.go)与追加共用发布事务。Data 的 PostgreSQL 连接池使用 `postgresql.RegisterDynamicSchema`，允许已连接的读取方在扩型后重新确认列类型。范围及限制见[定义生效与迁移](../../docs/发布与迁移.md#postgresql-托管单表扩型与索引切换)、[专项复验](../../docs/开发指南.md#postgresql-托管单表扩型与索引切换复验)和[实测耗时](../../docs/帮助/performance.md#data-alteration)。

## PostgreSQL 托管单表安全追加

[追加计划](postgres_addition_plan.go)和[存量预检](postgres_addition_preflight.go)用于已发布的托管单表。发布事务和实际边界见[定义生效与迁移](../../docs/发布与迁移.md#postgresql-托管单表安全追加)。[专项复验](../../docs/开发指南.md#postgresql-托管单表安全追加复验)包含发布记录更新失败和四路并发恢复。见[实测耗时](../../docs/帮助/performance.md#data-addition)。

## 托管单模型读取双库复验

[单模型读取](../../docs/数据查询/DataSet.md#托管平台双库读取)在 MySQL 26.7.0 和 PostgreSQL 17.11 通过 HTTP 处理器及真实平台业务表验证。覆盖详情、投影、筛选、续页、聚合、保存查询执行及共享快照刷新和撤权。直接装入合成数据，未通过公开写入接口建数。见[隔离复验](../../docs/开发指南.md#托管单模型读取双库复验)和[手册数据](../../docs/帮助/performance.md#data-reads)。

## 托管记录写入双库复验

[单模型写入与历史恢复](../../docs/数据读写.md#托管记录双库写入)通过双库处理器验证。覆盖单条及批量创建、修改、删除和 upsert、幂等回放、历史、恢复、关注与提及通知。见[隔离复验](../../docs/开发指南.md#托管记录写入双库复验)和[分项用时](../../docs/帮助/performance.md#data-write-details)。

## 托管关系读取双库复验

[托管关系查询](../../docs/数据查询/DataSet.md#托管关系双库读取)通过本机真实平台库验证。覆盖双向导航、事实列表、可见邻居筛选、关联行和分组聚合。见[隔离复验](../../docs/开发指南.md#托管关系读取双库复验)和[分项耗时](../../docs/帮助/performance.md#data-relation-details)。

## 托管关系写入双库复验

[关系写入](../../docs/模块/Link.md#托管关系双库复验)已用处理器及实际关系表验证建立、属性替换、删除、有效时间修订、有序范围编辑和上下文防环。见[隔离复验](../../docs/开发指南.md#托管关系写入双库复验)及[测试数据](../../docs/帮助/performance.md#data-edges)。

## 托管对象与关系事务双库复验

同一平台库内的对象、关系、历史、事件和回执已通过[双库事务](../../docs/数据读写.md#托管对象与关系双库事务)处理器验证。包括同键并发、跨模型引用、关系替换、保存点回滚和撤权后的重放限制。见[复验入口](../../docs/开发指南.md#托管对象与关系事务双库复验)与[分项用时](../../docs/帮助/performance.md#data-transaction-details)。

## 组合归属双库复验

[组合归属](../../docs/模块/Link.md#组合归属双库复验)已覆盖普通和强制归属、跨关系冲突及混合事务转移。PostgreSQL 另验首次发布及归属漂移拒绝。见[复验入口](../../docs/开发指南.md#组合归属双库复验)和[实测数据](../../docs/帮助/performance.md#data-composition)。

## 级联删除双库复验

[显式级联删除](../../docs/模块/Link.md#级联删除双库复验)已验证两库的预览、确认、回执及分批恢复。PostgreSQL 在租户发布记录与实际引用之间交叉检查约束，普通删除仍受外键限制。见[验证命令](../../docs/开发指南.md#级联删除双库复验)和[手册实测](../../docs/帮助/performance.md#data-cascade)。

## 运行与迁移

2026-12-13 新增[记录变更历史](../../docs/数据读写.md#记录变更历史2026-12-13)，须先显式执行 `042_data_record_history`。平台创建、更新、删除与历史证据同事务提交；来源映射尚不支持。`GET /data/capabilities` 的 `recordHistory/recordHistoryRestore` 声明接口能力，实际读取和恢复仍按当前行列权限校验。存量记录不回填虚构历史，留存策略与数据范围以主说明为准。

本批默认平台MySQL新增[安全追加迁移](../../docs/发布与迁移.md#默认平台schema安全追加2026-11-08)，已有模型可追加可空/合法默认值属性及普通/唯一索引。必须先显式执行平台迁移 `010_data_schema_migrations`；已有字段/索引的变更和删除仍拒绝，普通启动、预览和业务请求不创建平台控制表。原操作重试核对部分DDL并恢复，新字段回填事务轮换已有行ETag，旧并发凭证与旧回执不能绕过当前模型。

随后新增[个人保存查询](../../docs/数据查询/DataSet.md#个人保存查询2026-11-08本批实现)与[公共单模型聚合](../../docs/数据查询/DataSet.md#公共单模型聚合2026-11-08本批实现)。保存目录需显式执行Data迁移 `011_saved_query_owners`、`012_saved_queries`，普通请求和启动不补表。实际契约为[aggregate_query.go](../../contracts/aggregate_query.go)、[saved_queries.go](../../contracts/saved_queries.go)，预算由capabilities声明；源码尚未部署，不自动迁移现有业务库。

2026-11-16补齐[INNER Link查询复用](../../docs/数据查询/DataSet.md#inner-link查询复用2026-11-16已实现)：公共query/bind、私有模板、SQL模板编译及TypeScript SDK复用既有rows执行器。关联逻辑绑定只读定义和当前授权，不打开业务源/物理目录；执行仍逐节点及逐Link重新检查。复用原保存表和路由，无新增迁移，源码未部署。

Schema字符串属性可引用同租户当前Enum；业务目录、表单及查询结果只为可见字段提供 `enumId/enumValues/enumEtag`。新写/默认值、旧废弃值保留、分页依赖及来源边界见[Enum实际协议](../../docs/模块/Enum.md#当前实现协议2026-11-08)，不把平台Enum支持推断为任意来源或任意类型写入已经认证。

本模块是独立 Go module；在 `GOWORK=off` 下构建。配置环境变量后，先显式执行平台迁移，再启动服务：

```powershell
$env:GOWORK = 'off'
go run ./cmd/server -migrate
go run ./cmd/server
```

所需配置为 `ONTOLOGY_MYSQL_DSN`、`ONTOLOGY_METADATA_URL`、`ONTOLOGY_SERVICE_TOKEN`、`ONTOLOGY_CURSOR_SECRET`；服务及游标密钥须各不相同且至少32字节。Data 通过 Metadata 的内部身份及决策接口使用当前权限，不需要用户签名密钥或直接配置 OPA；OPA 地址及可选凭据由 Metadata 持有。默认仅监听 `127.0.0.1:18081`，可用 `ONTOLOGY_LISTEN` 配置。服务启动不会自动迁移数据库；也没有绕过当前授权的允许全部模式。

经HTTPS反向代理部署时可设置 `ONTOLOGY_TRUSTED_PROXY_CIDRS`，默认不信任转发头；实际对端、Host、Origin及CSRF规则见[权限设计](../../docs/权限/权限设计.md#当前实现协议2026-11-07)。

使用显式数据源时另配置独立且至少32字节的 `ONTOLOGY_DATA_SOURCE_KEY`，用于绑定租户及源身份的 AES-GCM 凭据加密。密码只写入，更新省略密码保留原值，显式空字符串清空，响应只返回 `passwordSet`。缺少密钥不影响旧默认存储启动，但源配置及解密明确拒绝。新增平台迁移也必须显式执行，普通请求与服务启动不建平台表；保存数据源或预览不执行目标 DDL。

外部来源连接须由部署方配置 `ONTOLOGY_SOURCE_NETWORK_RULES` 的CIDR或精确域名、端口及TLS允许范围，未配置默认拒绝全部；新来源默认验证完整证书。DNS及逐连接检查、已有回环知识库兼容配置统一见[数据源安全](../../docs/数据源.md#凭据与连接)，租户输入不能修改平台允许范围。专用 CA 与 cloudcheck 见[云数据库直连](../../docs/数据源.md#云数据库直连)。

MySQL 需要支持 `utf8mb4_0900_bin` 排序规则及 16KiB 页的 InnoDB；当前集成验证使用 MySQL 26.7.0。实体表显式使用 `ROW_FORMAT=DYNAMIC`，UUID 列使用 ASCII，租户键使用二进制类型，物理列由稳定 field ID 派生，业务名称不进入 SQL 标识符。建模预检限制最多 100 个属性、32 个索引，保守核算 60000 字节逻辑行及 7000 字节页内预算，不支持的页大小在关闭 gate 前拒绝。表内值保留真实类型，`int64`、`decimal` 在 JSON 中使用字符串，时间使用带时区的 RFC 3339 字符串并精确到微秒；超出范围或精度会拒绝。

当前字段类型为 `string`、`text`、`longtext`、`uuid`、`int64`、`decimal`、`boolean`、`timestamp`。`string` 最多 255 个字符；`text` 保持最多 65535 个 UTF-8 字节；独立的 `longtext` 映射 MySQL `LONGTEXT`，单字段最多 4 MiB（4194304 个解码后的 UTF-8 字节）。两种文本均保留换行、空字符串及显式允许的 `null`，超限拒绝，不截断或自动转换。`text`、`longtext` 不支持普通/唯一索引和排序；可投影及使用类型化比较、集合、空值和字面前缀筛选。单字段全文索引与检索按[全文检索](../../docs/数据查询/全文检索.md)的范围显式配置。已有 `text` 改为 `longtext` 属于结构变更，当前不提供自动扩列迁移。

Data 的 JSON 请求体最多 8 MiB（8388608 字节），包括字段名、JSON 转义及其他字段，超限返回 HTTP 413 / `request_too_large`。单字段预算与整份请求预算同时生效；多字段或大量转义可能先触发请求预算。`GET /data/capabilities` 返回 `dataTypes`、`maxTextBytes`、`maxLongTextBytes` 和 `maxRequestBytes`。Metadata 定义及身份管理请求仍使用各自的 1 MiB 请求预算，不能把长正文作为大默认值或大行条件绕过管理接口预算。

## 已实现接口

[数据质量](../../docs/数据质量.md)提供条件校验、组合重复检查、异常分页和可选写入阻断。配置随当前 Schema 发布，无新增控制表迁移；只对平台和单主表映射执行质量扫描，具体范围与权限见主说明。

| 接口 | 行为 |
| --- | --- |
| `GET /healthz`、`GET /readyz` | 进程及数据库连接探针 |
| `GET /data/capabilities` | 返回当前实际开放能力及限制 |
| `GET /data/schemas/{schemaId}/quality` | 当前可用质量规则和安全字段目录，仅含全部依赖字段可读的规则 |
| `POST /data/schemas/{schemaId}/quality/check` | 默认50、最多100条逐批检查；异常列表及续页，重复检测覆盖完整授权域 |
| `GET /data/sqlite-sources`、`/{id}/tables`、`/{id}/preview?table=...` | 部署方通过 `ONTOLOGY_SQLITE_SOURCES` 登记租户专属文件，管理员只读浏览。完整路由和预算见 [SQLite 在线只读浏览](../../docs/数据源.md#sqlite-在线只读浏览) |
| `GET/POST /data/sources`、`GET/PUT /data/sources/{id}` | 管理员维护租户数据源；PUT 必须强 If-Match；`view=select` 提供模型作者可选摘要 |
| `GET /data/sources/{id}/overview` | 当前租户管理员读取真实基础信息及带可用性/范围/口径的指标，数值按字符串返回；完成后复核当前会话、管理员及来源配置ETag，实际统计口径见[数据库管理工作台](../../docs/数据源.md#数据库管理工作台2026-11-08已确认) |
| `GET /data/source-versions` | 管理员或模型作者读取服务端版本系列和supported/pending状态 |
| `POST /data/sources/test`、`POST /data/sources/{id}/test` | 管理员测试连接与兼容状态；已有源可提交完整表单及If-Match并复用省略密码，空体/null沿用已保存配置测试 |
| `GET /data/sources/{id}/tables`、`GET /data/sources/{id}/tables/{table}` | 只读表、列及索引目录，可选namespace；表列表批量返回可选字段/主键列计数，列详情可返回默认值和注释，展示描述不改变结构签名。索引目录的 `lookupDisabled: true` 表示该索引当前不可用于查找，此状态计入结构签名 |
| `POST /data/sources/{id}/query` | 当前租户管理员携带来源配置If-Match及`SourceQuery{sql,limit?}`查询专属来源；有界单表SELECT或固定排行模板，返回`SourceQueryResult`。实际语法、限额及共享来源拒绝规则见[数据源配置](../../docs/数据源.md#sql只读控制台2026-11-08增量已确认) |
| `POST /data/sources/{id}/sql/analyze`、`POST /data/sources/{id}/sql/format` | 同一管理员/专属来源/If-Match边界的静态工具，输入SourceQuery，成功返回sql/valid/dialect/message；不连接来源数据库，不执行查询 |
| `GET /data/schemas/{schemaId}/storage-mapping` | 按对象 `definition.edit` 授权读取当前生效的主表及逐属性物理映射，含实际目录的列类型、存在状态；不返回凭据或业务行 |
| `POST /data/schemas/{schemaId}/instances` | 显式创建；必须提交幂等键 |
| `GET /data/schemas/{schemaId}/instances/{entityId}` | 按当前行列授权读取 |
| `GET /data/schemas/{schemaId}/instances/{entityId}/history`、`history/{revisionId}` | 托管记录的有界历史列表、安全差异和恢复预览，契约见 [record_history.go](../../contracts/record_history.go) |
| `POST /data/schemas/{schemaId}/instances/{entityId}/history/{revisionId}/restore` | 按字段恢复；强 If-Match 修改或 If-None-Match:* 重建，必填幂等键，产生新审计 |
| `PATCH`、`DELETE /data/schemas/{schemaId}/instances/{entityId}` | 必须携带最近读取结果的 `If-Match` |
| `POST /data/schemas/{schemaId}/instances/upsert` | 明确ID或完整唯一键的upsert；幂等键必填，默认check |
| `POST /data/schemas/{schemaId}/instances/bulk-create`、`bulk-update`、`bulk-delete`、`bulk-upsert` | 同Schema原子批量写；逐项clientKey与必要ifMatch，1～100项 |
| `GET /data/schemas/{schemaId}/write-capabilities` | 当前调用者八项能力、可写字段、唯一键、覆盖范围及预算；不返回物理映射 |
| `POST /data/transactions` | 默认平台存储跨Schema混合create/update/delete/upsert，整笔1～100项原子提交 |
| `POST /data/transactions/status` | 使用原完整事务正文核对持久回执，不执行任何业务写入 |
| `POST /data/query` | 中文名称或稳定 ID 绑定、类型化筛选、投影、排序和签名游标；可选aggregate执行独立只读单模型统计 |
| `POST /data/query/bind` | 无游标QuerySpec的只读逻辑绑定，返回稳定ID计划与安全输出fields；不扫描业务表或读取物理目录，实际执行仍重新授权 |
| `GET /data/saved-queries`、`POST /data/saved-queries` | 当前租户/用户的摘要分页及保存。列表可按 `definitionId` 筛选直接定义绑定，详见[个人保存查询](../../docs/数据查询/DataSet.md#个人保存查询2026-11-08本批实现) |
| `POST /data/saved-queries/compile` | text/defaultCategoryId无实参SQL模板编译，返回稳定ID计划及声明，不写库、不扫描业务行 |
| `GET /data/saved-queries/{id}`、`PUT`、`DELETE` | 私有模板详情、更新与删除；更新/删除要求强If-Match，缺少428、旧值412，跨owner404 |
| `POST /data/saved-queries/{id}/execute` | parameters及可选cursor，重新授权后返回公共QueryResult；不按保存source重绑名称 |
| `GET /data/query/context` | 按当前目录及实例查询权限返回最小模型/字段能力，支持分类、模型、搜索及分页 |
| `GET /data/schemas/{schemaId}/form?operation=create` | 默认create，可显式patch；只返回当前可见字段及对应写权限的安全表单描述，具体语义见[权限设计](../../docs/权限/权限设计.md#当前实现协议2026-11-07) |
| `POST /data/query/ontology-sql/analyze`、`complete`、`format` | 单Schema、最多4条INNER Link及单模型聚合的OntologySQL检查、参数推断、UTF-16诊断、上下文补全及格式化；不扫描业务数据 |
| `POST /data/query/ontology-sql/paths`、`insert-field` | 只读授权路径候选及多角色字段插入，保留筛选与参数；不读取业务行 |
| `POST /data/query/ontology-sql` | 编译为稳定ID的QuerySpec并进入同一执行器，返回原查询结果及实际绑定的query供续页 |
| `POST /internal/publications/preview` | 只读结构预览；正文为 `contracts.PrepareRequest` |
| `POST /internal/publications/prepare` | 持久关闭受影响 Schema 入口、等待已入场事务排空、执行并核验物理计划 |
| `POST /internal/publications/activate` | 核验 Metadata 权威当前摘要后恢复访问 |
| `POST /internal/authorization/object-value` | 仅服务端授权取值；固定实例或当前用户匹配的资料对象，正文及响应见下文 |

内部发布接口只接受服务 Bearer token 和 `X-Tenant-ID`。普通接口使用用户在工作台账号密码登录后取得的 Cookie 会话，Data 每次通过 Metadata 核对会话、当前账号和租户；所有非安全方法请求，包括 POST 查询，还要求同源 `Origin` 与匹配的 `X-CSRF-Token`。不能用外部请求的租户头或手工 Bearer 凭证替代用户会话。

### 权限对象上下文取值

`POST /internal/authorization/object-value`只接受内部服务凭据及`X-Tenant-ID`；公网网关拒绝`/internal/`，普通Cookie和MCP凭据不授予访问。Metadata只可从管理员保存的权限规则构造请求，不能将客户端提供的对象或属性原样转发。规则对判权属性的最小读取不授普通对象读取、字段投影或编辑资格，公共机制仍由[权限设计](../../docs/权限/权限设计.md)维护。

实际DTO见[permission_context.go](../../contracts/permission_context.go)。正文为`{schemaId,fieldId,instanceId?,matchFieldId?,matchValue?,mode?}`，字段仅接受稳定ID。选择器二选一：固定`instanceId`，或`matchFieldId`等于已由Metadata解析的当前用户属性值。`mode`省略或`scalar`要求恰好一行，字段匹配还要求当前定义存在单字段唯一索引；`set`匹配结果最多100行，查询取至多101行检测超限，按实例ID确定顺序并返回去重后的属性值集合，超过100行整项拒绝，即使去重后不超限也不截断。仅支持平台默认MySQL单表；映射来源、跨源与Link路径不可用于此接口。

响应为`{value,digest}`，单值或集合内的int64/decimal继续使用精确字符串；取值总JSON不超过64KiB，内部请求正文不超过32KiB。缺少对象、业务NULL、无匹配、歧义、无效绑定及超预算统一返回403且不回显原值。只选取请求属性与行身份/ETag作依赖证据，不返回其他业务属性，也不再次调用授权服务造成递归。

取值使用独立READ COMMITTED只读事务，前后核对发布gate与权威当前定义；不锁gate，避免在原Data写事务持有同一gate时回调死锁。此精确内部路径使用独立的1个执行槽、至多4个等待请求和4秒总预算，不占原业务请求的执行槽，也不无限绕过资源限制。digest绑定租户、定义ETag、选择器、所选行ID/ETag和值，后续授权复核据此发现已提交的依赖变化。该读取不观察调用方事务的未提交修改，也不提供跨服务原子撤权；写入侧对上下文源与写目标重叠及未认证的跨源组合继续明确拒绝。

MCP 接入另接受 Metadata 签发的 `mcp_` 外部 Bearer，仅允许窄路由白名单内的能力发现、查询上下文、对象读取、QuerySpec 与 OntologySQL 查询。Metadata 每次核验凭据、scope 及真实用户，Data 继续执行相同行列权限；查询目录经窄内部桥读取，不开放完整定义、物理映射或数据源管理。外部 Bearer 不沿用浏览器 Cookie/CSRF，禁止混用；具体认证边界见[权限设计](../../docs/权限/权限设计.md#mcp-与外部客户端认证2026-11-08已接入)，客户端接入见[MCP服务](../mcp/README.md)。

发布失败后保留暂停状态，由 Metadata 重试同一个操作恢复。初次建表核验列、类型、可空性及完整索引；不接管未纳管同名表。默认无 binding 的已有模型仍只支持保持存储签名不变的展示修改；显式正向映射支持认证范围内追加可空列及索引，经同一计划编译器预览、执行和核验。反向映射只读取并验证已有结构，不对源表执行 DDL。预检拒绝不暂停现有映射；持久暂停后的失败不自动恢复流量。详细约束统一见 [Schema](../../docs/模块/Schema.md#2-建模方向与预览)。

[显式级联删除](../../docs/模块/Link.md#显式级联删除)沿独立的 `cascade-delete` 预览、确认与回执接口执行，要求根对象强 If-Match。复用原事务回执与归属登记，无新增迁移，不改变普通删除。[分批删除](../../docs/模块/Link.md#分批级联删除与恢复)使用单独的 `/batch`、`/batch/preview`、`/batch/status`，每批单独提交。恢复时从保留的根重新预览。

## 托管单条创建计时

独立压测可另行启用[当前提交采样](../../docs/开发指南.md#慢创建时的当前提交采样)，核对慢请求期间 MySQL 中的提交阶段及文件等待类型。该选项只作用于隔离测试客户端。采样覆盖当时使用该 Data 库的全部显式提交，不能仅凭时间重合将一条样本归属到特定请求。

Data 进程启动时设置 `ONTOLOGY_DATA_CREATE_TIMINGS=1` 可临时开启诊断，默认关闭。仅在单条创建请求已确认目标为平台托管 Schema 后记录，包含幂等重放。进程释放准入槽后向标准错误输出一行 `data.create_timing`，只含 HTTP 状态、是否重放、事务尝试次数及固定阶段耗时。不会写入请求内容、标识、SQL、错误文本或响应值。准入排队超时等早期拒绝仍查请求审计。

- 计时单位为微秒。`total_us` 覆盖进入资源保护到返回的时间，包含准入设置与排队（`queue_us`）及获准后的处理（`slot_us`）。`session_us` 包含会话检查和路由分派。
- 创建路径分别记录定义读取、授权、启动事务、准入 SQL 与定义核对、幂等占位与回执读取、对象查找与构造、插入、历史、提及、事件、保存回执及提交前复核。各次事务尝试的同一阶段累加，未进入的阶段记零。各阶段独立截取整微秒，未单列的处理也计入总耗时。
- `event_sql_us` 只计发出事件表插入的 `ExecContext` 调用，属于 `event_us`。后者还包含生成事件内容及执行适用的阶段处理。
- `commit_call_us` 只计 `tx.Commit()` 调用，属于 `commit_tail_us`。调用失败仍计时，没有调用则为零。两个子项均按请求累加，不应与父项相加。调用时间包含驱动、通信和等待，不能直接归因于磁盘。
- `commit_tail_us` 和 `rollback_tail_us` 以事务回调退出时的错误与上下文状态区分，记录从退出回调到 `WithTx` 返回的时间。该区间含驱动和调度等开销，无法单独推断 SQL 提交耗时、提交是否成功或磁盘延迟。

## 八种内置写操作

每个已生效Schema按`(schemaId, operation)`动态获得`create/update/delete/upsert`与对应四个`bulk_*`，共享类型、行列权限及存储事务；不会创建八份Action定义。当前三个单条接口保留请求/响应与create历史幂等兼容，update继续PATCH且不提供PUT。详细规则唯一见[数据读写](../../docs/数据读写.md)，DTO在[write_operations.go](../../contracts/write_operations.go)。

upsert正文为`{match, values, conflictPolicy?, idempotencyKey}`；match二选一为`{id}`或`{indexId, values}`。业务键须是当前真实完整唯一索引，match.values使用稳定字段ID，全部非null；重复写入匹配字段须类型等价且更新时不改键。创建分支可保留match.id，普通create仍由服务端生成UUID。其他唯一键冲突返回安全冲突，不选择另一行更新。

`check`为默认：没有If-Match只创建，已存在428；带完整强If-Match只更新，消失或过期412。`overwrite`必须显式声明并另获`instance.upsert.overwrite`，不能与If-Match同用，有则PATCH、无则创建，仍落实全部相关字段与旧/新行条件。upsert同时要求`instance.upsert/create/patch`；四种bulk沿父操作权限，不新增bulk权限名。新权限不自动写入已有租户，须管理员显式配置并生效。

bulk正文为`{atomic?, items, conflictPolicy?, idempotencyKey}`，仅支持默认true；每项clientKey唯一。create项提供values；update项提供id/ifMatch/values；delete项提供id/ifMatch；upsert项提供match/values和必要ifMatch，整批同一策略。ifMatch使用完整带双引号的强HTTP ETag，例`"不透明凭证"`，不能用一个外层头代表整批。values使用稳定字段ID或当前属性名，禁止同字段双重命名。单条upsert与bulk写入values必须非空，最多100项，重复身份或最终命中拒绝。

单条upsert首次创建201、更新/重放200，返回`WriteResult{schemaId,outcome,id,etag,values?}`及HTTP ETag。bulk成功200，返回`{schemaId,atomic:true,committed:true,replayed?,results}`，results按输入顺序含clientKey；删除项不返回values/etag。失败返回统一安全错误，整批无任何已提交项；当前不提供部分成功或逐项错误结构。

幂等键1～128字节，作用域包含租户、用户、Schema、操作，摘要包含原意图与并发条件；同键不同意图409。平台新增`008_data_write_receipts`，须显式`-migrate`，普通启动不建表。数据/回执/outbox同一本地事务，重放再次校验当前操作及历史/当前行义务，删除回执授权摘要变化即拒绝。当前没有自动过期或清理，保留策略需另行设计。事务竞争最多三次，受15秒整体预算约束；8MiB正文、完整响应及保留证据预算在提交前检查。

能力发现返回八个`name/allowed/reason/writeFields`及安全fields、matchModes、uniqueKeys、overwriteAllowed、overwriteWriteFields、overwriteUniqueKeyIds、maxBulkItems和请求/响应预算。基础check与可选overwrite分别描述字段/唯一键，额外覆盖规则不收窄check。来源维护或未启用、无写权和关系限制均可使操作不可用，执行时仍重新核验，UI提示不授予权限。

托管只读查询与写入、发布之间的锁定规则见[托管查询的共享准入锁](../../docs/发布与迁移.md#托管查询的共享准入锁)。用隔离 MySQL 运行 `TestMySQLManagedReadGateCompatibility` 和 `TestMySQLMutationCreate(Admission|ConcurrentReceipts)` 可复核并发读、单条创建、独占写入与发布互斥、撤权回滚和同键重放。

## 默认平台存储事务

正文为`WriteTransactionRequest{idempotencyKey,operations}`，每项`{schemaId,operation,clientKey,id?,ifMatch?,match?,values?,valueRefs?,conflictPolicy?}`；DTO见[transactions.go](../../contracts/transactions.go)。只接受当前用户租户内默认平台存储的已生效Schema，映射Schema和跨来源事务以`transaction_storage_unsupported`明确拒绝。总项数1～100，clientKey在整笔内唯一，逐项复用八写接口的字段、旧/新行权限、强ETag和upsert规则；同一实际对象不能重复修改。`conflictPolicy`仅upsert可填，覆盖仍须额外授权。

2026-11-15增加`valueRefs:{UUID属性ID:{clientKey:"前项"}}`，只引用本事务前面create/upsert的实际结果ID，支持create/update/upsert目标及仅引用值的正文。字段名称、非UUID、前向/自身/循环/未知引用、update/delete来源、字段值/ETag选择器、与字面值或match.values同字段均拒绝。按依赖调整目标执行顺序，Schema gate仍稳定排序，响应仍为请求顺序；解析后复用普通写授权及类型校验。原始引用进入幂等摘要，status/重试保持完整原文，重放只交付原回执，不重建引用。能力返回`transactionValueRefs=true`、`transactionValueRefTargetTypes=["uuid"]`及`transactionValueRefSourceOperations=["create","upsert"]`；旧请求不变，无新增迁移。引用不是Link事实，真实关系使用下文独立links数组。完整协议及示例唯一见[数据读写](../../docs/数据读写.md#事务内结果id引用2026-11-15已实现2026-11-16实库通过)。

内部执行事务在准备业务操作前和提交或重放交付前分别复核原会话、定义摘要、调用权和写计划。直接动作在同一次复核中仅检查一次相同的调用定义，绑定动作仍分别校验 Action 和 Function。事务状态查询未找到回执时也复核授权。不同阶段不复用授权结果。

所有Schema按稳定ID排序获取发布gate，在同一个`*sql.Tx`内执行类型化SQL、实例写入和outbox；结果按输入顺序返回。事务共用15秒及8MiB请求、响应和保留证据预算，不按项重置总预算。提交前复核当前授权和Schema摘要；内部执行桥另通过guard复核原会话及Action/Function身份，其服务身份不能代替业务权限。该机制不承诺跨服务原子撤权。

2026-12-20，公开事务能力 `transactionLinkContextRefs=true` 支持在创建有上下文的树或 DAG 边时用 `contextRef.clientKey` 引用同批对象。边回执含解析后的 `contextId`。授权、重放和限制见[对象与关系事务](../../docs/数据读写.md#6-对象和-link-一起保存)。无需额外迁移。

2026-12-20，`transactionComplexLinkProperties=true` 扩展[对象与关系事务](../../docs/数据读写.md#6-对象和-link-一起保存)的属性写入至有序、组合、时间及树和 DAG。上下文模型的字段能力查询参数与复核见[属性授权](../../docs/权限/权限设计.md#托管关系属性授权)。无新增表迁移。

2026-12-19，公开事务能力 `transactionLinkProperties=true` 表示普通托管关系创建项支持 `linkEtag` 与 `values`。属性写入、回执、授权及与文件导入和运行器计划的边界见[对象与关系事务](../../docs/数据读写.md#6-对象和-link-一起保存)。无新增表迁移。

同日增加可选`links:[{linkId,clientKey,source,target}]`创建 managed Link，两端各选`{id}`或对应Schema的create/upsert结果`{clientKey}`；另有`linkDeletes:[{linkId,clientKey,id,ifMatch}]`按边 UUID 和带引号强 ETag 删除关系。全部 Schema gate 在前、去重 Link gate 在后且各组稳定排序，然后按“删旧边 → 对象操作 → 建新边”执行，支持指定旧边的 1:1 替换和关系/明细对象联合删除。对象与关系增删合计1～100项，clientKey全局唯一，共用15秒/8MiB；允许operations为空。创建/删除分别校验link.create/link.delete、两端instance.read及行权限，端点/唯一/基数约束失败整体回滚对象、边及outbox。成功的linkResults与linkDeleteResults分别按对应输入顺序返回；删除回执另检查授权摘要及原边仍不存在，可安全核对同笔已删除的端点。复用迁移009，无新增路由；能力为`transactionLinkOperations=["create","delete"]`、`transactionLinkStorage="managed"`。非 managed 与序列／组合关系写入仍拒绝。Action／Function 可通过明确声明的托管关系能力复用同一事务，内部回执仅交付提交状态。完整协议、快照与恢复边界见[对象与关系事务](../../docs/数据读写.md#6-对象和-link-一起保存)。

新增`009_data_transaction_receipts`须显式迁移。事务幂等键按租户、当前用户和整笔key隔离，摘要包含完整原请求及并发条件；同key不同意图409。数据/outbox/成功回执同事务提交。可确定的业务失败在savepoint回滚全部写入和outbox后，提交最小安全`status=failed`回执，不保留已回滚行；成功为`status=committed`且`committed=true`。可确定的前置字段、Schema、并发凭证和逐项权限拒绝也在同一receipt锁内登记最小failed，不执行任何业务写入；并发在途请求必须先释放该锁，已有committed绝不会被拒绝结果覆盖。这两种终态均HTTP200，`results`仅在成功时含逐项结果，重放加`replayed=true`。解析、身份、请求总预算、guard前置拒绝或存储不可用等可返回HTTP错误，网络、超时或commit错误不能据此断言回滚。

`POST /data/transactions/status`必须提交原完整正文，沿当前会话、逐项授权和相同hash读取回执，不创建回执或重跑业务。`not_found`只表示本次未看到持久回执，不能证明没有在途提交；客户端可再次核对或以同key及相同正文重试原提交。成功回执复用历史及现行行约束校验与当前字段投影，删除回执授权摘要变化即拒绝。确定性前置校验或权限拒绝时，只允许同主体、同hash读取已有最小failed错误，不读取历史业务值；已有committed仍返回当前拒绝，未发现回执则保留校验错误。权限/定义变化或权威服务不可用时，成功回执的恢复查询可能拒绝，不绕过现行授权披露旧结果。回执暂不自动清理，生产保留和故障恢复仍待验收。

## 托管关系拓扑

组合关系使用 `composition: true` 和平台默认存储。Data 需先显式执行 046、047 两项迁移。跨模型、跨 Link 的独占、防环及转移要求见[托管组合归属](../../docs/模块/Link.md#托管组合归属)。启用 `requiredOwner` 前须升级全部写入实例并显式执行 048。存量检查、创建、解绑、同事务转移与恢复见[强制归属](../../docs/模块/Link.md#强制归属)。

托管自关联 Link 可声明 `tree` 或 `dag`。普通和事务建边都在同一 Link 存储门内复核完整边集，最多 4096 条。事务换父复用现有删除及创建计划。详见 [Link](../../docs/模块/Link.md#首批托管拓扑约束)。

`GET /data/links/{linkId}/neighborhood` 返回受权的祖先或后代子图。同模型的托管拓扑关系可用重复的 `additionalLinkId` 一同遍历，包含路径中的主关系在内最多四条。多关系响应的每条边携带 `linkId`。指定 `targetInstanceId` 时查询一条有向最短路径，按 `pathStatus` 区分命中、达到深度上限与无可见路径。请求预算及状态语义见 [Link](../../docs/模块/Link.md#有界祖先和后代查询)。

`GET /data/links/{linkId}/instance-path` 使用 `schemaId`、`instanceId`、`targetSchemaId`、`targetInstanceId` 指定起终点，必填 `direction=in|out`、`depth=1..8`。可重复传入 `additionalLinkId`。路径中的关系和附加关系合计 1 至 4 条，均为无上下文、无有效时间的托管关系。起终点模型必须属于所选关系的端点。所有关系共用方向，关系选择顺序不限定路径顺序。逐条复核关系查询权和各模型的读取、查询权，合计超过 4096 条可见边返回 422。沿用邻域的三种路径状态，每个节点同时返回 `schemaId` 和 `id`，每条边都返回 `linkId` 并保留原始方向。同一模型内的记录 ID 才可直接比较。

## 计算属性

默认托管单表的实例详情和单模型 QuerySpec 可投影虚拟 decimal。读取时复核计算字段和输入字段的列权限。虚拟字段不进入建表、存储映射或写入计划。字段声明与支持范围见 [Schema](../../docs/模块/Schema.md#首批虚拟计算属性)。

同步存储公式使用 `stored_sync`，存储映射返回生成列。发布与恢复复核 MySQL 生成表达式，读取和查询需要同时具备输出字段和全部输入字段的读权限。先更新 Metadata、Data 与工作台，再发布使用该策略的定义。已发布这类模型的租户需要支持生成列的 Data 服务。[同步存储与回填](../../docs/模块/Schema.md#同记录同步存储与回填)

关系虚拟属性支持 `count/sum/avg/min/max`。原单跳使用 `relation.where`；多跳以互斥的 `relation.path` 指定2～4步完整路径，每步可带对端条件。条件字段和最终数值输入均需要当前读取权限；行策略和条件逐层下推 SQL，每根对象的终点按 ID 去重，遍历共用每页4096次关联展开预算。接口、空值、去重与舍入语义唯一维护在 [Schema](../../docs/模块/Schema.md#单跳跨关系汇总属性)。无新增路由或平台迁移。

## 持久 CSV 导入

2026-12-22 [托管任务处理器](csv_import_jobs.go)已在 MySQL 26.7.0 和 PostgreSQL 17.11 隔离平台库验证。PostgreSQL 适配包含租户内的配额和查询、一次最多 16 条过期清理、事务进度及普通和时态关联清理。2026-12-26 另验[映射 CSV 导入](../../docs/数据读写.md#映射-csv-导入双库复验)与[未决回执恢复](../../docs/帮助/performance.md#data-mapped-csv)。进程内可通过 `Config.ImportAndSnapshotTenantID` 同时限制 CSV 和快照工作器的领取与清理租户。默认留空，由独立服务处理所有租户。见[支持范围](../../docs/数据读写.md#托管-csv-导入双库复验)、[复验入口](../../docs/开发指南.md#托管-csv-导入双库复验)及[用户手册](../../docs/帮助/performance.md#data-csv)。

| 方法与路径 | 用途 |
| --- | --- |
| `POST /data/schemas/{schemaId}/import-preview?format=csv\|xlsx&sheet=...` | 原始字节预览，要求当前强 `If-Match`。XLSX 默认读取首表，指定 sheet 时精确匹配原名。拒绝名称仅大小写折叠后相同的工作表。返回工作表、表头、原行号及原始文本、当前可写可读字段和位置问题，不保存文件或业务数据。 |
| `POST /data/schemas/{schemaId}/import-match` | `{fieldId,values}`，每批 1～100 个精确类型值，返回对应 `index` 与 `matched/not_found/ambiguous`；只有唯一可见匹配携带 `id`。 |
| `POST /data/csv-imports` | 以 UUID `Idempotency-Key` 和 `CSVImportRequest` 提交，返回 202。相同用户、键及正文重放返回原任务，改正文返回 409。 |
| `GET /data/csv-imports?schemaId={id}` | 按模型列出本人任务状态，待处理任务在前，最多 50 条。 |
| `GET /data/csv-imports/{id}` | 查看本人任务状态与分块进度。 |
| `DELETE /data/csv-imports/{id}` | 取消排队、暂停中、已暂停或失败的任务，保留此前已提交的块。 |
| `PUT /data/csv-imports/{id}/field-binding` | 本人凭当前 `revision`、`controlRevision`、`schemaId`、`schemaEtag`、`fromFieldId` 和 `toFieldId`，切换已暂停导入中的托管字段。只处理本模型剩余块，成功后两个修订号各加一，任务保持暂停。 |
| `PUT /data/csv-imports/{id}/pause` | 提交 `{"paused":true,"controlRevision":0}` 暂停，使用最新控制修订号及 `paused:false` 继续。返回本人任务状态。 |
| `PUT /data/csv-imports/{id}/failed-chunk` | 修正已确认回滚且可修正的当前块。传 `chunk` 替换剩余行时保留记录键和次序。传 `skipClientKeys` 跳过一个或多个不同的记录键时必须显式提供 `revision`。两种方式互斥。 |
| `GET /data/csv-imports/{id}/failed-chunk` | 获取可修正块的模型、修订号和剩余的有序记录键。支持按行跳过时返回 `canSkipRows: true`。 |

任务列表用 `skippedRows` 返回累计跳行数。任务详情和变更结果另有 `skipped`，其中 `chunk` 为从 1 起的原块号，`clientKey` 为该块内的记录键。没有跳行时省略这两个字段。修正成功会递增修订号，旧修订返回 409。

`importPreview: ["csv","xlsx"]`、`importMatches: true`、`csvImportLinks: true` 分别声明文件预览、现有对象匹配和附带托管边能力。预览解析固定使用 Excelize v2.10.1；文件格式、预算、字段转换及关联支持范围唯一维护在[文件导入说明](../../docs/数据读写.md#文件预览字段映射与关联导入2026-12-13)。预览要求当前 `instance.create`，匹配要求 `instance.query` 和匹配字段读取权，返回前复核授权、模型、枚举及来源。

`csvImportTemporalLinks: true` 声明导入块可附带托管时态关系。对应的 `TransactionLinkCreate` 必须提供 `validFrom`，可省略 `validTo`。接纳、修正及执行复用关系事务的区间校验，冲突使用既有任务失败及块修正接口。接入前更新全部 Data 工作器。

创建请求可增加与 `chunks` 等长的 `links: TransactionLinkCreate[][]`，没有边时可省略。单块对象与边合计最多 100 项；每条边须恰好一端使用本块对象的 `clientKey`，另一端使用现有 UUID。任务按原目标 ID 执行，复用平台对象/关系事务与幂等回执。`GET failed-chunk` 在重新授权后返回 `links`；替换块时省略 `links` 保留原计划，`[]` 清空，非空数组全部替换。`skipClientKeys` 与替换对象或边互斥，跳行同步删除对应待建边。计划沿用现有 `mapped_target` JSON，结束时清除业务输入，保留必要目标身份；本批无新迁移，但须先更新全部工作器才能接收新格式。

失败块修正写入时再次按数据库时间检查任务截止时间。请求处理期间到期会返回 409，原修订号、跳行记录和分块进度保持原值，后台按原期限清理任务。

映射工作器给每块的回执检查、授权和写入共用 Data 的 15 秒执行预算。超时会释放事务，使用单独的有界平台写入记录 10 秒退避，让其他就绪任务先运行。恢复处理时先核对来源回执，已提交的业务记录保留，未提交的块重新校验后执行。

暂停与继续使用独立的 `controlRevision`，初始为 0，每次改变控制状态递增。相同命令立即重放会返回现状，过时的相反请求返回 409。暂停保留上传内容、原会话指纹、块号与修正版本。托管块以平台提交为界；有待核对回执的映射块先进入 `pausing`，工作器核对后转为 `paused` 或 `succeeded`。暂停的任务仍可取消或到期。继续前复核原会话、创建权限、当前模型及来源写入条件，再由工作器按原流程执行。

运行前显式应用 Data 迁移 `026_data_csv_import_owners`、`027_data_csv_imports`、`031_data_csv_import_skipped_rows`、`032_data_csv_import_mapped_target` 和 `033_data_csv_import_pause`。升级时先停旧 Data 工作器，显式迁移并更新全部工作器后再接纳映射任务或开放暂停控制。历史任务的控制修订号从 0 起。单机网关通过工作台同源 API 提供这些路由，暂停操作需同步更新网关规则。

当 `GET /data/capabilities` 返回 `mappedCSVImports: true` 时，任务接口支持已显式初始化写入的专用或共享租户列 MySQL、PostgreSQL 单主表。模型级创建权限仍由 `write-capabilities` 和实际请求校验。每个映射块先持久化意图摘要，再由来源事务一并提交记录、outbox 与块回执，最后提交平台进度。工作器重启后按原租户、来源身份、模型、提交人、任务、块号及修订号核对回执。

当能力返回 `multiSourceCSVImports: true` 时，请求可附 `multiSource: true`，首块须匹配顶层模型和摘要，此后每块可选择不同模型。同一模型使用同一摘要。服务接纳前按稳定 ID 排序检查所有目标，工作器逐块复核当前授权、定义和来源身份。列表可按涉及的任意模型找到本人任务。暂停或取消中的回执核对、失败块修正均定位到当前块。各来源按块提交，后续失败保留之前成功的块。发布多目标能力前须先更新所有 Data 工作器，旧工作器无法识别多目标计划。此项沿用既有平台列，兼容历史单模型任务。

取消或到期时，若有待确认的块，任务返回 `canceling` 或 `expiring`，继续计入任务配额。上传数据与会话指纹已清除。原来源不可访问或身份不匹配时，工作器保留意图并退避重试；恢复原来源及控制表后可自动核对。查到回执就计入已处理块数，全部块已提交时状态为 `succeeded`，否则为 `canceled` 或 `expired`。仅确认回滚且可修正的块能进入修正流程。类型见[公共合约](../../contracts/csv_imports.go)，命令与会话行为见[数据读写](../../docs/数据读写.md#服务端持久-csv-导入)。

## 显式来源映射

数据源由当前权威会话中的租户管理员维护；模型作者读取可选源及表结构使用现有 `definition.edit` 授权，源目录权限不替代实例行列授权。物理表名、列名来自已校验绑定与目录，密码不进入模型正文。数据源的共享租户列与专属数据库规则见[数据源配置](../../docs/数据源.md)。

版本配置实际协议为 `versionPolicy=auto|pinned` 与 `expectedVersionLine`，响应另有服务端 `compatibility`；测试返回 `success/serverVersion/compatibility`，连接或兼容失败为200且success=false，权限/格式/ETag错误仍返回相应HTTP错误。启用状态保存会实际检查，失败不替换原配置；停用状态允许离线保存。检查保存在原config_json中，无新增平台迁移。外部每条物理连接先核验产品、版本和关键配置，结构、查询和Link游标绑定能力签名；完整规则及认证范围唯一见[版本管理](../../docs/数据源.md#数据库版本选择与校验2026-11-07已确认并实现)与[存储引擎](../../docs/存储引擎.md#版本能力登记2026-11-07首批实现)。

当前一个 Schema 最多映射8张来源表。主表提供稳定标识，关联来源按同类型唯一键匹配，每个主对象每来源最多一行，没有关联行的属性返回 `null`。跨来源属性可以投影；筛选、排序及权限行条件仅支持主表属性，涉及其他来源的条件明确拒绝。查询逐源读取，不承诺跨数据库的一致快照或事务。其中经显式认证和初始化的专用或共享的 MySQL、PostgreSQL 单主表可使用八操作；其他映射保持只读，不能把单库事务保证套到多表或跨源。

2026-11-08已补齐数据库管理工作台后端：管理员`GET /data/sources/{id}/overview`真实观测、批量表字段/主键列计数及列默认值/注释。指标数值使用字符串并携带可用性、统计范围和口径，权限不足时该项不可用而不伪造0；MySQL的Questions差分为实例QPS，PostgreSQL本轮不提供QPS。目录展示描述不改变结构签名；概览交付前复核会话、管理员及来源配置ETag。详细字段及口径唯一见[数据库管理工作台](../../docs/数据源.md#数据库管理工作台2026-11-08已确认)，前后端分项验证见项目总览。表预览继续使用既有专属来源有界单表查询，共享来源不可通过管理页读取物理业务行。

同日已按用户确认实现只读SQL控制台增量：`SourceQuery.limit`、`/sql/analyze`和`/sql/format`工具及固定目录排行模板。请求limit省略或0按100处理，其他值及SQL LIMIT须1～100，执行取两者较小值。工具沿当前管理员、同租户、启用专属来源及配置If-Match边界，仅做词法/封闭语法校验和格式化，不连接来源库或执行SQL，不承诺表存在及数据库读取权限；共享来源拒绝。实际DTO、模板与统计口径唯一见[SQL只读控制台](../../docs/数据源.md#sql只读控制台2026-11-08增量已确认)。CREATE/INSERT/UPDATE及DDL未进入本轮。

能力响应中 `operations` 表示默认存储；`mappedOperations` 为 `read/query`，`sourceDrivers` 为 `mysql/postgresql`，`mappedUpdates` 为 `nullable-fields-and-indexes`。`crossSourceProjection` 为真，`crossSourceConditions` 与 `crossSourceTransactions` 为假；它表示所有映射共有的读取能力；具体八项写能力必须读取每Schema的write-capabilities，不能仅按有无storageBinding判断。全局另返回batch=true、writeOperations八项、perSchemaWriteCapabilities=true及maxBulkWriteItems=100。

2026-12-12 公共绑定、查询、保存模板与 OntologySQL 已支持[托管关系属性查询](../../docs/数据查询/DataSet.md#托管关系属性查询)，复用既有明细行接口和分页授权检查。

`crossSourceLinks=false` 不表示禁用下列有界查询。两种平台的固定实例跨源导航均保留已有能力标记 `crossSourceLinkNavigation: "mysql-junction-int64"`。客户端可用新增的 `crossSourceLinkDrivers`、`crossSourceLinkKeyTypes` 与 `maxCrossSourceLinkKeys` 判断支持的来源、端点键及预算。跨源存在性筛选另声明 `crossSourceRelationFilter: "bounded-junction"`，`maxCrossSourceRelationEdges` 表示每次筛选允许的租户边数。`crossSourceRowQueries` 声明支持的 joinTypes、maxJoins、aggregates，以及 maxEdgesPerJoin、maxIntermediateRows、maxAggregateIntermediateRows 和 maxInputBytes。查询规则见 [DataSet](../../docs/数据查询/DataSet.md#有界跨源关联行)，配置见 [Link](../../docs/模块/Link.md#跨源只读-link-首批候选)。

默认存储迁入专用来源使用[独立离线工具](../../tools/storage_relocation/README.md)，没有公开重绑接口，也不在启动或普通请求中执行。Data 负责校验来源与目标归属、整批关闭 gate 并排空已准入事务、复用映射 DDL 编译器复制及逐字段核验，最后由协调器在 Metadata 提交并核验后整批激活。源表保留，目标已有不同内容时拒绝覆盖；完整范围、预算与恢复要求统一见[默认存储迁入专用源](../../docs/发布与迁移.md#默认存储迁入专用源2026-11-07)。离线迁移本身不启用来源实例写入；当前[个人知识库](../../docs/应用场景/个人知识库.md#配置复核与专用来源迁移当前)已沿此路径迁入专属数据库，导入器以保存清单做只读核对。

### 定义存储生命周期双库复验

PostgreSQL 17.11 新平台库已在 Data 处理器复验托管模型、托管关系和外部映射单表的影响与生命周期检查。仅处理存储状态，未验证普通启动或跨服务删除。见[生命周期说明](../../docs/发布与迁移.md#postgresql-定义存储生命周期复验)、[隔离测试](../../docs/开发指南.md#定义存储生命周期双库复验)和[手册](../../docs/帮助/performance.md#data-definition-lifecycle)。

### 映射单表的显式写初始化

PostgreSQL 17.11 新平台库已通过[外部普通单表写入](../../docs/数据读写.md#postgresql-平台映射写入复验)和[发布恢复](../../docs/发布与迁移.md#postgresql-平台的外部映射发布)实库验证，专项使用处理器和显式维护函数。见[测试入口](../../docs/开发指南.md#postgresql-平台映射写入复验)。两种平台均已接入以下维护命令。PostgreSQL 平台另验[四组来源写入初始化](../../docs/帮助/performance.md#data-mapped-command)，使用模拟 Metadata 和真实独立命令。

在 Data 服务目录使用目标环境的驱动、平台地址、Metadata 地址、服务与游标密钥、来源加密密钥和来源网络规则。先按平台显式迁移，发布模型后再逐个运行下列命令。

```powershell
go run ./cmd/server -initialize-mapped-writes -tenant <租户ID> -schema <SchemaID>
```

命令不能与 `-migrate` 合用。PostgreSQL 平台先做只读就绪检查。初始化限时 2 分钟，复核平台存储门、权威当前定义、来源网络、TLS 及真实结构。维护函数返回错误时命令只记录错误码，原发布尚未恢复时不会重新开门。支持 MySQL 26.7 和 PostgreSQL 17 的专用或共享租户列单主表。MySQL 要求完整非生成业务列映射、独立 UUID 系统键、InnoDB、utf8mb4_0900_bin 和真实索引。共享表对租户列、唯一索引和外键的要求见[数据读写](../../docs/数据读写.md#服务端持久-csv-导入)。外键关系列不允许普通属性直写，当前任何已绑定Link的来源端点均暂不开放delete/bulk_delete。详细认证条件见数据读写第9节。

MySQL 来源账号另须直接拥有该库/全局SELECT和TRIGGER，以及全局REFERENCES（或全局SELECT）以完整看见跨库入站约束，不能将不可见目录误判为无触发器/外键。全局REFERENCES不授业务读取，不要求全实例业务SELECT；间接角色、table-only或复杂范围尚未认证，返回不可写。程序不会自动授予或修改已有数据库账号权限。

PostgreSQL 的控制表固定在 `public`，显式初始化使用事务级维护锁，DDL、来源身份与写入门一并提交。精确类型、索引和业务表约束见[数据读写](../../docs/数据读写.md#服务端持久-csv-导入)。来源库与平台库分别提交，回执恢复沿用同一协议。

MySQL 业务列须精确匹配类型、长度、精度及排序规则，不能仅按反向只读的宽松类型兼容认证写入；CHAR裁剪、短VARCHAR、低精度时间与不一致文本排序规则均拒绝。主键为规范小写UUID，文本使用utf8mb4_0900_bin，UUID使用ascii_bin或utf8mb4_0900_bin。部分REVOKE导致无法证明完整目录可见时同样拒绝。

MySQL 显式命令创建来源身份、写入门、回执、outbox 及 `source_write` 迁移记录。共享来源使用迁移 `005_source_shared_owners` 保存每个租户与来源的身份密钥。数据库首次初始化时确定专用或共享模式，专用来源的既有任务继续使用原身份密钥。命令绑定租户、来源和表，不修改业务行或来源配置；普通启动与请求不迁移也不自动启用。来源写入、回执和outbox同事务，源gate参与prepare排空与activate恢复。已启用来源的ETag为完整规范化状态HMAC，投影不改变凭证，隐藏字段改变也使旧凭证过期；来源备份须含控制表及持久密钥。未启用映射保持读取协议。本批没有对现有个人知识库执行初始化。

## 关联行查询

`QuerySpec.rows` 与 OntologySQL `JOIN LINK` 共用同一执行器，最多 4 条 INNER／LEFT Link、5 个对象节点，支持反向、分支、自关联及按角色汇总。跨源使用已发布的端点关联表，字段限各节点主表。租户、节点行列授权及 Link 授权在分页前生效，游标绑定定义、授权及物理输入。`rowMode=true` 返回独立 `rows/fields`，保留每次节点绑定，不能将row ID用于实例接口。实际协议和共同语义见[DataSet](../../docs/数据查询/DataSet.md#关联行查询增量2026-11-07)。

`GET /data/capabilities` 新增 `rowQueries=true/maxRowJoins=4/queryPathPlanning=true`；`maxLinkHops=1` 表示既有固定实例via接口，并非INNER关联行上限。路径规划仅查授权元数据，使用候选不跳过运行时物理和权限校验。`rowAggregates=true` 表示同库关联支持按对象角色计数与分组，协议见[同库关联计数](../../docs/数据查询/DataSet.md#同库关联计数)。

`relationFilter=managed-one-hop` 和 `mappedRelationFilter=true` 分别表示托管与同源映射关系支持[单跳关联存在性筛选](../../docs/数据查询/DataSet.md#单跳关联存在性筛选2026-11-20)。绑定和保存验证逻辑计划，执行时检查实际来源及映射目录。

## 正确性与限制

2026-11-08补充公网资源预算：Data每进程同时最多处理1个操作，最多4个等待者且最多等待250ms；等待发生在会话远程校验和正文读取之前，超出返回429 `data_busy`及`Retry-After: 1`，取消及时出队。同进程多个handler共用预算，健康/就绪探针豁免。该默认值面向160M单服务模板保守设置，不代表吞吐验收。请求context最多15秒，过期/取消返回受控JSON；数据库取消依赖实际驱动的QueryContext支持。完整JSON响应最多8 MiB，先计入编码转义、字段和游标开销，再有界编码与缓冲后提交，超限返回422 `response_budget`，不会先发送部分成功结果。实例、映射、Link关联行及来源SQL在逐行积累期间也检查预算；创建/更新在提交前限制完整实例状态，幂等身份与冲突规则不变。调用方遇到响应超限应减少投影或分页，不能静默截断；目录更严格的字节分页以OntologySQL主说明为准。单个数据库行在Scan前仍可能由驱动分配接收内存，以上不是对任意恶意来源报文的完整内存隔离，来源网络和数据库读取预算仍需受控。

Data在所属单一本地事务内提交实例、操作幂等记录和outbox，并在更新及删除时检查当前 ETag。幂等重试返回原创建结果，读取仍检查当前权限；同键不同意图拒绝。创建、修改同时检查可写字段和新行条件，修改还检查旧行条件。查询权限在 SQL 中先于排序和分页执行，不通过读取一页后删行实现行过滤。

请求开始与本地事务提交前分别通过 Metadata 请求当前授权决策，由其读取当前用户、角色和已生效策略后交给 OPA 求值；不复用旧允许，决策变化会回滚。单条读取使用 `instance.read`，集合查询使用独立的 `instance.query`，创建、修改及删除分别使用对应操作授权。本实现没有完成跨服务原子撤权协议，不能据此承诺撤权与正在提交的写入严格串行。Schema gate 通过本地事务行锁保证发布和 Data 请求的入场顺序；当前每个 Schema 的操作会串行竞争该锁，吞吐尚未测量。

QuerySpec 目前每页为 1 至 100 条、最多一个业务排序字段并以实例 ID 决胜；表达式有深度、节点和集合预算。支持 AND/OR/NOT、等值及比较、显式空值、有限 IN/NOT IN、字面前缀；NULL 保留 SQL 三值逻辑。decimal 条件和游标参数显式转换为对应精度，防止 MySQL 将字符串比较转为 DOUBLE 后丢失大数精度。属性名称按 Metadata 相同的 NFC 和大小写折叠规则绑定，属性名称不能覆盖另一属性 ID。游标绑定主体、租户、定义摘要、完整查询和授权决策，并在一小时后过期。跨页期间业务数据变动按每次新执行可见状态处理，不提供跨请求历史快照。

首批 [OntologySQL 实际协议](../../docs/数据查询/OntologySQL.md#首批实际协议2026-11-07) 支持单Schema只读SELECT、显式投影、类型化参数、布尔/比较/空值/集合/前缀条件、一个排序字段及LIMIT；通过有界lexer/parser和类型绑定进入上述共用执行路径。目录及补全使用调用者的当前定义发现权限，叠加instance.query和字段义务；响应不返回物理映射。文本/参数/游标限制、诊断与错误语义以该主要说明和contracts为准。能力响应的ontologySQL为true不表示任意SQL可用。

分表、跨来源事务及任意联邦条件仍待实现。受支持的虚拟计算属性、单模型聚合、INNER／LEFT 关联与分组汇总、单跳存在性筛选及保存模板见 [DataSet](../../docs/数据查询/DataSet.md)。权限当前支持受控行条件、静态字段集合及可安全合并的角色规则，不能安全合并的组合明确拒绝；不代表完整ABAC或逐行掩码已实现。Action/Function实际执行边界见[执行服务](../execution/README.md)。前端已接入CRUD、单Schema查询、OntologySQL、可视化INNER Link、统计和个人模板；无法表达的请求明确拒绝，不将元数据可维护等同运行能力。outbox和幂等记录目前不自动清理；保留期限、事件投递、全量恢复和生产容量仍待后续实现及验证。

## Link 运行接口

Schema 单继承首批以 Metadata 编译的完整有效定义运行，字段保留原始ID与声明来源；抽象模型拒绝直接实例写入。`schemaInheritance/subtypeQueries` 能力对应显式 `QuerySpec.includeSubtypes`，使用私有族目录重新授权后执行全局查询，结果保留实际具体SchemaID。该能力不扩大Link端点或Action绑定。当前定义/迁移边界见[单继承首批实施](../../docs/模块/Schema.md#单继承首批实施)，全局排序、聚合、权限与分页见[包含子类型的查询](../../docs/数据查询/DataSet.md#包含子类型的查询)。

### 语义检索与知识问答

显式配置独立向量/对话场景后，`POST /data/semantic-search`、`POST /data/knowledge/ask` 和受定义发布权及强ETag保护的 `/data/schemas/{schemaId}/semantic-index/rebuild` 按当前授权域执行。MySQL 或 PostgreSQL 平台托管单表、全文声明字段、1000行/1024块/2MiB完整域预算，400字/80重叠、精确cosine与BM25/RRF；持久缓存通过显式迁移045创建。查询目录在可读且符合条件的字段上返回可选 `semanticSearchable: true`，与关键词能力 `searchable` 区分。重建和检索共同检查当前授权域内的缓存与跨批向量维度。不会降级成关键词或返回first-N假完整结果，结果/引用交付前重新核验当前定义及行列授权。协议、索引更新与范围唯一见[语义检索](../../docs/数据查询/语义检索.md)，四种provider和安全配置见[模型服务](../../docs/模型服务.md)。无业务库自动迁移或部署。

### 继承族协调

`schemaFamilyMigrations` 对应私有 `POST /internal/schema-families/preview`、`prepare`、`activate`，仅接受服务身份、明确租户和完整 `SchemaFamilyMigration`。每个成员具有固定旧/新摘要和独立操作ID，全体 gate 同时暂停/恢复，逐表复用可恢复追加执行器。显式控制表迁移为 `043_data_schema_families`、`044_data_schema_family_members`；普通发布、恢复、重建或搬迁不能接管被预留成员。公开协议、范围和失败语义统一见[继承族安全追加](../../docs/发布与迁移.md#继承族安全追加)，私有协调接口不进入公网白名单。

`schemaFamilyChanges` 增加 `metadata-v1`，对应[展示名及虚拟公式更新](../../docs/发布与迁移.md#继承族展示名与虚拟公式更新)。该种类独立校验、持久保存，核对所有旧/目标表后只更新 gate/准备证据；没有 DDL、业务行更新或实例 ETag 轮换。旧缺省清单仍走安全追加，未知种类拒绝，不能通过 planner 回退扩大执行范围。

`alteration-v1` 对应[整族无损扩型和索引字段切换](../../docs/发布与迁移.md#继承族无损扩型与索引字段切换)。执行前全体 gate 排空后复核共享影响预算：最多200次保存模板检查、32个CSV任务检查与16MiB总内容（重复扫描同样消耗）；不完整检查阻断。逐表原子ALTER与ETag完成证据复用原恢复器；扩型一次轮换行ETag，纯索引切换不轮换。FULLTEXT组合仍依实际后端与目录校验，未通过的布局不降级执行。

`retirement-v1` / `removal-v1` 对应[两阶段字段退役与移除](../../docs/发布与迁移.md#继承族字段退役与物理移除)，复用整族锁、门禁和共享影响预算。退役没有DDL或业务UPDATE，原值和行ETag保持；移除逐表原子DROP后以完成证据保证行ETag只轮换一次。派生删除标记只保留稳定ID及原声明者，运行时拒绝非法来源和ID复用。记录历史按当前字段/权限过滤，选择恢复或删除后重建不能复活旧字段；本操作不清除独立历史或备份，无新平台迁移。

`copy-v1` 在私有清单的各成员保存固定一次性 `copies` 指令，按[逐成员复制](../../docs/发布与迁移.md#继承族逐成员复制回填)从各自原列回填，与ETag和完成证据同事务；派生有效定义不保留持续复制命令。`abstract-v1` 按[抽象转换](../../docs/发布与迁移.md#继承族抽象性质转换)只切换根门禁，不执行DDL/业务更新；转抽象前在全gate排空后证明根无直接实例、未处理导入和未终结记录计算。均沿原全族恢复器，无新控制表。

`reparent-v1` 按[受控更换父类](../../docs/发布与迁移.md#继承族受控更换父类)严格核验私有清单`context`的新旧祖先完整快照，统一锁成员及祖先；移动成员同时暂停，祖先保持业务ready并持久禁止其他结构变更。原列/索引/值/来源保留，新增父字段仅安全追加；必要行ETag与完成证据同事务轮换一次，纯元数据换父不轮换。全部权威定义提交后统一激活并释放预留，未知结果不单独放行。沿用043/044控制表，无新平台迁移。

关系映射、生命周期与实际协议统一见 [Link](../../docs/模块/Link.md#当前关系数据库实现2026-11-07)，公共查询规则见 [DataSet](../../docs/数据查询/DataSet.md)。`POST /data/query` 接受可选 `via={linkId,direction,instanceId}`，`from` 为返回端；在数据库内通过参数化关系条件完成正向或反向单跳，端点权限过滤先于排序分页。平台托管关系事实可增删，外部同源 MySQL/PostgreSQL 关联表和外键只读。跨来源只读导航通过[分阶段取键](../../docs/数据查询/DataSet.md#跨源单跳执行候选)完成。

| HTTP | 用途 |
| --- | --- |
| `GET /data/links/{linkId}/instances?direction=out&instanceId=...&limit=25` | 平台关系记录分页，游标通过 `cursor` 传回，结果只包含可访问的两端 |
| `POST /data/links/{linkId}/instances` | 平台关系新增，正文为 `sourceId/targetId`，可带 `values`，返回关系及 ETag；重复边拒绝 |
| `GET/POST/PUT /data/links/{linkId}/order` | [有序成员](../../docs/模块/Link.md#托管有序成员)读取、按位置插入和移动，使用范围强 ETag及完整成员权限 |
| `GET /data/links/{linkId}/write-capabilities` | 当前关系操作及明确展开的可读、可写、可编辑属性 ID，不读取业务值；实际写入再次校验 |
| `PUT /data/links/{linkId}/instances/{edgeId}/values` | 强 If-Match 完整替换或清空[托管关系属性](../../docs/模块/Link.md#托管关系属性首批接口)，GET 关系列表按边返回可选 values |
| `PUT /data/links/{linkId}/instances/{edgeId}/validity` | 强 If-Match 更正时间型边完整 `validFrom/validTo` 区间，保留端点和属性；需要 query/create/delete 与两端当前读取权 |

时间型托管 Link 由 `temporal: true` 声明，新建时设置、发布后锁定，写能力返回同名布尔值。创建边及事务建边显式传 `validFrom` 和可选 `validTo`；列表默认当前有效，可用互斥的 `asOf` 或 `allIntervals=true`，时点模式返回 `asOf` 并在续页保持。普通 QuerySpec 的时点及关系计算语义见 [DataSet](../../docs/数据查询/DataSet.md#关系查询时点)，区间/基数/事件与删除规则唯一维护在[Link](../../docs/模块/Link.md#托管关系有效时间)。新关系表由显式发布创建时间列与索引，无新控制表迁移，不自动修改已有 Link 表。
| `DELETE /data/links/{linkId}/instances/{id}` | 平台关系移除，携带强 If-Match；不删除对象 |

托管关系在显式发布中建表、核验索引/外键并经持久 gate 激活，普通启动及查询不创建表。业务事务串行检查端点与基数，关系/outbox 原子提交；对象有关联时默认限制删除。外部绑定通过实际目录验证，保留来源系统的维护边界。关系授权为独立 `link.query/create/delete`，已有租户须显式授权；两端实例授权继续检查，不通过读取一页后隐藏行实现。这里不承诺跨服务原子撤权或外部源跨表快照。

## 验证

2026-11-08八写操作增量已通过九个Go模块的测试与vet，Data全量启用真实MySQL/PostgreSQL。新增核心用例覆盖八操作、八并发同键upsert、唯一键精确比较、原子回滚、旧create回放兼容、权限收紧及覆盖范围；来源用例使用独立随机平台/来源库，覆盖八操作、回执/读取HMAC一致、隐藏字段变化、源内幂等/outbox与发布排空/恢复。另以临时低权账号验证隐藏触发器不得认证，临时跨库外键验证global REFERENCES提供完整元数据可见性且级联约束拒绝；触发器创建使用独立测试维护账号，未改现有来源权限。真实TLS两租户公开Cookie矩阵及42项Nginx回源检查通过，完整分项结果见项目总览。测试库/账号按runner finally清理，本轮未迁移现网或修改知识库；生产故障恢复、三库写入及性能仍未验收。

同日默认平台跨Schema事务增量已通过Data全模块真实MySQL/PostgreSQL测试与vet；新事务用例实际在MySQL运行，覆盖四操作混合提交、同key八并发只提交一次、跨Schema同ID身份、数据/outbox/savepoint回滚及持久failed、格式/权限前置失败恢复、状态核对不写入、主体隔离、当前字段及新行约束、实际目标去重、guard撤销及未知基础设施错误。另以真实并发锁验证前置拒绝等待已在途事务提交且不能覆盖committed回执。测试在独立随机库/账号执行并清理，未执行现有库迁移、重启或部署；不表示执行沙箱联合验收、生产恢复或跨来源事务已通过。

来源基本实库要求MYSQL_TEST_DSN与不同security_库的MAPPED_WRITE_TEST_DSN；隐藏目录/跨库约束补充分别使用MAPPED_WRITE_LIMITED_TEST_DSN及MAPPED_WRITE_REFERENCING_TEST_DSN。若测试MySQL启用binlog且创建触发器要求额外维护权限，可用MAPPED_WRITE_DDL_TEST_DSN仅创建/清理合成trigger，实际被认证来源连接仍沿其最小认证权限。未提供对应环境的补充用例明确跳过，不能据普通单元通过声明完整来源验收。

2026-11-08只读SQL控制台增量以`scripts/check.ps1 -SourceIntegration`完整通过八个Go模块测试及vet，另通过可信Go启动器vet。真实MySQL/PostgreSQL验证普通查询请求limit生效、四种固定排行SQL执行和系统/`af_`表过滤；PostgreSQL另以临时角色核对SELECT与schema USAGE双重权限及未知reltuples返回NULL。HTTP模块覆盖静态工具离线不连接来源、当前管理员/租户/If-Match/启停/共享来源边界，交付前撤权、注销及ETag变化后拒绝，真实query的请求上限与会话复核。用例仅创建和清理随机测试表、schema及NOLOGIN角色，没有平台迁移，不作为新生产权限、性能或三库共同认证。

2026-11-08数据库管理增量以`scripts/check.ps1 -SourceIntegration`完整通过八个Go模块测试及vet，另通过可信Go启动器vet；最终目录计数改动另通过Data真实MySQL/PostgreSQL模块测试及vet。真实数据库验证概览、目录、默认值SQL NULL/原文、中文注释、展示描述变化后结构签名保持及批量字段/主键列计数。HTTP模块回归使用既有fixture注入会话检查器，覆盖跨租户和交付前撤销管理员、注销、配置ETag更新的拒绝；该项不冒充新增完整真实登录链或生产撤权验收。没有新增平台迁移；前端交互、本地Data就绪及缓存账号登录401导致的真实浏览器验收未完成均见项目总览。

```powershell
go test ./...
```

设置`MYSQL_TEST_DSN`后，相同命令还会执行真实MySQL集成用例；来源八操作另要求`MAPPED_WRITE_TEST_DSN`指向不同且库名以`security_`开头的独立空专用MySQL测试库（测试会显式迁移控制表），未设置时明确跳过该用例。集成测试使用随机租户及 Schema，不删除或清空共享平台表；验证预览无写入、发布门禁、条件授权、幂等、唯一冲突、并发凭证、NULL/NOT、事务及 outbox 回滚和改名后的当前映射。单元测试覆盖注入参数、隐藏字段、精度边界、游标篡改及上下文隔离。检查通过不代表已完成三库认证、跨服务原子撤权或性能验收。

OntologySQL编译器和HTTP测试覆盖残缺文本与fuzz seeds、有界嵌套、精确数值/微秒、命名参数、UTF-16/CRLF、注释/转义、未支持语法拒绝，以及目录、搜索、补全不暴露隐藏模型/字段/物理映射。2026-11-07真实MySQL＋OPA集成在 `tests/integration` 的既有隔离租户内验证文本与JSON共用结果、行列权限、精确数值及游标续页；映射集成同时验证MySQL/PostgreSQL来源初页和续页的字段描述没有物理映射。当前个人知识库另经公开Cookie会话和CSRF完成442对象只读核对，结果见项目总览；没有新增业务测试对象。

`longtext` 单元回归覆盖多字节边界、4 MiB 正文的数据库值编解码、原 `text` 65535 字节边界、空值/空字符串、8 MiB 请求及尾部空白超限、DDL 映射、索引/排序拒绝和能力声明。2026-11-07 的模块测试通过，未启用数据库环境变量；`TestMySQLLongTextRoundTripAtApplicationLimit` 为待显式运行的真实 MySQL 建列、物理核验及 4 MiB 往返测试。长正文响应容量和性能仍未验收，查询应按需投影正文并选用较小分页。

2026-11-07新增数据源配置、AES-GCM身份绑定、授权拒绝及物理标识边界测试。已使用真实MySQL随机租户/随机表验证配置加密、HTTP连接与表列发现、主键和唯一/复合索引、跨租户隔离与专属目标并发冲突、ETag并发返回200/412、引用保护及停用拒绝；没有修改现有知识库定义或实例。`TestSourceCatalogRealDrivers` 与 `TestSourceHTTPConnectionAndCatalogRealDrivers` 可另外通过 `POSTGRES_SOURCE_TEST_DSN` 连接外部PostgreSQL验证，未设置时明确跳过。外部来源映射的结构执行和跨源读取结果仍须按实际运行的独立用例记录，不由连接测试代替。

同日新增 [版本HTTP生命周期](sources_version_integration_test.go)、[物理连接回归](source_versions_test.go)和[来源主表能力认证](source_version_matrix_test.go)。来源/映射/Link测试可用 `MYSQL_SOURCE_TEST_DSN` 指定独立外部MySQL，未设时回退 `MYSQL_TEST_DSN`，平台控制库仍由后者指定；PostgreSQL继续用 `POSTGRES_SOURCE_TEST_DSN`。本批实际版本及模块/真实集成/浏览器结果统一见[项目总览](../../docs/项目总览.md#当前实现与验证2026-11-06)，待适配版本不因测试入口存在而视为已认证。

同日离线迁移的真实 MySQL 定向测试已通过，覆盖完整字段及空字符串/NULL/长正文/精确数值保留、源表不变、整批准备与激活、DDL 中断恢复，以及目标接管、数据漂移、托管 Link 依赖、来源变化、缩减清单和部分准备批次的拒绝。迁移 CLI 另验证同一 MySQL 实例上的 Metadata/Data 维护锁互不自阻塞；这些隔离用例不代表跨实例持续隔离、生产恢复或性能验收。
## 2026-11-08 同源外键创建增量

显式认证/初始化的专用 MySQL 单主表，创建对象时可同时填入已发布 `foreign_key` Link 的持键字段。该动作还须具备 `link.create` 和两个端点的 `instance.read`；提交的持键对象及目标对象都执行读取行条件。两端须同源、单主表且均已初始化，目标 UUID 必须存在。跨来源、未认证目标、歧义映射和现有外键修改继续拒绝；关联表写入和端点删除不在此次开放范围。

事务持有平台 Schema/Link gate，来源事务持有写入 gate 和目标行锁，提交前复核授权。对象、外键事实、幂等回执、对象/关系 outbox 在同一来源事务中提交；不写平台影子关系表，也不宣称跨库业务原子提交。create 最小表单/能力发现仅在具备关系与端点权限时开放对应 FK 字段；提交时仍重新检查实际目标和行权限。patch 字段继续保护既有 FK。

隔离 MySQL 26.7.0 的 `TestMySQLMappedForeignKeyCreateAuthorizationAndRollback` 验证成功创建、关系权限拒绝、目标行权限拒绝、目标不存在、失败不留对象、关系事件同事务提交、既有 FK 修改与删除拒绝；原来源写入与发布排空测试通过。附加 DML-only/跨库级联账号用例未配置，明确跳过。公网来源设施初始化和真实业务导入结果分别记录，不能混作同一验收。
## Action 当前记录读取

内部 `POST /internal/execution/current-record` 仅在服务认证及原调用者浏览器会话均通过时处理。Data 根据权威生效 Action 解析读取声明，执行 `action.invoke`、`instance.read`、行条件和明确字段投影。绑定动作的内部请求另须携带 `implementationDigest`，Data 从当前动作解析 Function，校验读取声明、摘要及 `function.invoke`。协议见[调用定义](../../docs/模块/Function.md#action-读取当前记录)。

### 保存查询影响检查

`GET /internal/definitions/{id}/saved-query-impact` 要求内部服务凭据与 `X-Tenant-ID`，返回 `{"referenced":true|false}`。匹配范围沿用[本人保存查询筛选](../../docs/数据查询/DataSet.md#个人保存查询2026-11-08本批实现)。检查最多读取 201 份模板。发现直接引用即可确认存在，未发现且超过 200 份时返回 422 `saved_query_impact_budget`。查询只提供检查时的存在性，不返回所有者、模板详情或总数。

`X-Ontology-Enum-Admission: final` 要求在模板事务上复查 Enum 的影响，成功响应包含 `enumAdmissionChecked: true`。并发冲突、重试及升级条件见[Enum 停用与恢复](../../docs/发布与迁移.md#enum-停用与恢复)。

### 托管实例与关系存量检查

托管单表 Schema 的停用和受控删除还会核对保留的阶段计算投递，详见[生命周期操作影响检查](../../docs/发布与迁移.md#生命周期操作影响检查)。

`GET /internal/definitions/{id}/storage-impact` 要求内部服务凭据和 `X-Tenant-ID`，返回 `{"hasData":true|false}`。支持当前生效的平台托管单表 Schema 和托管 Link。读取权威定义后，在 Data 只读事务的同一快照内核对存储门禁及摘要，并按租户检查是否存在实例或关系事实。也支持正反向映射单表 Schema，沿用已登记来源及目录校验，只检查主表记录，按来源隔离方式应用精确租户条件。该分支在检查期间持有 Data 门禁锁。映射未就绪返回 409，暂不支持的存储返回 422。结果是检查时的快照，正式删除仍须先关闭准入，再复核存量和依赖。
## 附件与图片字段

`attachment-list` 和 `image-list` 使用同一接口。每次 PUT 追加一个文件，列表最多保留 10 个文件。GET 和 DELETE 使用 `fileId` 查询参数指定列表内服务端生成的稳定文件 ID。查询与实例读取返回 JSON 字符串形式的有序摘要数组，每项包含 `id`、`name`、`mediaType` 和 `size`。最后一个文件删除后属性恢复为 null。文件字节、摘要与实例 ETag 在同一事务内修改。连续上传使用前一次成功回执的新 ETag。

MySQL 升级须显式应用 `011_data_property_files` 与 `012_data_property_file_lists`，保留现有单文件记录及原有接口语义。PostgreSQL 17.11 在显式空库迁移时创建含列表键的文件表，不迁移已有库。

平台托管对象的 `fileKind` 属性通过 `/data/schemas/{schemaId}/instances/{entityId}/files/{fieldId}` 管理。GET 下载，图片可用 `?preview=1` 内联预览。PUT 请求体为文件字节，`name` 查询参数传文件名，DELETE 清除。PUT 和 DELETE 须携带单个强 `If-Match`，成功返回 204 和新 ETag。网关沿用当前会话及 CSRF 校验，服务端重查授权。

文件修改使用 `instance.patch` 的写字段授权。2026-11-22 云上验收发现旧制品使用错误的权限键拒绝上传，修复后隔离 MySQL 验证无写字段授权返回 403、授权上传刷新 ETag、下载内容一致及按列表文件 ID 删除成功。

单文件上限 4 MiB。图片接受 PNG、JPEG、GIF，最大边长 4096 像素。普通实例写接口拒绝直接修改文件属性。先创建记录，再上传文件。见[双库读写与 MySQL 登录联调](../../docs/数据读写.md#托管附件与图片双库复验)和[测试耗时](../../docs/帮助/performance.md#data-files)。
普通实体写入的属性类型、枚举值或可写必填属性校验失败时，Data 可在 HTTP 422 错误中返回稳定 `fieldId`。缺少未授权字段时保留通用错误。

事务实体校验失败并回滚时，失败回执可包含 `error.fieldId` 和原操作的 `error.clientKey`，用于定位客户端输入。并发冲突仍返回事务级错误。
## 记录评论

2026-12-23 [普通托管单表的记录协作](../../docs/数据读写.md#托管记录协作双库复验)已完成 MySQL 与 PostgreSQL 的处理器验证。包括评论、回复、已读状态、记录关注、收件箱和普通审批。PostgreSQL 已另验[基础记录流程](#托管记录生命周期)，[阶段审批](#阶段审批)已单独验证。见[复验入口](../../docs/开发指南.md#托管记录协作双库复验)及[性能手册](../../docs/帮助/performance.md#data-collaboration)。

`GET /data/inbox/comment-replies` 按当前会话选取每页最多 50 条未读回复候选，逐项按最新模型和行权限复核。可用 nextCursor 继续读取，游标加密且绑定租户和接收人，15 分钟后失效。权限过滤后可能返回带游标的空页。响应仅含可访问记录的模型 ID、记录 ID、回复 ID 和时间。需要显式应用 `015_data_comment_inbox_indexes` 索引迁移。

`GET .../instances/{entityId}/comment-replies` 返回当前记录内回复了当前用户评论的未读总数，以及最近 25 条未读回复的 ID 和时间。回复自己不计入通知。`PUT .../comment-replies/{replyId}` 幂等标记已读，只允许原评论作者调用。两个接口均重新校验对象读取权限。需要显式应用 `014_data_comment_reply_reads`，对象删除时同步清除已读记录。

平台托管对象提供 `GET/POST /data/schemas/{schemaId}/instances/{entityId}/comments` 和 `PATCH .../comments/{commentId}`。读取沿用对象行级读取授权。写入额外要求同一记录的 `instance.patch` 权限。POST 提交 UUID requestId，同记录同作者同正文和回复目标重试可返回已有评论。作者由会话主体生成，回复目标必须属于同一个对象，编辑仅允许原作者并校验强 If-Match。GET 每页 25 条，按创建时间和 ID 升序，返回下一页游标和当前用户的发帖能力。上线前显式应用 `013_data_record_comments`，对象删除在同一事务内清除评论。


### 记录通知历史

Data capabilities 通过 `recordNotifications: true` 声明支持。会话调用 `GET /data/inbox/notifications`，按当前租户和接收账号分页返回通知历史，包括已读项。每批最多扫描 50 条候选，逐条复核当前记录读取权限。响应包含 `data` 和可选 `nextCursor`，空页带游标时可继续翻页。游标绑定租户、账号及接口。条目包含 `id`、`kind`、`schemaId`、`recordId`、`at` 和 `read`。

首屏额外返回 `unread: { count, exact }`。按未读目标记录分组并重新授权，最多复核 50 个目标。未超预算时返回账号可访问的完整未读计数，超预算时返回已确认的下限及 `exact: false`。续页省略计数。

`PUT /data/inbox/notifications/{kind}/{schemaId}/{entityId}/{noticeId}` 幂等标记已读，成功返回 204，沿用会话写入保护及记录授权。首个类型为 `comment_reply`，与原回复收件箱共享已读状态，依赖已有 014 和 015 迁移。

隔离 MySQL HTTP 验证覆盖发送者隔离、跨页计数、已读历史、重复标记、旧收件箱同步及撤权过滤。

### 关注记录与更新通知

Data capabilities 声明 `recordFollows: true`。托管记录的 `GET /data/schemas/{schemaId}/instances/{entityId}/follow` 返回 `{following}`，PUT 和 DELETE 幂等关注和取消关注，返回 204。服务端使用当前租户、会话账号及记录读取授权。平台记录更新事务为同租户的其他关注者写入站内通知，事务失败时一并回滚。取消关注停止生成新通知，历史继续保留，删除记录清除其关注及通知。通知仅含记录标识和时间，历史、计数及标记已读均复核当前记录权限。

更新通知类型为 `record_updated`，与评论回复共用列表、分页和计数。部署前显式执行 `016_data_record_follows` 与 `017_data_record_notices` 迁移。新版历史游标包含类型，升级前签发的历史游标须从首屏重新读取。外部映射记录未开放关注。

隔离 MySQL 验证关注和已读幂等、自身更新排除、接收者隔离、撤权隐藏、取消关注和删除清理。

### 账号提及通知

托管记录创建、修改及批量事务识别字符串、文本或长文本字段中新增的 `[@显示名](#onto-mention-account-账号UUID)` 标记。每条记录一次最多新增 20 个不同账号，本人不接收通知。Data 通过 Metadata 复核同租户账号目录，再校验收件人能读取更新后的记录及包含提及的字段。校验失败回滚保存与通知，单字段重复提及、保留原标记的保存及已成功请求重放均不重复生成。

类型 `account_mention` 使用通用通知历史及标记已读接口。字段 ID 仅作服务端重新授权，响应不包含正文及字段 ID。需要先升级 Metadata，再显式应用 Data 迁移 `018_data_mention_notices`。

### 站内通知送达结果

通知历史返回授权条目的 `delivery`。已提交的站内通知返回 `channel: inbox`、`status: delivered` 和通知入箱时间 `at`。结果不随阅读状态改变。字段或记录撤权后，条目与送达结果一并过滤。协议预留可选的 `failure` 说明。已有记录的账号提及投递失败随业务事务回滚，并由 Data 为提交人保留失败类型和时间。

### 托管记录审批

Data 能力 `recordApprovals: true` 启用托管记录的 `/data/schemas/{schemaId}/instances/{entityId}/approvals`。GET 返回当前账号提交或获分派的最近 50 条记录及 `canDecide`。POST 提交 `{assignee}`，校验提交者的记录读取和更新权限、账号目录及审批人读取权限。同一记录最多有一项待办。PUT 到 `/approvals/{approvalId}` 提交 `{decision,note}`，仅分派的审批人可从 pending 转为 approved 或 returned。退回意见必填，意见最多 1000 字。两类写入成功返回 204。决定时提供的强 `If-Match` 与当前 ETag 不一致返回 412，未携带条件重复处理已结束的普通审批返回 409。读取及决定复核当前记录权限，记录删除时一并清理审批数据。

启用前显式应用 `019_data_record_approvals`。隔离 MySQL 验证提交冲突、非审批人拒绝、退回意见必填、并发决定只能有一个成功，以及按参与者隔离历史。

### 阶段审批

2026-12-23，MySQL 26.7.0 和 PostgreSQL 17.11 已使用真实平台表和 Data 处理器复验阶段审批、转派、委托、催办及条件分支组合。列表、投票和委托到期均使用平台数据库时间，手动催办从上次成功写入时刻计算冷却时间。PostgreSQL 不接受含 U+0000 的转派或委托说明。验证范围见[数据读写](../../docs/数据读写.md#托管记录流转双库复验)和[专项命令](../../docs/开发指南.md#托管记录流转双库复验)。

FLOW-02 已增加角色、用户组选择器、会签/或签、候选池内转派、手动/自动催办、限期委托与多层条件分支。定义格式与运行边界见下节。

流转进入配置了审批的阶段时，Data 核对办理人对当前记录的读写权限，并在同一事务创建待办、记录流转和事件。提交人和办理人必须是不同账号。已有待审批记录时，进入审批阶段返回 409。收件箱复用流转通知，待办由工作台记录详情显示。只有本轮办理人和提交人能从记录流程接口看到待办与进度，办理动作只允许当前仍有读写权限的办理人。普通流转在待办期间暂停。

既有审批 PUT 路由处理通过和退回。退回必须填写意见，流程审批意见最多 500 字。审批决定、记录阶段和流转事件同事务提交。发布阶段审批前须显式应用 `029_data_stage_approvals`，当前待办与转派协议还须先应用 `036_data_approval_revision`、`037_data_approval_transfers`；普通请求和启动不补表。轮次继续保存在原 JSON 绑定中，历史单人待办保持原处理方式。存量记录不自动补建审批。

#### 角色、用户组与会签或签

`LifecycleApproval` 的 `assignee`、`assigneeRoleId`、`assigneeUserGroupId` 三选一，均为同租户稳定 UUID；用户组是账号权限用户组，不是定义目录分组。`mode` 可省略或为 `any`（或签），也可为 `all`（会签）。`approveTransitionId`、`returnTransitionId` 必须是从本阶段出发的两条不同流转。已发布选择器、模式及审批流转保持锁定，不自动改变已有待办的含义。

进入阶段时，Metadata 在租户一致的身份快照中解析启用用户组成员或拥有有效角色的启用账号；有效角色包含启用用户组授予的角色。排除提交人后候选池最多 20 人，超限整次拒绝，不截断。Data 再逐人核对当前记录的 `instance.read`、`instance.patch` 及行条件，仅为符合者创建本轮任务；无人符合时整次流转回滚。成员列表仅用于本轮，后续新增成员不自动加入。

或签一人通过即进入通过流转；会签须全部通过。任一人退回即执行退回流转。结束时其余 pending 任务变为 `cancelled`，表示无需继续办理，不表示本人退回。重复或并发处理只允许一次生效。中途通过但仍等待他人时不生成新的阶段流转历史。

办理时重新核对当前成员资格、账号状态和记录读写授权；会签最后一票还复核此前所有通过者，资格或权限已失效时拒绝交付，不自动减少所需票数。恢复合法成员或权限后可重试；待办可按下节规则转派，重新组建待办仍待后续。授权规则统一见[权限设计](../../docs/权限/权限设计.md#阶段审批与选人)。

`RecordLifecycle.approvals[]` 新增可选 `mode`、`approved`、`pending`，`canDecide` 按当前权限与资格计算。只返回本人的任务 ID或提交者查看本轮的入口，不披露其他办理人的账号目录。`GET approvals` 的 `state` 扩展 `cancelled`，OntoApp 已按系统结束显示；旧客户端须先支持此状态，再发布多人审批定义。能力端点提供 `stageApprovalSelectors`、`stageApprovalModes` 与 `maxStageApprovalCandidates`。

私有 `POST /internal/identity/approval-candidates` 只由 Data 调用 Metadata，返回有界候选 ID 和身份状态，不对浏览器、OntoApp 或 MCP 开放，不传业务值。部署须先同步支持该协议的 Metadata、Data 及相应客户端，再创建新选择器定义。

#### 待办转派与轨迹

角色或用户组阶段的当前办理人，可将本人尚未决定的一个席位转派给原选择器当前候选池内、仍有记录读写权限的其他人。不能转给提交人，也不能转给本轮已承担任何席位的人；转派不合并票数，不改变本轮总人数。固定账号阶段、独立手工审批和委托不在此批范围。

`POST /data/schemas/{schemaId}/instances/{entityId}/approvals/{approvalId}/transfer` 接收 `{assignee,note,idempotencyKey}`，办理人和幂等键为 UUID，说明必填且最多 500 字。请求携带待办 GET 或 `RecordLifecycle.approvals[]` 中 `etag` 对应的强 `If-Match`；`canTransfer` 表示当前可尝试转派。服务锁定记录及任务，复核原办理人、新办理人的当前资格、业务权限和席位冲突。成功返回 `{approvalId,assignee,etag}` 及强 ETag 响应头。任务稳定 ID 保留，修订号递增，即使转回原办理人也不能使用旧凭证。被转派后原办理人不能再决定该任务。

分派变更与转派轨迹同事务写入，轨迹失败时整体回滚。相同操作者、任务、幂等键和规范化正文重试只返回原回执，不重复转派；正文不同返回冲突。回执不代表当前任务仍由最初的新办理人持有，须重新读取最新任务。重试仍要求原请求人当前能够读取并更新该记录。

`GET` 同任务的 `/transfers` 返回最近 50 条轨迹及 `hasMore`，包含操作者、原/新办理人、说明和时间；仅当前能读记录的提交人、当前或历史转派参与者可读。`GET approvals` 也保留历史转派参与者的查看范围，任务结束后仍可从工作台“查看审批记录”打开轨迹。记录或审批删除时通过外键删除轨迹。工作台转派弹窗在回执不明时保留原幂等键重试；关闭弹窗或重新加载后须先核对最新任务和轨迹。普通决定仍使用原 PUT，已处理任务不能转派。

本批新路径仅开放标准 `/api/data` 入口，OntoApp 尚无转派操作入口和业务别名，继续按原接口办理及显示当前任务。迁移及部署须显式执行，不因界面出现而视为业务环境已启用。

#### 阶段审批催办

阶段审批的原提交人，在仍有该记录读写权限时，可从工作台“查看审批记录”向单个待办的当前办理人发送站内催办。支持固定账号、角色和用户组阶段，已通过、退回或取消的任务不再催办；自动催办见下节。独立手工审批、邮件和短信继续后续。发送前后复核当前阶段、定义绑定、办理人资格和记录读写权限，转派前的旧任务凭证不能提醒新办理人。

`POST /data/schemas/{schemaId}/instances/{entityId}/approvals/{approvalId}/remind` 接收 `{idempotencyKey}`（UUID）及当前任务强 `If-Match`，返回 `{id,approvalId,at,nextAllowedAt}`。`id` 是站内通知 ID。相同任务和幂等键连同原 `If-Match` 重试只取原回执，不再次投递；修改凭证返回 `409 idempotency_conflict`。回执重放仍复核提交人当前记录读写权限，不表示任务仍待处理或仍由原办理人持有。

同一任务每五分钟最多成功催办一次，间隔跨会话、服务副本和转派保持；不同新请求在间隔内返回 `429 approval_reminder_cooldown` 和 `Retry-After` 秒数。任务锁、回执、间隔及通知在同一事务内提交，通知插入失败则整体回滚。`GET approvals` 新增可选 `canRemind` 与 `remindAfter`，表示可尝试发送及下次允许时间，正式发送始终重查。工作台网络重试保留原键；关闭记录或刷新后先核对任务状态和间隔。

通知使用已有收件箱协议，`kind=approval_reminder`，内容只标识记录，不复制业务字段或审批意见；有生效委托时发送给受托人，到期后发送给原办理人，发送前后均复核双方资格和业务权限。撤销记录读取权后不再展示或允许标记已读。OntoApp 已识别“审批待办提醒”并能打开记录、标记已读，但没有主动催办入口。新发送路径只开放标准 `/api/data`，通知标记路径沿既有标准及 OntoApp 别名开放。

启用新 Data 前须显式执行 `038_data_approval_reminders`，包括仅使用审批列表的环境；普通启动和请求不建表。回执随记录/审批删除级联清理，通知随现有记录删除逻辑清理。能力端点提供 `approvalReminders=true`、`approvalReminderIntervalSeconds=300`。本次开发仅在隔离测试库迁移，不改变已有业务环境。

#### 待办限期委托

固定账号、角色及用户组的阶段待办支持单次限期委托。原办理人保留席位及责任，受托人以自己的同租户身份和记录读写权限决定；不要求受托人加入原角色/用户组，但原办理人须继续符合原选择器和当前业务权限。禁止委托给本人、提交人或本轮其他席位的原办理人、受托人、实际决定人，禁止受托人再次委托。委托不新增业务数据权限，也不扩大会签票数。

`POST /data/schemas/{schemaId}/instances/{entityId}/approvals/{approvalId}/delegations` 接收 `{operation,delegateId?,expiresAt?,note,idempotencyKey}`，必须携带当前任务强 `If-Match`。`operation=grant` 时指定受托人 UUID 和未来30天以内的 RFC3339 截止时刻；`operation=revoke` 不携带这两个字段。说明为1～500字，幂等键为 UUID。仅原办理人在仍有记录读写权限时管理委托；新委托还检查本人资格。撤回不要求受托人仍有权限，也不因原办理人失去原角色/组资格而禁止其清除委托。成功返回 `{approvalId,etag}` 和强 ETag 响应头。同任务、原操作者、幂等键和规范化正文重放原回执；不重复执行，不将旧撤回应用到新委托。

生效期间仅受托人可以决定，原办理人须先撤回。到期按 Data 数据库时钟失效，原办理人恢复办理；到期不清除轨迹。替换、续期或转派前先撤回旧委托。决定过的任务不可改变委托；有效期内已提交的票不会单因期限过去而消失，但会签最终完成仍复核原办理人资格和实际决定人当前读写权限。受托人决定与当前任务状态同事务保存，`decidedBy` 记录实际主体。

任务 GET 与 `RecordLifecycle.approvals[]` 提供 `delegateId`、`delegateUntil`、`canDelegate`、`canRevokeDelegation` 和 `requiresDecisionETag`。凡曾被委托的任务，原审批 PUT 都必须携带最新任务强 ETag；授权及期限在决定和提交前重查。旧客户端缺少凭证时返回428，绝不按旧页面静默决定。未使用委托的任务仍兼容原 PUT，但提交了 ETag 时始终校验。OntoApp 已在办理时携带 ETag，并显示实际决定人；委托管理使用 Ontology 工作台。

`GET` 同路径返回最近50条委托/撤回记录及 `hasMore`，包括原操作者、受托人、截止时刻、说明和时间。仅当前能读记录的原/现办理人、提交人及历史受托人可查看，任务结束后仍可从审批记录进入。审计写入失败回滚整个委托变更，记录删除级联清理审计。启用新 Data 前须显式执行 `039_data_approval_delegations`，新管理路径只开放标准 `/api/data`。能力为 `approvalDelegations=true`、`maxApprovalDelegationDays=30`。长期全局代办、多人代理链和独立手工审批不在此协议中。

#### 自动审批催办

`LifecycleApproval` 可配置 `reminderAfterMinutes`、`reminderEveryMinutes`、`reminderLimit`。全部省略或为0表示关闭；启用时首次等待5～10080分钟，最多1～20次；多次提醒的间隔为5～10080分钟，单次允许间隔0。配置随定义草稿发布，可修改未来计划而不更改已发布的选人、会签模式或审批流转。

每次进入审批阶段，在创建待办的同一事务为各席位保存提醒计划。已存在的待办不会因发布新配置而补建或改变计划；即使后续配置关闭，原计划仍按原参数执行，须由提交人按下述接口停止。委托或转派不重置计划和计数。手动提醒与自动提醒共用五分钟发送间隔，自动提醒遇到手动提醒会延后，不消耗次数。

Data 的独立 Worker 每分钟扫描最多16个到期计划，每次尝试最多10秒。发送时核对原提交人当前记录读写权限、当前审批阶段、原选人约束及当前办理人/受托人的权限；使用原主体当前权限，不保留提交时的会话或授权结果。失败回滚通知和发送次数，持久记录安全错误类别并五分钟后重试；权限恢复后才可能发送。提醒通知、回执、次数和下次执行时间在同一事务提交，多 Worker 或进程重启后不会重复已提交的一次发送。

成功后从实际发送时刻等待配置间隔，不补发停机期间错过的次数。达到次数上限、审批通过/退回/取消后结束。计划最多尝试至任务创建后180天，超过时停止尝试，保留可读状态；不能将该上限理解为保证180天可用或服务延迟承诺。

`GET approvals` 可返回 `autoReminder:{status,sent,limit,nextAt?,failureCode?,canStop?}`。状态为 `active`、`completed`、`stopped`、`expired`。工作台“查看审批记录”展示进度、下次时间及失败提示。原提交人在当前仍能读写记录时，可 `POST /data/schemas/{schemaId}/instances/{entityId}/approvals/{approvalId}/reminders/stop`，携带最新任务强 `If-Match`，成功及重复停止均返回204。停止与正在发送的事务串行化，已提交的通知保留；停止返回后不会再从此计划发送。无计划时也是无操作成功。

新停止路径仅开放标准 `/api/data`。OntoApp 沿原通知协议接收自动提醒，但没有配置或停止入口。新 Data 启动前须显式执行 `040_data_approval_reminder_jobs`；普通启动和请求不迁移。能力端点返回 `approvalAutoReminders=true`。该能力仅发送已有站内通知，不执行审批决定或流程流转。

失败类型为 `account_mention_failed`，与通知历史共用分页，仅当前仍能读取该记录的提交人可见。失败不计入未读数，不支持标记已读。失败说明由预定义错误类型生成，不携带收件人或数据库错误。跨记录事务的确定失败在写入回滚后，与失败回执一并提交。单笔写入失败回滚后尝试独立写入日志。创建失败时不存在可重新授权的记录，存储不可用期间也可能无法持久化失败日志。启用前显式应用 `020_data_notice_failures`。

### 托管记录生命周期

2026-12-23 基础流程已在 MySQL 26.7.0、PostgreSQL 17.11 隔离平台库复验。各平台可用范围见[托管记录流转](../../docs/数据读写.md#托管记录流转双库复验)。双库验证覆盖通知补发、计算重试与[条件分支](../../docs/帮助/performance.md#data-routing)，另验[双库阶段审批](../../docs/帮助/performance.md#data-approvals)。见[专项命令](../../docs/开发指南.md#托管记录流转双库复验)与[手册](../../docs/帮助/performance.md#data-lifecycle)。

Schema 当前定义声明 `lifecycle` 后，托管记录可读取阶段并提交受权流转。Data 能力 `recordLifecycle: true` 启用 `/data/schemas/{schemaId}/instances/{entityId}/lifecycle`。GET 返回声明的阶段与流转、当前阶段、本账号此刻可提交的流转 ID 及最近 50 条历史。当前阶段尚未落库时按声明的初始阶段返回 `persisted: false`；记录阶段已从当前定义移除时返回 `stageUnknown: true`，并拒绝继续流转。POST 到 `/lifecycle/transitions` 提交 `{transitionId,note}`，要求当前记录的读取与更新授权及行条件，并按读取到的阶段做一次条件更新，说明最多 500 字。成功返回 204；未知流转返回 422；阶段已变化、并发流转或重复提交返回 409。创建记录时写入初始阶段，删除记录时一并清理阶段与历史。

启用前显式应用 `021_data_record_lifecycles` 与 `022_data_record_lifecycle_runs`。隔离 MySQL 验证初始阶段、流转提交与重复提交拒绝、跨阶段流转拒绝、说明预算、移除阶段后的拒绝与未知阶段报告、只读及无更新权账号的可用流转裁剪、旧记录首次流转补建阶段行，以及删除清理。外部映射模型不声明平台生命周期；流程定义的管理操作仍待接入。

#### 字段条件分支

阶段可声明 `routing:{branches:[{when,transitionId}],defaultTransitionId}`，表示进入后立即判断并自动流转。`branches` 按数组顺序匹配，使用第一个满足条件的流转；全部未命中时使用必填的默认流转。每阶段1～8个条件分支，各分支和默认项引用不同的本阶段出站流转。判断阶段不能作为初始阶段，也不能同时配置审批、计算函数或通知账号。普通阶段与审批阶段可以进入判断阶段，连续自动判断最多8层，定义中拒绝自动循环。

`when` 使用公开 `Expression`：稳定字段 ID、`eq/ne/lt/lte/gt/gte/in/notIn/isNull/isNotNull`，可嵌套 `and/or/not`。每判断阶段全部分支合计最多64个节点、4层深度，每个集合最多20项。只引用当前模型的存储标量字段，排除计算属性、文件和 longtext；布尔及枚举只做相等、集合或空值判断。int64、decimal保留字符串并使用类型化SQL比较，数值不经过浮点数。SQL空值比较为未命中，需要时显式使用空值条件。枚举使用已定义业务编码，允许匹配仍可读取的停用编码。参数、外部对象取值、脚本和关系查询不在此条件协议内。

流转时持有记录锁，先解析本次完整路径，再在同一事务保存全部阶段变化、每一步历史、最终阶段待办与原有事件。所有分支条件先校验当前执行人的字段读取权，不因前一条件已命中就跳过后续条件的权限检查；任一所需字段不可读时拒绝整次流转。后端继续复核执行人的记录读写权限，不能用定义编辑权代替业务权限。最终待办按此次流转执行人作为提交者沿用选人和不能自审规则；第二级审批可再进入判断阶段。目标无合法办理人、条件错误或事务失败时整体回滚，不保留中间判断阶段。

仅最终阶段触发通知或计算，判断阶段自身不触发。历史中自动选择的步骤新增 `automatic:true`，原手动/审批触发步骤保留原说明，后续自动步骤不复制说明或条件值。普通用户不能手工提交判断阶段的出站流转；定义发布本身不会移动存量记录。已发布阶段的分支条件、顺序、默认项和对应流转端点锁定，新增流程路径须使用新阶段；对已有分支进行修改或搬迁存量记录仍需后续显式迁移能力。分支字段纳入退役影响检查。

工作台“记录流程”提供条件组、字段、运算符、比较值、分支顺序与默认流转编辑，并在实例流程历史标注自动步骤；OntoApp接收并展示自动步骤，流程配置仍由Ontology维护。运行新 Data 前须显式执行 `041_data_lifecycle_automatic`；本次开发仅在隔离测试库迁移，普通启动不补表。能力为 `lifecycleConditionalRouting=true`、`maxLifecycleRoutingHops=8`。

### 阶段计算

2026-12-23 [阶段计算队列](lifecycle_compute.go)已在 MySQL 26.7.0 和 PostgreSQL 17.11 独立平台库验证。流转历史、事件与计算记录在同一事务落库，后台循环按数据库时间投递并以修订号核对回执。见[投递和恢复规则](../../docs/执行与调度.md#阶段计算后台投递双库复验)、[测试命令](../../docs/开发指南.md#阶段计算队列双库复验)及[实测数据](../../docs/帮助/performance.md#data-lifecycle-compute)。

Data 服务在配置 Execution 地址和内部服务凭据后启动阶段计算投递。停机时会取消在途请求，等待投递循环和其他后台任务退出再关闭数据库。Execution 已接单但 Data 尚未保存回执时，重启后继续使用原流转 ID 核对。嵌入式调用可以使用 `NewHandler` 的 `WorkerContext`，若需显式等待退出，则将其留空，独立运行 `RunLifecycleComputeWorker(ctx, cfg)` 并等待返回。

托管记录详情的 `history` 显示流转、已配置计算的创建及更新，以及显式请求 `?includeLinkEvents=true` 时本人建立或移除托管关系的阶段计算，最多 50 条。关系事件类型和计算授权见[关系触发](../../docs/执行与调度.md#托管关系的建立与移除)。创建和更新使用可选 `eventType`，查看结果与重试计算沿用原任务入口。启用前须显式迁移 Data 至 `034_data_lifecycle_run_event`。字段和部署顺序见[托管记录的创建与更新触发](../../docs/执行与调度.md#托管记录的创建与更新触发)。

当目标阶段绑定计算函数时，流转历史的可选 `compute` 返回 `status`、`failureCode` 和 `retryAllowed`。原操作者可得到已入队任务的 `invocationId`。实例读权限控制历史访问，结果由 Execution 独立授权。状态包括 `pending`、`queued`、`running`、`succeeded`、`failed`、`timed_out`、`canceled` 和 `interrupted`。

失败码 `invalid_lifecycle_event` 表示持久流转事件损坏，此项无法手动重试，其他任务继续投递。

标准工作台通过 `POST /data/schemas/{schemaId}/instances/{entityId}/lifecycle/runs/{runId}/retry-compute` 重试，使用浏览器会话、CSRF 和当前记录读写权限，成功接收请求返回 204。已成功、正在处理或超出重试范围时返回 409。身份、持久投递及迁移见[执行与调度](../../docs/执行与调度.md#job-02-记录流转触发纯计算)。

### 流程流转通知

成功流转时，仍可读取记录的同租户关注者和待审批处理人（排除流转操作者）在同一事务内收到 `lifecycle_transition` 通知。目标阶段可通过 `notifyAccountIds` 配置最多 20 个账号 UUID，合并后去重。首次和重试都按原流转目标阶段读取当前定义中的配置；记录流程响应省略账号 ID。每位接收人以流转执行 ID 为通知 ID。每次通知或重试最多复核 200 位去重后的接收人，超限记为通知失败。接收人授权复核共用独立的 3 秒时限，超时按通知失败处理。失败或已过期的流转不产生通知，记录撤权时历史及计数重新过滤。通知条目不包含阶段名称或流转意见，详情由记录权限控制。复用已有通知表。通知语句失败且事务可继续时，流转仍提交，授权历史返回 `notificationFailed: true`。历史提供经过筛选的 `notificationFailureCode`，包括授权不可用、授权变化、人数超限和通用投递失败。需要显式应用 Data 迁移 `023_data_lifecycle_notice_failure` 和 `024_data_lifecycle_notice_failure_code`。流转历史仅在当前查看者为原操作者且符合当前编辑权限和行条件时返回 `notificationRetryAllowed: true`。原操作者可通过 Data 服务的 `POST /data/schemas/{schemaId}/instances/{entityId}/lifecycle/runs/{runId}/retry-notification` 重试，需仍有记录读写权限。重试使用重试时的关注者与待审批处理人，沿用原流转执行 ID，再次失败时保留失败标记并更新失败类别，成功后清除失败标记并返回 204，重复请求也返回 204。标准网关与 OntoApp 别名已接入流转读取、提交和通知重试路由。隔离 Nginx 通过 99 项检查。工作台与 OntoApp 均已接入手动重试。阶段审批待办或自动路由阻止新的手动流转时，重试资格仍按当前记录编辑权限和原任务的各自条件计算。通知补发不改变原审批、阶段或计算状态。Data 后台每分钟最多领取 16 条失败通知，单条领取后五分钟内不会被其他批次重复领取。后台使用原操作者账号的当前记录读写权限，不依赖原浏览器会话；账号停用、撤权或记录无法访问时不补发。每次尝试最长 10 秒。自动补发限于流转提交后的 24 小时，超时后保留失败状态及授权手动重试。需要显式应用 Data 迁移 `025_data_lifecycle_notice_retry`。隔离 MySQL 已验证两次扫描只补发一次。

团队查询模板可生成个人结果快照，或按原浏览器会话授权周期刷新。启用前显式应用迁移 `035_data_saved_query_snapshots`。API、到期与预算见[团队模板的个人快照与订阅](../../docs/数据查询/DataSet.md#团队模板的个人快照与订阅)。

托管树与 DAG 的单跳导航、边维护、对象事务及有界邻域支持业务上下文实例。参数与预算见[Link](../../docs/模块/Link.md#业务上下文内的拓扑)。

## 全文检索入口

MySQL 与 PostgreSQL 平台的托管单表及外部 MySQL 正向、反向单主表使用 `POST /data/search`；只有默认托管允许 `POST /data/schemas/{schemaId}/search-index/rebuild`。授权目录字段可选返回 `searchable`；索引通过 Schema 的 `indexes[].type="fulltext"` 声明。正向单主表受控发布创建/追加真实 ngram 索引，排空源写门禁并核对实际目录签名；回执或审计失败沿原发布恢复。反向发布只校验已有索引。来源物理索引目录可选返回 `type="fulltext"`。协议、限制、实测和失败恢复统一见 [全文检索](../../docs/数据查询/全文检索.md)。PostgreSQL 需要上述函数迁移。全文接口未接入 QuerySpec 或 SDK；未执行现有业务库建索引或部署。
