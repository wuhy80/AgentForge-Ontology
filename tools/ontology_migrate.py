"""Preview or explicitly apply enum, managed schema and ordinary link additions."""
import argparse
import json
from pathlib import Path
import re
import sys

from rdflib.exceptions import ParserError

from tools.knowledge_base.client import ApiFailure, Client, ImportFailure
from tools.ontology_enum_write import enum_payload, publish_enum
from tools.ontology_family_plan import family_projection, parent_id
from tools.ontology_family_publish import publish_family
from tools.ontology_import import digest, name
from tools.ontology_link_write import link_payload, model_roles, publish_link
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


def managed_selection(requested, source, current):
    selected = set()
    for title in requested:
        key = name(title).casefold()
        if key in selected or source.get(key, {}).get("kind") != "link":
            raise ImportFailure("--managed-link 须指定来源图中不重复的关系业务名")
        old = current.get(key)
        if old:
            relation = old["definition"].get("link", {})
            if (relation.get("storageBinding") or {}).get("mode") != "managed":
                raise ImportFailure("已有关系未使用托管存储，不能原地转换")
        selected.add(key)
    return selected


def link_step(payload, item, created):
    relation = dict(payload["link"])
    for side in model_roles(item):
        title = item[side]
        identity = relation.pop(side + "SchemaId")
        step = created.get(title.casefold())
        relation[side] = ({"name": title, "createStep": step} if step else
                          {"name": title, "schemaId": identity})
    storage = "关系表"
    if relation.get("temporal"):
        storage = "时间关系表"
    elif relation.get("ordered"):
        storage = "有序成员关系表"
    elif relation.get("composition"):
        storage = "组合归属关系表"
        relation.setdefault("requiredOwner", False)
        relation.setdefault("cascadeDeleteParts", False)
    elif relation.get("topology"):
        storage = "树关系表" if relation["topology"] == "tree" else "DAG 关系表"
        if "context" in relation:
            storage += "，按上下文实例隔离"
    return {"name": item["name"], "kind": "link", "action": "create", "id": None,
            "description": item["description"], "groupId": payload["groupId"], "link": relation,
            "storageEffect": f"在默认平台库创建托管{storage}，不迁移关系事实"}


