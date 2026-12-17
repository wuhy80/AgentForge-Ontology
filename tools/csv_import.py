"""Preview and resume CSV or XLSX create imports through the public API."""
from __future__ import annotations

import argparse
import csv
from datetime import datetime
import getpass
import hashlib
import io
import json
import os
from pathlib import Path
import re
import sys
import tempfile
from urllib.parse import quote, urlencode
import uuid

from tools.knowledge_base.client import Client, ImportFailure


def json_bytes(value):
    return json.dumps(value, ensure_ascii=False, separators=(",", ":"), sort_keys=True).encode("utf-8")


def convert(value, field):
    kind = field["dataType"]
    if kind in ("string", "text", "longtext"):
        if kind == "string" and len(value) > 255:
            raise ValueError("字符串超过长度预算")
        if kind != "string" and len(value.encode("utf-8")) > (65535 if kind == "text" else 4194304):
            raise ValueError("文本超过长度预算")
        return value
    if kind == "int64" and re.fullmatch(r"-?(?:0|[1-9][0-9]{0,18})", value):
        if -(2**63) <= int(value) < 2**63:
            return value
    if kind == "decimal" and re.fullmatch(r"-?[0-9]+(?:\.[0-9]+)?", value):
        whole, _, fraction = value.lstrip("-").partition(".")
        scale = field.get("scale", 0)
        if len(whole.lstrip("0")) <= field["precision"] - scale and len(fraction) <= scale:
            return value
    if kind == "boolean" and value in ("true", "false"):
        return value == "true"
    if kind == "uuid":
        if str(uuid.UUID(value)) == value:
            return value
    if kind == "timestamp" and re.fullmatch(r"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d{1,6})?(?:Z|[+-]\d\d:\d\d)", value):
        datetime.fromisoformat(value)
        return value
    raise ValueError("值不符合字段类型")


def prepare(content, mapping, record, chunk_size):
    reader = csv.reader(io.StringIO(content.decode("utf-8-sig"), newline=""), strict=True)
    header = next(reader, [])
    return prepare_rows(header, enumerate(reader, 1), mapping, record, chunk_size, "CSV")


def prepare_xlsx(client, content, sheet, mapping, record, chunk_size):
    schema_id = record["definition"]["id"]
    query = {"format": "xlsx"}
    if sheet is not None:
        query["sheet"] = sheet
    path = "/api/data/schemas/" + quote(schema_id, safe="") + "/import-preview?" + urlencode(query)
    preview = client.request("POST", path, etag=record["etag"], binary=content)
    if (preview["schemaId"] != schema_id or preview["schemaEtag"] != record["etag"]
            or not preview["sheetName"] or (sheet is not None and preview["sheetName"] != sheet)):
        raise ImportFailure("工作表预览与当前模型、修订或工作表不一致")
    if preview["issues"]:
        issue = preview["issues"][0]
        raise ImportFailure(f"工作表第 {issue['rowNumber']} 行、第 {issue['column']} 列有问题（{issue['code']}），请修正原文件")
    allowed = {field["id"] for field in preview["fields"]}
    rows = ((row["rowNumber"], row["cells"]) for row in preview["rows"])
    return prepare_rows(preview["headers"], rows, mapping, record, chunk_size, "XLSX", allowed)


