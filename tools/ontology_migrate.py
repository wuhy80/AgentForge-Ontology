"""Preview or explicitly apply enum and managed schema additions."""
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
from tools.ontology_schema_write import publish_schema, schema_payload
from tools.ontology_target import MAX_ITEMS, read_group, read_target


def active_enums(catalog):
    return {name(row["definition"]["name"]).casefold(): row
            for row in catalog["current"].values()
            if row["status"] == "active" and row["definition"]["kind"] == "enum"}


def bindings(item, enums, created):
    result = []
    for _, field in sorted(item["fields"].items()):
        if not field.get("enum"):
            continue
        ref = field["enum"].casefold()
        if ref not in enums:
            raise ImportFailure("枚举未在目标分类生效或缺少前置创建步骤")
        definition = enums[ref]["definition"]
        binding = {"field": field["name"], "enum": definition["name"]}
        if ref in created:
            binding["createStep"] = created[ref]
        else:
            binding["enumId"] = definition["id"]
        result.append(binding)
    return result


def parent_record(item, models):
    if not item.get("parent"):
        return None
    parent = models.get(item["parent"].casefold())
    if not parent or parent["status"] != "active" or parent["definition"]["kind"] != "schema":
        raise ImportFailure("父模型尚未在目标分类生效或缺少前置创建步骤")
    return parent


def parent_binding(parent, created, enums):
    definition = parent["definition"]
    key = name(definition["name"]).casefold()
    model = definition["schema"]
    inherited = []
    by_id = {row["definition"]["id"]: row["definition"]["name"] for row in enums.values()}
    for field in model["properties"]:
        detail = {k: field[k] for k in ("id", "name", "dataType", "nullable", "required", "readOnly",
                                        "precision", "scale") if k in field}
        if "default" in field:
            detail["hasDefault"] = True
        if field.get("enumId"):
            detail["enum"] = by_id[field["enumId"]]
        inherited.append(detail)
    result = {"name": definition["name"], "inheritedFields": inherited,
              "inheritedIndexes": [{k: idx[k] for k in ("name", "id", "type", "unique", "fieldIds") if k in idx}
                                   for idx in model.get("indexes", [])]}
    if key in created:
        result["createStep"] = created[key]
    else:
        result["schemaId"] = definition["id"]
    return result


def candidates(plan, source, catalog, group):
    if plan["blocked"]:
        raise ImportFailure("计划含冲突或待复核步骤，请先运行 ontology_preflight")
    current = {name(row["definition"]["name"]).casefold(): row for row in catalog["current"].values()}
    parents = {(row["definition"]["schema"].get("baseSchemaRef") or {}).get("id")
               for view in ("current", "drafts") for row in catalog[view].values()
               if row["definition"]["kind"] == "schema"}
    enums = active_enums(catalog)
    models = {key: row for key, row in current.items() if row["definition"]["kind"] == "schema"}
    created = {}
    steps = []
    for step in plan["steps"]:
        kind = step["kind"]
        if kind not in ("enum", "schema") or step["action"] not in ("create", "append"):
            raise ImportFailure("仅支持枚举和平台单表模型创建与追加，发现其他变更，整批停止")
        key = step["name"].casefold()
        item = source[key]
        old = current.get(key)
        if (old is None) != (step["action"] == "create"):
            raise ImportFailure("定义与当前状态不一致")
        directory = catalog["category"]
        if kind == "schema" and old and old["definition"]["id"] in parents:
            raise ImportFailure("目标模型有可见子模型或子模型草稿，暂不支持继承族追加")
        args = (directory["tenantId"], directory["id"], group, item, old)
        parent = None
        if kind == "enum":
            collection = "values"
            payload = enum_payload(*args)
        else:
            collection = "properties"
            refs = bindings(item, enums, created)
            parent = parent_record(item, models)
            payload = schema_payload(*args, enums=enums, parent=parent)
        # Materialize each planned definition locally for later steps. Synthetic
        # IDs match server ID lengths for budgets and never enter write requests.
        projected = payload
        if not old:
            created[key] = len(steps) + 1
            projected = dict(payload, tenantId=directory["tenantId"], id=f"pending:{created[key]:028d}")
        records = enums if kind == "enum" else models
        records[key] = dict(status="active", etag="0" * 64, definition=projected)
        offset = len(old["definition"][kind][collection]) if old else 0
        steps.append({"name": item["name"], "kind": kind, "action": step["action"],
                      "description": item["description"],
                      "groupId": payload["groupId"], "id": payload.get("id"),
                      collection: [dict(member) for member in payload[kind][collection][offset:]]})
        if kind == "schema":
            if parent:
                steps[-1]["parentBinding"] = parent_binding(parent, created, enums)
                steps[-1]["properties"] = [p for p in steps[-1]["properties"] if not p.get("inheritedFrom")]
            if refs:
                steps[-1]["enumBindings"] = refs
                for prop in steps[-1]["properties"]:
                    if prop.get("enumId", "").startswith("pending:"):
                        del prop["enumId"]
            steps[-1]["storageEffect"] = ("追加可空列并刷新存量记录 ETag" if old else "在默认平台库创建托管单表")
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
    checksum = digest({"operation": "definition-migration", "preflight": report["sha256"],
                       "group": group, "plan": plan})
    if args.apply is None:
        return dict(plan, sha256=checksum, previewOnly=True)
    if args.apply != checksum:
        raise ImportFailure("执行摘要不一致，请重新预览")
    with Receipt(args.receipt, checksum, len(steps), target=plan["target"]) as record:
        published = {}
        for index, step in enumerate(steps, 1):
            if (group != read_group(client, args.tenant, args.category, args.group)
                    or catalog != read_target(client, args.tenant, args.category)):
                raise ImportFailure("执行期间目标目录发生变化，请检查回执并重新预览")
            record(stage="step", index=index, name=step["name"], action=step["action"], kind=step["kind"])
            item = source[step["name"].casefold()]
            params = (client, args.tenant, args.category, args.group, item, catalog["current"].get(step["id"]), record)
            if step["kind"] == "enum":
                active = publish_enum(*params)
            else:
                options = {"enums": active_enums(catalog)}
                if "parentBinding" in step:
                    binding = step["parentBinding"]
                    parent_id = (published[binding["createStep"]] if "createStep" in binding
                                 else binding["schemaId"])
                    options["parent"] = catalog["current"][parent_id]
                active = publish_schema(*params, **options)
            identity = active["definition"]["id"]
            if identity != step["id"] and (step["id"] or identity in catalog["current"]):
                raise ImportFailure("发布后的定义标识与预期不符")
            catalog["current"][identity] = active
            published[index] = identity
            record(stage="done", index=index, id=identity)
        record(stage="complete")
    return {"sha256": checksum, "completed": len(steps), "previewOnly": False}


def main(argv=None):
    parser = argparse.ArgumentParser(description="预览枚举和平台单表模型迁移，显式提供摘要和新回执路径后执行")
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
