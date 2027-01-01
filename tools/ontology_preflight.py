"""Review an export against the signed-in user's visible target. No publishing."""
import argparse
from collections import defaultdict
import getpass
import hashlib
import json
from pathlib import Path
import re
import sys

from rdflib.exceptions import ParserError

from tools.knowledge_base.client import ApiFailure, Client, ImportFailure
from tools.ontology_check import MAX_GRAPH_BYTES, parse_graph
from tools.ontology_diff import compare, definitions
from tools.ontology_export import export_graph
from tools.ontology_import import digest, name
from tools.ontology_plan import preview
from tools.ontology_target import read_target


def snapshot(client, tenant, category):
    catalog = read_target(client, tenant, category)
    records = {key: row for key, row in catalog["current"].items()
               if row["definition"]["kind"] in ("schema", "enum", "link")}
    return catalog, export_graph(records, "https://example.invalid/ontology/", client)


def conflicts(source, target, catalog):
    issues = defaultdict(list)
    drafts = catalog["drafts"]
    for row in drafts.values():
        key = name(row["definition"]["name"]).casefold()
        if key in source:
            issues[key].append("目标存在同名草稿。")
    active = {key for key, row in catalog["current"].items() if row["status"] == "active"}
    for identity, row in catalog["current"].items():
        item = row["definition"]
        key = name(item["name"]).casefold()
        if key not in source:
            continue
        if identity in drafts:
            issues[key].append("目标当前定义有未处理的草稿。")
        if identity not in active or item["kind"] in ("action", "function") or key not in target:
            issues[key].append("名称已被停用定义、执行定义或未完整导出的关系占用。")
        elif item["kind"] == "schema":
            model = item["schema"]
            parent = (model.get("baseSchemaRef") or {}).get("id")
            if parent and parent not in active:
                issues[key].append("目标父模型不在可见生效范围内。")
            for field in model["properties"]:
                if (field.get("deprecated") or field.get("fileKind")
                        or any(field.get(ref) and field[ref] not in active
                               for ref in ("enumId", "inheritedFrom"))):
                    issues[key].append("目标含退役、文件属性或不可见的字段引用，需人工复核。")
                    break
        elif item["kind"] == "enum":
            if any(option.get("deprecated") and option["code"] in source[key].get("options", {})
                   for option in item["enum"]["values"]):
                issues[key].append("目标退役枚举编码仍被占用。")
    return issues


def inspect_target(args, client):
    with args.source.open("rb") as stream:
        content = stream.read(MAX_GRAPH_BYTES + 1)
    source = definitions(parse_graph(content))
    user = client.login(args.tenant, args.username, getpass.getpass("密码："))["user"]
    if user["tenantId"] != args.tenant or not isinstance(user["id"], str) or not user["id"].strip():
        raise ImportFailure("登录租户不符或用户标识缺失")
    catalog, graph = snapshot(client, args.tenant, args.category)
    target = definitions(parse_graph(graph))
    if (catalog, graph) != snapshot(client, args.tenant, args.category):
        raise ImportFailure("复核期间目标目录或可见定义发生变化，请重试")
    plan = preview(source, target, blockers=conflicts(source, target, catalog))
    report = {"target": {"url": client.base_url, "tenant": args.tenant, "category": args.category},
              "sourceSha256": hashlib.sha256(content).hexdigest(),
              "diff": compare(source, target), "plan": plan}
    checksum = digest({"report": report, "userId": user["id"], "catalog": catalog,
                       "projection": hashlib.sha256(graph).hexdigest()})
    return dict(report, sha256=checksum), source, catalog


def review(args, client):
    if args.confirm is not None and not re.fullmatch("[0-9a-f]{64}", args.confirm):
        raise ImportFailure("确认值须为 64 位小写 SHA-256 摘要")
    report, _, _ = inspect_target(args, client)
    if args.confirm is not None:
        if args.confirm != report["sha256"]:
            raise ImportFailure("计划摘要与确认值不同，请重新核对预览")
        if report["plan"]["blocked"]:
            raise ImportFailure("存在冲突或待复核步骤，无法确认")
    return dict(report, confirmed=args.confirm is not None)


def main(argv=None):
    parser = argparse.ArgumentParser(description="在线只读复核目标分类，不执行迁移")
    parser.add_argument("source", type=Path)
    for option in ("url", "tenant", "username", "category"):
        parser.add_argument("--" + option, required=True)
    parser.add_argument("--confirm", help="再次复核并比对首次报告的 sha256")
    args = parser.parse_args(argv)
    try:
        client = Client(args.url)
        try:
            report = review(args, client)
        finally:
            client.logout()
        print(json.dumps(report, ensure_ascii=False, sort_keys=True, indent=2))
        return 0
    except ApiFailure as error:
        print(f"目标 API 请求失败（HTTP {error.status}）", file=sys.stderr)
    except ImportFailure as error:
        print(error, file=sys.stderr)
    except (ParserError, ValueError, KeyError, TypeError, AttributeError, OSError, EOFError):
        print("无法读取来源文件、登录会话或目标定义", file=sys.stderr)
    return 1


if __name__ == "__main__":
    raise SystemExit(main())