def prepare_rows(header, rows, mapping, record, chunk_size, file_format, allowed=None):
    schema = record["definition"].get("schema")
    if record["status"] != "active" or not schema or schema["storageLayout"] != "single":
        raise ImportFailure("需要已生效的单表 Schema")
    if schema["mode"] != "schema_2_db" and not (schema["mode"] == "db_2_schema" and schema.get("storageBinding")):
        raise ImportFailure("需要已生效的单表 Schema")
    if not isinstance(mapping, dict) or not mapping or any(not isinstance(v, str) for v in mapping.values()) or len(set(mapping.values())) != len(mapping):
        raise ImportFailure(f"映射须将 {file_format} 列名一对一映射到稳定字段 ID")
    fields = {field["id"]: field for field in schema["properties"]}
    for field in fields.values():
        if field.get("enumId"):
            raise ImportFailure("命令行导入暂不支持含枚举字段的 Schema")
    for field_id in mapping.values():
        field = fields.get(field_id)
        if not field or field.get("readOnly") or field.get("fileKind") or (allowed is not None and field_id not in allowed):
            raise ImportFailure(f"字段不可作为导入目标：{field_id}")
    for field in fields.values():
        if field.get("required") and field.get("default") is None and field["id"] not in mapping.values():
            raise ImportFailure(f"缺少必填字段映射：{field['id']}")
    if not header or len(set(header)) != len(header) or set(mapping) - set(header):
        raise ImportFailure(f"{file_format} 表头重复、缺失或与映射不匹配")
    selected = [(header.index(column), fields[field]) for column, field in mapping.items()]
    chunks, current, current_bytes = [], [], 0
    previous_line = 1
    for index, row in rows:
        if file_format == "XLSX":
            if type(index) is not int or index <= previous_line:
                raise ImportFailure("工作表原始行号缺失或顺序不正确")
            previous_line = index
        if len(row) != len(header):
            raise ImportFailure(f"记录 {index} 列数与表头不一致")
        values = {}
        for position, field in selected:
            value = row[position]
            if file_format == "XLSX" and value == "":
                if field.get("required") and field.get("default") is None:
                    raise ImportFailure(f"工作表第 {index} 行、第 {position + 1} 列缺少必填值")
                continue
            if value == "" and field["dataType"] not in ("string", "text", "longtext"):
                if field.get("nullable"):
                    values[field["id"]] = None
                    continue
            try:
                values[field["id"]] = convert(value, field)
            except (ValueError, KeyError) as error:
                if file_format == "XLSX":
                    raise ImportFailure(f"工作表第 {index} 行、第 {position + 1} 列类型校验失败") from error
                raise ImportFailure(f"记录 {index} 字段 {field['id']} 类型校验失败") from error
        operation = {"schemaId": record["definition"]["id"], "schemaEtag": record["etag"],
                     "operation": "create", "clientKey": str(index), "values": values}
        size = len(json_bytes(operation)) + 1
        if size > 7 * 1024 * 1024:
            raise ImportFailure(f"记录 {index} 超过分块请求预算")
        if current and (len(current) == chunk_size or current_bytes + size > 7 * 1024 * 1024):
            chunks.append(current)
            current, current_bytes = [], 0
        current.append(operation)
        current_bytes += size
    if not current:
        raise ImportFailure(f"{file_format} 没有数据记录")
    chunks.append(current)
    return chunks


def write_state(path, state):
    temp = None
    try:
        with tempfile.NamedTemporaryFile(dir=path.parent, delete=False) as stream:
            temp = Path(stream.name)
            stream.write(json_bytes(state))
            stream.flush()
            os.fsync(stream.fileno())
        os.replace(temp, path)
    finally:
        if temp is not None:
            temp.unlink(missing_ok=True)


def apply(client, path, identity, chunks, progress=print):
    initial = {"manifest": identity, "id": uuid.uuid4().hex, "next": 0}
    try:
        with path.open("xb") as stream:
            stream.write(json_bytes(initial))
            stream.flush()
            os.fsync(stream.fileno())
    except FileExistsError:
        pass
    state = json.loads(path.read_bytes())
    if (state["manifest"] != identity or not re.fullmatch(r"[a-f0-9]{32}", state["id"])
            or type(state["next"]) is not int or not 0 <= state["next"] <= len(chunks)):
        raise ImportFailure("状态文件与本次用户、Schema、输入或分块参数不一致")
    for index in range(state["next"], len(chunks)):
        body = {"idempotencyKey": f"csv:{state['id']}:{index}", "operations": chunks[index]}
        result = client.request("POST", "/api/data/transactions", body)
        if result.get("status") != "committed" or result.get("committed") is not True:
            error = result.get("error") or {}
            raise ImportFailure(f"第 {index + 1} 块未提交，记录 {error.get('clientKey', '未知')}，"
                                f"字段 {error.get('fieldId', '未知')}，错误码 {error.get('code', 'unknown')}")
        state["next"] = index + 1
        write_state(path, state)
        progress(f"已确认 {index + 1}/{len(chunks)} 块")


def read_limited(path, limit):
    with path.open("rb") as stream:
        data = stream.read(limit + 1)
    if len(data) > limit:
        raise ImportFailure(f"{path.name} 超过 {limit} 字节预算")
    return data


