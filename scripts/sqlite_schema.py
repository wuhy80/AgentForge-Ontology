"""从已停写的本地 SQLite 快照读取目录，生成新建平台托管 Schema 的请求。"""

import argparse
import json
from contextlib import closing
from pathlib import Path
import re
import sqlite3
import sys
import unicodedata
import uuid


def snapshot(path):
    path = Path(path).resolve(strict=True)
    if not path.is_file() or any(Path(str(path) + suffix).exists()
                                 for suffix in ("-wal", "-shm", "-journal")):
        raise ValueError("请提供已停写、无日志旁文件的独立快照")
    if sqlite3.sqlite_version_info < (3, 37):
        raise ValueError("需要 SQLite 3.37 或以上版本")
    return sqlite3.connect(path.as_uri() + "?mode=ro&immutable=1", uri=True)


def name(value):
    if (not value or value.strip() != value or len(value) > 128
            or any(unicodedata.category(c) == "Cc" for c in value)):
        raise ValueError("名称或目录标识为空、过长、含控制字符或首尾空白")
    return unicodedata.normalize("NFC", value)


def tables(db):
    return sorted(row[1] for row in db.execute("PRAGMA main.table_list")
                  if row[2] == "table" and not row[1].lower().startswith("sqlite_"))


def draft(db, table, category, group, title=None):
    if table not in tables(db):
        raise ValueError("未找到普通业务表")
    ddl, = db.execute(
        "SELECT sql FROM main.sqlite_schema WHERE type='table' AND name=?", (table,)
    ).fetchone()
    # Some constraints have no catalog flag. Reject ambiguous syntax, including
    # comments that could split a keyword sequence. Never run the stored DDL.
    if re.search(r"/\*|--|\b(CHECK|COLLATE|CONFLICT|AUTOINCREMENT|WITHOUT|DESC|"
                 r"DEFERRABLE|REFERENCES|UNIQUE|DEFAULT|GENERATED)\b", ddl, re.I):
        raise ValueError("表包含暂不支持的约束、注释或保留词")
    if db.execute("SELECT 1 FROM main.sqlite_schema WHERE tbl_name=? "
                  "AND type IN ('index','trigger') LIMIT 1", (table,)).fetchone():
        raise ValueError("暂不支持附加索引或触发器")
    rows = db.execute('SELECT name,type,"notnull",dflt_value,pk,hidden '
                      "FROM pragma_table_xinfo(?, 'main') ORDER BY cid", (table,)).fetchall()
    if not 1 <= len(rows) <= 128:
        raise ValueError("属性数须为 1 至 128")
    fields, indexes, seen = [], [], set()
    for raw, declared, required, default, key, hidden in rows:
        field = name(raw)
        if field.casefold() in seen:
            raise ValueError("规范化后的属性名称重复")
        seen.add(field.casefold())
        kind = declared.upper()
        if hidden or default is not None or kind not in {"INT", "INTEGER", "TEXT"}:
            raise ValueError("仅支持普通 INT、INTEGER、TEXT 列，且不能带默认值")
        prop = {"name": field, "dataType": "text" if kind == "TEXT" else "int64",
                "required": bool(required or key), "nullable": not (required or key)}
        if key:
            if key != 1 or kind != "INTEGER":
                raise ValueError("仅支持 INTEGER PRIMARY KEY 单列主键")
            prop["id"] = str(uuid.uuid4())
            indexes.append({"name": "来源主键", "unique": True, "fieldIds": [prop["id"]]})
        fields.append(prop)
    return {"kind": "schema", "name": name(table if title is None else title),
            "categoryId": name(category), "groupId": name(group),
            "schema": {"mode": "schema_2_db", "storageLayout": "single",
                       "properties": fields, "indexes": indexes}}


def main():
    cli = argparse.ArgumentParser(description=__doc__)
    sub = cli.add_subparsers(dest="command", required=True)
    sub.add_parser("list", help="列出普通业务表").add_argument("database")
    request = sub.add_parser("draft", help="输出新建 Schema 请求 JSON")
    for arg in ("database", "table", "category", "group"):
        request.add_argument(arg)
    request.add_argument("--name", help="新模型名称，默认使用表名")
    args = cli.parse_args()
    try:
        with closing(snapshot(args.database)) as db:
            db.execute("PRAGMA trusted_schema=OFF")
            db.execute("PRAGMA query_only=ON")
            result = (tables(db) if args.command == "list" else
                      draft(db, args.table, args.category, args.group, args.name))
            sys.stdout.buffer.write((json.dumps(result, ensure_ascii=False, indent=2) + "\n").encode())
    except ValueError as err:
        cli.error(str(err))
    except (sqlite3.Error, OSError):
        cli.error("无法读取快照或写出结果，请检查路径、权限与 SQLite 文件格式")


if __name__ == "__main__":
    main()
