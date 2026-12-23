# 共享存储模块

当前模块使用 Go 1.26。`database/sql` 和 GORM v2 共用连接池。默认平台驱动认证 MySQL 26.7.0，未知产品/版本明确拒绝，不以“8或更新”无限放行。PostgreSQL 17.11 已有显式注册的存储适配包。默认注册表仍只启用 MySQL。[Execution](../../services/execution/README.md#构建与启动) 可为新空库单独注册 PostgreSQL，[Metadata](../../services/metadata/README.md#postgresql-空库迁移) 也可选择独立 PostgreSQL 新库。[Data](../../services/data/README.md#postgresql-平台空库迁移) 提供 PostgreSQL 平台空库显式迁移，运行时仍使用 MySQL。Data 外部来源独立使用公共版本检测。达梦尚未适配。模块负责连接、事务及平台迁移设施，不包含五类定义、实例或任务的业务仓储。

```go
engine, err := storage.Open(ctx, storage.Config{
    Driver: "mysql", DSN: os.Getenv("MYSQL_DSN"),
    MaxOpen: 10, MaxIdle: 5,
})
if err != nil { return err }
defer engine.Close()
```

DSN 必须指向已有数据库，禁止 `multiStatements` 和 `interpolateParams`。连接超时默认 5 秒，时间解码采用 UTC；凭据不写入日志。`Open` 不建表、不执行迁移。池的默认上限为 10，默认空闲连接不超过 5，最大连接寿命为 5 分钟。注册表必须在首次打开前完成配置，此后只读。

公共版本API为 `DatabaseVersionOptions()`、`ValidateDatabaseVersionPolicy(driver,policy,expected)` 和 `InspectDatabaseVersion(ctx,QueryRower,driver,policy,expected)`，返回产品、完整版本、系列、适配范围和内部签名；错误为不含底层驱动错误的 `VersionError{Code,Message}`。平台 MySQL 与 Data 外部来源分别在物理连接建立或重建时检测。平台独立认证范围、连接池规则和确切依赖见[存储引擎](../../docs/存储引擎.md#版本能力登记2026-11-07首批实现)。

`Engine.WithTx(ctx, func(*sql.Tx) error)` 创建 READ COMMITTED 本地事务，回调失败或 panic 时回滚。`Engine.WithSession(ctx, func(*Session) error)` 在同一个事务中混用参数化 SQL 和固定记录的 ORM `Create`，不会额外打开一个事务外连接。提交失败可能表示提交结果未知，应由业务用例按操作 ID 核对，不自动重做。

## 显式注册 PostgreSQL

调用方从 `github.com/wuhy80/AgentForge-Ontology/libs/storage/postgresql` 导入适配包。在专用注册表首次打开前注册。示例中的连接配置由调用方提供，必须指向已创建的独立数据库。打开连接只检查配置，不创建表。

```go
registry := storage.NewRegistry()
if err := postgresql.Register(registry); err != nil { return err }
engine, err := registry.Open(ctx, storage.Config{Driver: "postgresql", DSN: dsn})
if err != nil { return err }
defer engine.Close()
return postgresql.Migrate(ctx, engine, "example", []storage.Migration{
    {ID: "001", SQL: "CREATE TABLE public.example_items (id BIGINT PRIMARY KEY)"},
})
```

- 使用带用户名、主机和库名的 `postgres://` 或 `postgresql://` URL。可配置 sslmode、sslrootcert、sslcert、sslkey、connect_timeout、application_name。拨号默认超时 5 秒。直接 SQL 使用 `$1` 等占位符。固定 ORM 表名使用不超过 63 字节的 ASCII 标识符。
- 使用专用数据库和可信的 public 模式，避免授予不受信任的账号在该模式创建对象的权限。每次从池复用连接都会额外查询会话配置。版本范围与检查项见[存储引擎](../../docs/存储引擎.md#postgresql-存储适配器)。
- 仅在显式迁移命令中调用 `postgresql.Migrate`。每项使用可信的单条 PostgreSQL DDL，首个词须为 CREATE、ALTER、DROP、COMMENT 或 TRUNCATE。按操作 ID 和 SQL 原文校验记录，批次回滚后可重试。提交响应丢失时先核对迁移表，禁止改写已登记的 SQL。不要向该适配器提交 MySQL 脚本。
- 需要与 DDL 同时提交初始化数据时，`postgresql.MigrateWithSetup` 在同一事务中执行服务提供的初始化函数。函数收到本次实际应用的迁移 ID 集合，原批次重放时集合为空，仍可核对已有记录。函数返回错误会回滚全批，禁止在其中提交、回滚或调用外部服务。

### 动态结构连接

应用运行时会修改列类型或数值精度的 PostgreSQL 平台库，应在独立注册表中调用 `postgresql.RegisterDynamicSchema(registry)`。它和 `postgresql.Register` 注册同一驱动名，二者选其一。动态模式使用 pgx 的 `QueryExecModeDescribeExec`，执行前获取参数和结果类型，保留扩展协议和参数绑定，不跨语句复用旧的返回列描述。相比命中已有预处理缓存，每次执行可能增加网络往返。显式预处理的语句仍由调用方管理。

Data 的新库迁移和托管表验证使用动态模式。其他服务的普通注册行为保持不变。双连接复验见[手册](../../docs/帮助/performance.md#data-alteration)。

## MySQL 显式迁移

服务的迁移命令调用 `Migrate(ctx, engine.DB(), service, migrations)`；每个 `Migration{ID, SQL}` 仅包含一条由服务维护的可信语句。迁移按当前数据库及服务名取得 MySQL `GET_LOCK`，专用连接持续持锁并执行 DDL、写入 `af_storage_migrations`，最后在同一连接释放锁。锁等待上限为 5 秒。记录成功的迁移重跑不执行 SQL；修改已登记语句会因校验和冲突而拒绝。

MySQL DDL 不可由外层事务回滚。语句执行前先持久化 `running`，成功后才确认 `succeeded`；执行失败登记 `needs_repair`。再次遇到 `running` 或 `needs_repair` 会拒绝自动重跑，包括“DDL 已完成但成功记录丢失”的窗口。

恢复应先核对目标实际结构，必要时由受控运维流程向前修复，再调用 `CompleteMigration` 并提供检查完整目标结构的 verifier。该接口在同一迁移锁内检查、确认记录，不重新执行原 DDL。模块没有“忽略失败继续执行”或盲目标记成功的入口；应用启动不应自动调用恢复。

## 验证

在仓库根目录执行 `python -B scripts/test-data-docker.py storage`，自动准备和清理专用的两个隔离库。PostgreSQL 用例需要可建表、创建测试角色及中断自己测试连接的权限。它使用单独的 `POSTGRES_STORAGE_TEST_DSN`，不会复用外部映射来源。不要指向现有业务库。

```powershell
$env:GOWORK = 'off'
go test ./...
go vet ./...
```

离线测试使用专用 SQL driver fixture，验证 ORM/SQL 的真实连接绑定、共同提交/回滚、panic 回滚、迁移中断拒绝重放、校验和变化及结构核对失败。它不模拟或认证 MySQL 方言。

设置 `MYSQL_TEST_DSN` 后额外执行真实 MySQL 验证，未设置时跳过。必须使用可丢弃的测试数据库。`TestMySQLPlatformReconnect` 只调整测试连接的会话时区，验证重连时拒绝配置变化并恢复。其余用例验证 ORM 与 SQL 同事务、并发迁移和结构核对后恢复，结束后删除随机命名的测试表及对应迁移记录。以上测试不代表三库兼容性或性能验收。
