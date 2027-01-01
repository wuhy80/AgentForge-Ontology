"""Preview or explicitly apply enum-only changes to an existing category."""
import argparse
import json
from pathlib import Path
import re
import sys

from rdflib.exceptions import ParserError

from tools.knowledge_base.client import ApiFailure, Client, ImportFailure
from tools.ontology_enum_write import enum_payload, publish_enum
from tools.ontology_import import digest, name
from tools.ontology_preflight import inspect_target
from tools.ontology_receipt import Receipt
from tools.ontology_target import MAX_ITEMS, read_group, read_target


def candidates(plan, source, catalog, group):
    if plan["blocked"]:
        raise ImportFailure("计划含冲突或待复核步骤，请先运行 ontology_preflight")
    current = {name(row["definition"]["name"]).casefold(): row for row in catalog["current"].values()}
    steps = []
    for step in plan["steps"]:
        if step["kind"] != "enum" or step["action"] not in ("create", "append"):
            raise ImportFailure("仅支持枚举创建与追加，发现其他变更，整批停止")
        key = step["name"].casefold()
        item = source[key]
        old = current.get(key)
        if (old is None) != (step["action"] == "create"):
            raise ImportFailure("枚举与当前状态不一致")
        directory = catalog["category"]
        payload = enum_payload(directory["tenantId"], directory["id"], group, item, old)
        offset = len(old["definition"]["enum"]["values"]) if old else 0
        steps.append({"name": item["name"], "action": step["action"],
                      "description": item["description"],
                      "groupId": payload["groupId"], "id": payload.get("id"),
                      "values": payload["enum"]["values"][offset:]})
    if len(catalog["current"]) + sum(s["id"] is None for s in steps) > MAX_ITEMS:
        raise ImportFailure("创建后超过目标目录复核预算")
    return steps


def migrate(args, client):
    if (args.apply is None) != (args.receipt is None):
        raise ImportFailure("--apply 和 --receipt 必须同时提供")
    if args.apply is not None and not re.fullmatch("[0-9a-f]{64}", args.apply):
        raise ImportFailure("执行摘要格式错误")
    report, source, catalog = inspect_target(args, client)
    group = read_group(client, args.tenant, args.category, args.group)
    steps = candidates(report["plan"], source, catalog, args.group)
    plan = {"target": dict(report["target"], groupId=args.group, groupName=group["name"]),
            "sourceSha256": report["sourceSha256"], "steps": steps}
    checksum = digest({"operation": "enum-migration", "preflight": report["sha256"],
                       "group": group, "plan": plan})
    if args.apply is None:
        return dict(plan, sha256=checksum, previewOnly=True)
    if args.apply != checksum:
        raise ImportFailure("执行摘要不一致，请重新预览")
    with Receipt(args.receipt, checksum, len(steps)) as record:
        for index, step in enumerate(steps, 1):
            if (group != read_group(client, args.tenant, args.category, args.group)
                    or catalog != read_target(client, args.tenant, args.category)):
                raise ImportFailure("执行期间目标目录发生变化，请检查回执并重新预览")
            record(stage="step", index=index, name=step["name"], action=step["action"])
            active = publish_enum(client, args.tenant, args.category, args.group,
                                  source[step["name"].casefold()], catalog["current"].get(step["id"]), record)
            identity = active["definition"]["id"]
            if identity != step["id"] and (step["id"] or identity in catalog["current"]):
                raise ImportFailure("发布后的枚举标识与预期不符")
            catalog["current"][identity] = active
            record(stage="done", index=index, id=identity)
        record(stage="complete")
    return {"sha256": checksum, "completed": len(steps), "previewOnly": False}


def main(argv=None):
    parser = argparse.ArgumentParser(description="预览枚举迁移，显式提供摘要和新回执路径后执行")
    parser.add_argument("source", type=Path)
    for option in ("url", "tenant", "username", "category", "group"):
        parser.add_argument("--" + option, required=True)
    parser.add_argument("--apply")
    parser.add_argument("--receipt", type=Path)
    args = parser.parse_args(argv)
    try:
        client = Client(args.url)
        try:
            result = migrate(args, client)
        finally:
            client.logout()
        print(json.dumps(result, ensure_ascii=False, sort_keys=True, indent=2))
        return 0
    except ApiFailure as error:
        print(f"目标 API 请求失败（HTTP {error.status}），请核对回执", file=sys.stderr)
    except ImportFailure as error:
        print(error, file=sys.stderr)
    except FileExistsError:
        print("回执文件已存在，拒绝覆盖", file=sys.stderr)
    except (ParserError, ValueError, KeyError, TypeError, AttributeError, OSError, EOFError):
        print("迁移未确认，请核对来源、目标和回执", file=sys.stderr)
    return 1


if __name__ == "__main__":
    raise SystemExit(main())
