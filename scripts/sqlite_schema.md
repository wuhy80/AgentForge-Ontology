# SQLite 离线目录与模型草稿

用于将本地 SQLite 表的列声明整理为一个**新建平台托管模型**的请求。仅访问目录，输出 UTF-8 JSON。此工具不注册 SQLite 在线数据源，不复制业务行，不连接 Ontology，也不执行保存、发布或迁移。

## 使用

使用 Python 3.10 及以上版本，标准库须链接 SQLite 3.37 或更高版本。先通过原应用的备份功能生成独立、一致且不再写入的本地快照。请勿直接复制正在使用的数据库文件。读取采用只读不可变模式，发现 WAL、SHM 或回滚日志旁文件时会拒绝打开。

在仓库根目录列出普通业务表名称，再为指定表生成单个请求。以下分类、分组标识须替换为当前租户已有目录的稳定 ID。

```powershell
python scripts/sqlite_schema.py list "C:\snapshots\example.db"
python scripts/sqlite_schema.py draft "C:\snapshots\example.db" customers category-id group-id --name 客户
```

请核对输出中的名称、分类、分组、属性、可空性和唯一索引。确认后可由已有定义编辑权限的客户端将 JSON 作为 `POST /api/metadata/definitions` 请求体，沿用当前会话与 CSRF 机制。该请求仅用于新建，不能覆盖已有草稿。预览和发布按 [Schema 规则](../docs/模块/Schema.md) 执行。

## 表结构边界

- 生成 `schema_2_db / single`，保留 1 至 128 个普通属性及声明顺序。`INT`、`INTEGER` 转为 `int64`，`TEXT` 转为有平台长度限制的 `text`。不检查 SQLite 已有行的实际类型、长度或内容。
- `NOT NULL` 转为必填，普通可空列允许空值。`INTEGER PRIMARY KEY` 转为必填属性和唯一索引，提供一个新的属性 ID 供索引引用。模型对象 ID 由平台独立管理，来源主键的行号分配行为不会延续，后续新增记录需填写该属性。
- 不支持视图、虚拟表、复合主键、附加索引、外键、触发器、生成列、默认值、自增声明、其他类型与无法表达的约束。为防忽略未支持的表语义，包含注释或约束关键字的标识符也可能被拒绝。失败时以非零状态退出，不产生部分请求。
- 运行 `python -B -m unittest discover -s scripts -p test_sqlite_schema.py -v` 可使用临时 SQLite 文件复验，无须现有业务库。