def candidates(plan, source, catalog, group, managed_links=()):
    if plan["blocked"]:
        raise ImportFailure("计划含冲突或待复核步骤，请先运行 ontology_preflight")
    current = {name(row["definition"]["name"]).casefold(): row for row in catalog["current"].values()}
    selected = managed_selection(managed_links, source, current)
    parents = {parent_id(row) for row in catalog["current"].values()}
    draft_parents = {parent_id(row) for row in catalog["drafts"].values()}
    changing = {s["name"].casefold() for s in plan["steps"]}
    enums = active_enums(catalog)
    models = {key: row for key, row in current.items() if row["definition"]["kind"] == "schema"}
    created = {}
    steps = []
    for step in plan["steps"]:
        kind = step["kind"]
        key = step["name"].casefold()
        item = source[key]
        old = current.get(key)
        directory = catalog["category"]
        if kind == "link":
            if old or key not in selected or step["action"] != "create":
                raise ImportFailure("新增关系须用 --managed-link 逐项指定业务名，已有关系不能变更，整批停止")
            payload = link_payload(directory["tenantId"], directory["id"], group, item, models)
            steps.append(link_step(payload, item, created))
            continue
        if kind not in ("enum", "schema") or step["action"] not in ("create", "append"):
            raise ImportFailure("发现不支持的定义变更，整批停止")
        if (old is None) != (step["action"] == "create"):
            raise ImportFailure("定义与当前状态不一致")
        if kind == "schema" and old and old["definition"]["id"] in draft_parents:
            raise ImportFailure("目标模型有未处理的子模型草稿")
        args = (directory["tenantId"], directory["id"], group, item, old)
        parent = None
        if kind == "enum":
            collection = "values"
            payload = enum_payload(*args)
        else:
            collection = "properties"
            refs = bindings(item, enums, created)
            parent = parent_record(item, models)
            family = old is not None and old["definition"]["id"] in parents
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
            if payload["schema"].get("abstract"):
                steps[-1]["abstract"] = True
            if parent:
                steps[-1]["parentBinding"] = parent_binding(parent, created, enums)
                steps[-1]["properties"] = [p for p in steps[-1]["properties"] if not p.get("inheritedFrom")]
            if refs:
                steps[-1]["enumBindings"] = refs
                for prop in steps[-1]["properties"]:
                    if prop.get("enumId", "").startswith("pending:"):
                        del prop["enumId"]
            steps[-1]["storageEffect"] = ("追加可空列并刷新存量记录 ETag" if old else "在默认平台库创建托管单表")
            if steps[-1].get("abstract"):
                steps[-1]["storageEffect"] = ("向抽象模型的托管空表追加可空列，仍禁止直接创建实例"
                                              if old else "创建抽象模型的托管空表，禁止直接创建实例")
            if family:
                expected, ancestors = family_projection(catalog, payload, enums)
                if ancestors:
                    steps[-1]["familyAncestors"] = [
                        dict(id=row["definition"]["id"], name=row["definition"]["name"], etag=row["etag"],
                             abstract=row["definition"]["schema"].get("abstract", False))
                        for row in ancestors]
                members = []
                for identity, definition in expected.items():
                    title = name(definition["name"]).casefold()
                    if identity != payload["id"] and title in changing:
                        raise ImportFailure("整族追加不能同时修改后代的本地声明")
                    models[title] = dict(status="active", etag="0" * 64, definition=definition)
                    members.append(dict(id=identity, name=definition["name"],
                                        abstract=definition["schema"].get("abstract", False),
                                        etag=catalog["current"][identity]["etag"]))
                steps[-1].update(familyMembers=members,
                                 storageEffect="整族暂停读写，逐表追加可空列并刷新存量记录 ETag，统一激活")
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
    steps = candidates(report["plan"], source, catalog, args.group, args.managed_link)
    plan = {"target": dict(report["target"], groupId=args.group, groupName=group["name"]),
            "sourceSha256": report["sourceSha256"], "steps": steps}
    warnings = []
    for step in steps:
        link = step.get("link", {})
        if link.get("requiredOwner"):
            warnings.append({"name": step["name"], "option": "requiredOwner",
                             "message": f"启用强制归属，模型「{link['target']['name']}」的所有部件都须有整体。"
                                        "执行时服务端将检查存量部件，未归属的部件会阻止发布。"})
        if link.get("cascadeDeleteParts"):
            warnings.append({"name": step["name"], "option": "cascadeDeleteParts",
                             "message": "允许后续显式级联删除部件，此开关发布后不能更改。本次迁移不会删除记录。"})
    if warnings:
        plan["warnings"] = warnings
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
            elif step["kind"] == "link":
                models = {}
                for side in model_roles(item):
                    binding = step["link"][side]
                    endpoint = (published[binding["createStep"]] if "createStep" in binding
                                else binding["schemaId"])
                    models[binding["name"].casefold()] = catalog["current"][endpoint]
                active = publish_link(client, args.tenant, args.category, args.group, item, models, record)
            else:
                options = {"enums": active_enums(catalog)}
                if "parentBinding" in step:
                    binding = step["parentBinding"]
                    parent_id = (published[binding["createStep"]] if "createStep" in binding
                                 else binding["schemaId"])
                    options["parent"] = catalog["current"][parent_id]
                if "familyMembers" in step:
                    payload = schema_payload(*params[1:6], **options)
                    expected, ancestors = family_projection(catalog, payload, options["enums"])
                    current = {key: catalog["current"][key] for key in expected}
                    updated = publish_family(client, args.tenant, current, expected, record,
                                             ancestors=ancestors, enums=options["enums"])
                    catalog["current"].update(updated)
                    active = updated[step["id"]]
                else:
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
    parser = argparse.ArgumentParser(description="预览枚举、托管单表和关系迁移，显式提供摘要和新回执路径后执行")
    parser.add_argument("source", type=Path)
    for option in ("url", "tenant", "username", "category", "group"):
        parser.add_argument("--" + option, required=True)
    parser.add_argument("--apply")
    parser.add_argument("--managed-link", action="append", default=[], metavar="业务名",
                        help="显式选择新建托管关系，可重复指定不同关系")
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
        if error.status == 503 and error.code == "schema_family_activation_pending":
            print("继承族定义已提交，但尚未确认全部激活。请核对回执，按原发布计划恢复，勿重新迁移。", file=sys.stderr)
        elif error.status == 503 and error.code in ("schema_family_not_completed", "schema_family_commit_pending"):
            print("继承族准备或提交尚未确认。请用 ontology_recover 核对原发布，勿重新迁移。", file=sys.stderr)
        elif error.status == 422 and error.code == "composition_orphans":
            print("存量部件缺少组合归属，未确认发布。请核对回执和草稿，先处理部件归属。", file=sys.stderr)
        else:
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