def prepare_manifest(path, client, tenant, chunk_size):
    parts = json.loads(read_limited(path, 65536))
    if not isinstance(parts, list) or not 1 <= len(parts) <= 40:
        raise ImportFailure("导入清单需要 1 至 40 组模型、CSV 和字段映射")
    chunks = []
    for part in parts:
        if not isinstance(part, dict) or set(part) != {"schemaId", "csv", "mapping"}:
            raise ImportFailure("清单每项须提供 schemaId、csv 和 mapping")
        schema_id = part["schemaId"]
        if not isinstance(schema_id, str) or not isinstance(part["csv"], str):
            raise ImportFailure("模型 ID 与 CSV 路径须为文本")
        record = client.request("GET", "/api/metadata/definitions/" + quote(schema_id, safe=""))
        if record["definition"]["id"] != schema_id or record["definition"]["tenantId"] != tenant:
            raise ImportFailure("清单中的模型与返回的租户或 ID 不一致")
        content = read_limited(path.parent / part["csv"], 32 * 1024 * 1024)
        batch = prepare(content, part["mapping"], record, chunk_size)
        if not batch or len(chunks) + len(batch) > 40:
            raise ImportFailure("各 CSV 至少需要一行，整个任务最多 40 块")
        chunks.extend(batch)
        if len(json_bytes(chunks)) > 8 * 1024 * 1024 - 1024:
            raise ImportFailure("清单规范化后的数据超过请求预算")
    return chunks


def main():
    parser = argparse.ArgumentParser(description="预检或续跑 CSV / XLSX 创建导入")
    parser.add_argument("--url", required=True)
    parser.add_argument("--tenant", required=True)
    parser.add_argument("--username", required=True)
    parser.add_argument("--schema")
    files = parser.add_mutually_exclusive_group()
    files.add_argument("--csv", type=Path)
    files.add_argument("--xlsx", type=Path)
    parser.add_argument("--sheet", help="XLSX 工作表名称，省略时选第一张")
    parser.add_argument("--mapping", type=Path)
    parser.add_argument("--manifest", type=Path, help="按清单顺序预检、提交或修正多来源任务")
    parser.add_argument("--state", type=Path)
    parser.add_argument("--chunk-size", type=int, default=25, choices=range(1, 101), metavar="1..100")
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--apply", action="store_true")
    mode.add_argument("--submit", type=uuid.UUID, metavar="任务UUID")
    mode.add_argument("--status", type=uuid.UUID, metavar="任务UUID")
    mode.add_argument("--cancel", type=uuid.UUID, metavar="任务UUID")
    mode.add_argument("--pause", type=uuid.UUID, metavar="任务UUID")
    mode.add_argument("--resume", type=uuid.UUID, metavar="任务UUID")
    mode.add_argument("--correct", type=uuid.UUID, metavar="任务UUID")
    mode.add_argument("--skip-rows", type=uuid.UUID, metavar="任务UUID")
    parser.add_argument("--revision", type=int, help="待处理失败块的修订号")
    parser.add_argument("--row-key", action="append", default=[], help="跳过的当前块记录键，可重复指定")
    args = parser.parse_args()
    client = None
    keep_session = False
    try:
        if args.skip_rows:
            if args.revision is None or args.revision < 0 or not args.row_key or len(set(args.row_key)) != len(args.row_key):
                raise ImportFailure("跳过记录须指定 --revision 及至少一个互不重复的 --row-key")
        elif args.revision is not None or args.row_key:
            raise ImportFailure("--revision 和 --row-key 仅用于 --skip-rows")
        job_id = args.status or args.cancel or args.pause or args.resume or args.skip_rows
        file_path = args.csv or args.xlsx
        if args.sheet is not None and (not args.xlsx or not args.sheet):
            raise ImportFailure("--sheet 须与 --xlsx 一起提供非空工作表名称")
        if args.manifest and (args.apply or job_id or args.schema or file_path or args.mapping or args.state):
            raise ImportFailure("--manifest 用于预检、--submit 或 --correct，模型、CSV 和映射由清单指定")
        if job_id:
            if args.xlsx:
                raise ImportFailure("--xlsx 用于预检、--submit 或 --correct")
            client = Client(args.url)
            client.login(args.tenant, args.username, getpass.getpass("密码："))
            path = f"/api/data/csv-imports/{job_id}"
            if args.skip_rows:
                result = client.request("PUT", path + "/failed-chunk",
                                        {"revision": args.revision, "skipClientKeys": args.row_key})
            elif args.pause or args.resume:
                job = client.request("GET", path)
                if "controlRevision" not in job:
                    raise ImportFailure("当前服务未提供导入任务暂停与继续功能")
                result = client.request("PUT", path + "/pause",
                                        {"paused": bool(args.pause), "controlRevision": job["controlRevision"]})
            else:
                result = client.request("GET" if args.status else "DELETE", path)
            print(json.dumps(result, ensure_ascii=False))
            return 0
        if not args.manifest and not all((args.schema, file_path, args.mapping)):
            raise ImportFailure("预检、提交和修正须提供 --schema、--csv 或 --xlsx，以及 --mapping")
        if args.xlsx and (args.apply or args.state):
            raise ImportFailure("XLSX 使用 --submit 和服务端任务状态，不接受 --apply 或 --state")
        if args.apply and not args.state:
            raise ImportFailure("执行导入须提供 --state")
        if args.state and args.state.resolve() in (file_path.resolve(), args.mapping.resolve()):
            raise ImportFailure("状态文件不能覆盖输入文件")
        client = Client(args.url)
        session = client.login(args.tenant, args.username, getpass.getpass("密码："))
        user = session["user"]
        csv.field_size_limit(4 * 1024 * 1024)
        if args.manifest:
            chunks = prepare_manifest(args.manifest, client, user["tenantId"], args.chunk_size)
        else:
            content = read_limited(file_path, (8 if args.xlsx else 32) * 1024 * 1024)
            mapping = json.loads(read_limited(args.mapping, 65536))
            record = client.request("GET", "/api/metadata/definitions/" + quote(args.schema, safe=""))
            if record["definition"]["id"] != args.schema or record["definition"]["tenantId"] != user["tenantId"]:
                raise ImportFailure("返回的 Schema 或租户与请求不一致")
            if args.apply and (record["definition"].get("schema") or {}).get("storageBinding"):
                raise ImportFailure("映射单表请使用 --submit 提交可恢复导入任务")
            if args.xlsx:
                chunks = prepare_xlsx(client, content, args.sheet, mapping, record, args.chunk_size)
                if len(chunks) > 40 or len(json_bytes(chunks)) > 8 * 1024 * 1024 - 1024:
                    raise ImportFailure("XLSX 任务最多 40 块，且须符合 8 MiB 请求预算")
            else:
                chunks = prepare(content, mapping, record, args.chunk_size)
        print(f"预检通过，共 {sum(map(len, chunks))} 条记录，{len(chunks)} 块")
        if args.submit:
            print(f"任务 ID：{args.submit}", flush=True)
            keep_session = True  # A lost response may still have admitted the job.
            first = chunks[0][0]
            body = {"schemaId": first["schemaId"], "schemaEtag": first["schemaEtag"], "chunks": chunks}
            if args.manifest:
                body["multiSource"] = True
            result = client.request("POST", "/api/data/csv-imports", body, idempotency_key=str(args.submit))
            print(json.dumps(result, ensure_ascii=False))
        if args.correct:
            path = f"/api/data/csv-imports/{args.correct}"
            job = client.request("GET", path)
            if (job["status"] != "failed" or job["totalChunks"] != len(chunks)
                    or not 0 <= job["completedChunks"] < len(chunks)):
                raise ImportFailure("任务当前状态或文件分块与原导入不匹配")
            index = job["completedChunks"]
            skipped = {entry["clientKey"] for entry in job.get("skipped", []) if entry["chunk"] == index + 1}
            chunk = [row for row in chunks[index] if row["clientKey"] not in skipped]
            result = client.request("PUT", path + "/failed-chunk", {"revision": job["revision"], "chunk": chunk})
            print(json.dumps(result, ensure_ascii=False))
        if args.apply:
            identity = {"origin": client.base_url, "tenant": user["tenantId"], "subject": user["id"],
                        "schema": args.schema, "etag": record["etag"], "chunkSize": args.chunk_size,
                        "csv": hashlib.sha256(content).hexdigest(), "mapping": hashlib.sha256(json_bytes(mapping)).hexdigest()}
            apply(client, args.state, identity, chunks)
    except ImportFailure as error:
        print(error, file=sys.stderr)
        return 1
    except (OSError, ValueError, TypeError, KeyError, csv.Error) as error:
        print(f"无法处理导入文件或状态（{type(error).__name__}）", file=sys.stderr)
        return 1
    finally:
        if client is not None and not keep_session:
            try:
                client.logout()
            except ImportFailure:
                pass
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
