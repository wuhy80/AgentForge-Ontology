"""Review an exported RDF definition graph and publish it into a new category."""
import argparse
from copy import deepcopy
import getpass
import hashlib
import json
from pathlib import Path
import sys
import unicodedata
from urllib.parse import quote, unquote
from uuid import UUID, uuid5

from rdflib import URIRef
from rdflib.exceptions import ParserError
from rdflib.namespace import OWL, RDF, RDFS, XSD

from tools.knowledge_base.client import Client, ImportFailure
from tools.ontology_check import check_graph, read_graph
from tools.ontology_composition import composition_cardinality
from tools.ontology_order import ordered_cardinality
from tools.ontology_temporal import temporal_cardinality
from tools.ontology_topology import topology_cardinality


TYPES = {XSD.string: "string", XSD.long: "int64", XSD.decimal: "decimal",
         XSD.boolean: "boolean", XSD.dateTime: "timestamp"}
COMPOSITION_SWITCHES = {"requiredOwner": "强制归属", "cascadeDeleteParts": "级联删除部件"}


def name(value):
    value = unicodedata.normalize("NFC", value.strip())
    if not 1 <= len(value) <= 128 or any(unicodedata.category(c) == "Cc" for c in value):
        raise ImportFailure("名称须为 1 至 128 个字符，且不能包含控制字符")
    return value


def plan_import(graph, url, tenant, username, category, group, managed_links=()):
    report = check_graph(graph)
    base = report["namespace"]
    definitions, names = [], set()

    def vocab(key):
        return URIRef(base + "vocab/" + key)

    def label(node, predicate=RDFS.label):
        return name(str(graph.value(node, predicate)))

    def add(node, kind, body):
        title = label(node)
        if title.casefold() in names:
            raise ImportFailure("目标分类内的定义名称重复")
        names.add(title.casefold())
        definitions.append({"iri": str(node), "kind": kind, "name": title,
                            "description": str(graph.value(node, RDFS.comment) or ""), kind: body})

    for node in sorted(graph.subjects(RDF.type, vocab("Enum"))):
        values = []
        for option in sorted(graph.objects(node, vocab("value"))):
            code = str(graph.value(option, vocab("code")))
            if code != code.strip() or len(code.encode()) > 128:
                raise ImportFailure("枚举编码含首尾空白或超过 128 字节")
            values.append({"code": code, "label": label(option)})
        if not 1 <= len(values) <= 1024:
            raise ImportFailure("每个枚举须有 1 至 1024 个值")
        add(node, "enum", {"values": values})

    declared, effective = set(), {}
    roots, family_sizes = {}, {}
    abstract_models = {item["iri"] for item in report["schemas"] if item.get("abstract")}
    for item in sorted(report["schemas"], key=lambda s: (s["ancestorCount"], s["iri"])):
        node, parent = URIRef(item["iri"]), item["parent"]
        root = roots[item["iri"]] = roots[parent] if parent else item["iri"]
        family_sizes[root] = family_sizes.get(root, 0) + 1
        if item["ancestorCount"] > 8 or family_sizes[root] > 32:
            raise ImportFailure("同一继承族最多 32 个模型，每个模型最多 8 层祖先")
        fields = set(graph.objects(node, vocab("field")))
        inherited = effective.get(parent, set())
        if not inherited <= fields or (fields - inherited) & declared:
            raise ImportFailure("继承字段缺失，或同一字段由多个类声明")
        minimum = 0 if item["iri"] in abstract_models else 1
        if not minimum <= len(fields) <= 128 or len({label(f).casefold() for f in fields}) != len(fields):
            raise ImportFailure("模型最多有 128 个名称互异的有效字段，具体类至少须有一个字段")
        properties = []
        for field in sorted(fields - inherited):
            datatype = TYPES[graph.value(field, RDFS.range)]
            prop = {"iri": str(field), "name": label(field), "dataType": datatype, "nullable": True}
            if datatype == "decimal":
                prop.update(precision=38, scale=10)
            enum = graph.value(field, vocab("enum"))
            if enum:
                prop["enumId"] = str(enum)
            properties.append(prop)
        schema = {"mode": "schema_2_db", "storageLayout": "single", "properties": properties}
        if item["iri"] in abstract_models:
            schema["abstract"] = True
        if parent:
            schema["baseSchemaRef"] = {"id": parent}
        add(node, "schema", schema)
        declared.update(fields)
        effective[item["iri"]] = fields

    managed = {base + "link/" + quote(key, safe="") for key in managed_links}
    if len(managed) != len(managed_links):
        raise ImportFailure("托管关系不能重复选择")

    def link_order(node):
        # Each publish must already have a path from a root, even inside a cycle.
        depth = 0
        if (node, vocab("composition"), None) in graph:
            depth = report["compositionDepths"][str(graph.value(node, RDFS.domain))]
        return depth, str(node)

    for node in sorted(graph.subjects(RDF.type, OWL.ObjectProperty), key=link_order):
        link = {"sourceSchemaId": str(graph.value(node, RDFS.domain)),
                "targetSchemaId": str(graph.value(node, RDFS.range)),
                "forwardName": label(node, vocab("forwardLabel")),
                "reverseName": label(node, vocab("reverseLabel")),
                "onDelete": "restrict"}
        if link["sourceSchemaId"] in abstract_models or link["targetSchemaId"] in abstract_models:
            raise ImportFailure("导入关系的两端须为具体模型，不能引用抽象模型")
        if graph.value(node, vocab("ordered")) is not None:
            link.update(ordered=True, cardinality=str(graph.value(node, vocab("orderedCardinality"))))
        if graph.value(node, vocab("composition")) is not None:
            link.update(composition=True, cardinality=str(graph.value(node, vocab("compositionCardinality"))))
            for key in COMPOSITION_SWITCHES:
                if str(graph.value(node, vocab(key))) == "true":
                    link[key] = True
        topology = graph.value(node, vocab("topology"))
        if topology is not None:
            link.update(topology=str(topology), cardinality=str(graph.value(node, vocab("topologyCardinality"))))
        context = graph.value(node, vocab("context"))
        if context is not None:
            if topology is None:
                raise ImportFailure("旧图中的上下文关系缺少拓扑和基数，仅供展示，请重新导出定义图")
            link["contextSchemaId"] = str(context)
        if graph.value(node, vocab("temporal")) is not None:
            link.update(temporal=True, cardinality=str(graph.value(node, vocab("temporalCardinality"))))
        props = list(graph.objects(node, vocab("linkProperty")))
        if props:
            props.sort(key=lambda p: int(graph.value(p, vocab("propertyIndex"))))
            # check_graph already requires both cardinalities to agree.
            link.setdefault("cardinality", str(graph.value(node, vocab("propertyCardinality"))))
            link["properties"] = [dict(iri=str(p), name=label(p), dataType=TYPES[graph.value(p, RDFS.range)])
                                  for p in props]
        # Older ordinary links had no cardinality annotation.
        link.setdefault("cardinality", str(graph.value(node, vocab("cardinality")) or "N:M"))
        if str(node) in managed:
            managed.remove(str(node))
            link["storageBinding"] = {"mode": "managed"}
        elif link.get("ordered") or link.get("composition") or topology is not None or link.get("temporal") or props:
            raise ImportFailure("有序成员、组合归属、拓扑、时间或属性关系须用 --managed-link 显式选择托管存储")
        add(node, "link", link)
    if managed:
        raise ImportFailure("指定的托管关系不在定义图中")
    if not definitions:
        raise ImportFailure("图中没有可导入的定义")
    return {"url": url, "tenant": tenant, "username": username, "category": name(category),
            "group": name(group), "namespace": base, "definitions": definitions}


def digest(plan):
    encoded = json.dumps(plan, ensure_ascii=False, sort_keys=True, separators=(",", ":")).encode()
    return hashlib.sha256(encoded).hexdigest()


def source_link_id(iri, base):
    return unquote(iri.removeprefix(base + "link/"))


def preview(plan):
    result = {"sha256": digest(plan), "plan": plan}
    warnings = []
    for item in plan["definitions"]:
        enabled = [f"{title}（{key}）" for key, title in COMPOSITION_SWITCHES.items() if item.get("link", {}).get(key)]
        if enabled:
            warnings.append({"linkId": source_link_id(item["iri"], plan["namespace"]),
                             "message": "此组合关系将启用" + "、".join(enabled)})
    if warnings:
        result["warnings"] = warnings
    return result


def field_ids(item, group):
    # The freshly created group is the namespace. Recompute the assignment
    # offline without relying on the order or labels in a server response.
    return {field["iri"]: str(uuid5(UUID(group), field["iri"]))
            for field in item[item["kind"]].get("properties", [])}


def resolve(item, ids, category, group, fields=None):
    payload = deepcopy(item)
    del payload["iri"]
    payload.update(categoryId=category, groupId=group)
    if "schema" in payload:
        schema = payload["schema"]
        if "baseSchemaRef" in schema:
            ref = schema["baseSchemaRef"]
            ref["id"] = ids[ref["id"]]
        for field in schema["properties"]:
            iri = field.pop("iri")
            if fields is not None:
                field["id"] = fields[iri]
            if "enumId" in field:
                field["enumId"] = ids[field["enumId"]]
    if "link" in payload:
        if fields is None and payload["link"].get("properties"):
            fields = field_ids(item, group)
        for prop in payload["link"].get("properties", []):
            prop["id"] = fields[prop.pop("iri")]
        for key in ("sourceSchemaId", "targetSchemaId"):
            payload["link"][key] = ids[payload["link"][key]]
        if "contextSchemaId" in payload["link"]:
            payload["link"]["contextSchemaId"] = ids[payload["link"]["contextSchemaId"]]
    return payload


def receipt_header(plan):
    return dict(stage="start", sha256=digest(plan), username=plan["username"], category=plan["category"],
                group=plan["group"], managed=[item["iri"] for item in plan["definitions"]
                                              if item.get("link", {}).get("storageBinding")])


def verify_bindings(definition, payload, *, effective=False):
    if "schema" in payload:
        schema = definition["schema"]
        if schema.get("abstract", False) is not payload["schema"].get("abstract", False):
            raise ImportFailure("模型抽象性质与计划不符")
        actual = [p for p in schema["properties"] if effective or not p.get("inheritedFrom")]
        expected = {p["id"]: p for p in payload["schema"]["properties"]}
        if (schema.get("baseSchemaRef") != payload["schema"].get("baseSchemaRef")
                or len(actual) != len(expected) or {p["id"] for p in actual} != expected.keys()):
            raise ImportFailure("字段 ID 或声明与计划不符")
        for prop in actual:
            planned = expected[prop["id"]]
            if (prop.get("inheritedFrom") != planned.get("inheritedFrom")
                    or any(prop.get(key) != value for key, value in planned.items())):
                raise ImportFailure("字段声明与计划不符")
    if "link" in payload:
        if not isinstance(definition.get("link"), dict):
            raise ImportFailure("缺少有效的关系声明")
        actual = definition["link"].copy()
        composition_cardinality(actual)
        ordered_cardinality(actual)
        temporal_cardinality(actual)
        topology_cardinality(actual)
        for key in ("composition", *COMPOSITION_SWITCHES):
            if actual.get(key) is False:
                del actual[key]
        if actual != payload["link"]:
            raise ImportFailure("关系端点、存储或约束与计划不符")


def publish(client, plan, receipt):
    events = []

    def record(**event):
        events.append(event)
        print(json.dumps(event, ensure_ascii=False), file=receipt, flush=True)

    def create_organization(kind, title, **body):
        result = client.request("POST", "/api/metadata/" + kind, {"name": title, **body})
        if (result["tenantId"] != plan["tenant"] or result["name"] != title or not result["id"]
                or result.get("categoryId") != body.get("categoryId")):
            raise ImportFailure("目录创建回执与目标不一致")
        record(stage=kind, id=result["id"])
        return result["id"]

    record(**receipt_header(plan))
    category = create_organization("categories", plan["category"])
    group = create_organization("groups", plan["group"], categoryId=category)
    ids = {}
    for item in plan["definitions"]:
        fields = field_ids(item, group)
        payload = resolve(item, ids, category, group, fields)
        record(stage="creating", iri=item["iri"])
        draft = client.request("POST", "/api/metadata/definitions", payload)
        definition = draft["definition"]
        identity = definition["id"]
        if (not identity or identity in ids.values() or not draft["etag"] or draft["status"] != "draft"
                or definition["tenantId"] != plan["tenant"]
                or any(definition[key] != payload[key] for key in ("name", "kind", "categoryId", "groupId"))):
            raise ImportFailure("新草稿与导入计划不一致")
        record(stage="draft", iri=item["iri"], id=identity, etag=draft["etag"])
        verify_bindings(definition, payload)
        path = "/api/metadata/definitions/" + quote(identity, safe="")
        client.request("POST", path + "/preview")
        result = client.request("POST", path + "/publish", etag=draft["etag"])
        if (result["status"] != "succeeded" or result["tenantId"] != plan["tenant"]
                or result["definitionId"] != identity):
            raise ImportFailure("定义发布未确认，请检查导入回执和工作台")
        current = client.request("GET", path)
        if (current["status"] != "active" or current["etag"] != draft["etag"]
                or current["definition"]["id"] != identity or current["definition"]["tenantId"] != plan["tenant"]):
            raise ImportFailure("发布后的当前定义与草稿不一致")
        active = current["definition"]
        if any(active[key] != payload[key] for key in ("kind", "categoryId", "groupId")):
            raise ImportFailure("发布后的定义位置或类型与计划不符")
        verify_bindings(active, payload)
        ids[item["iri"]] = identity
        record(stage="active", iri=item["iri"], id=identity, fields=fields)
    record(stage="complete", sha256=digest(events))
    return {"categoryId": category, "groupId": group, "ids": ids}


def main():
    parser = argparse.ArgumentParser(description="预览 N-Triples 定义，确认摘要后在新分类逐项创建并发布")
    parser.add_argument("file", type=Path)
    for parameter in ("url", "tenant", "username", "category-name", "group-name"):
        parser.add_argument("--" + parameter, required=True)
    parser.add_argument("--apply", metavar="SHA256")
    parser.add_argument("--receipt", type=Path)
    parser.add_argument("--managed-link", action="append", default=[], help="按源关系 ID 显式创建托管关系，可重复指定")
    args = parser.parse_args()
    if (args.apply is None) != (args.receipt is None):
        parser.error("--apply 和 --receipt 须一起提供")
    client = None
    try:
        client = Client(args.url)
        plan = plan_import(read_graph(args.file), client.base_url, args.tenant, args.username,
                           args.category_name, args.group_name, args.managed_link)
        if args.apply is None:
            print(json.dumps(preview(plan), ensure_ascii=False, indent=2))
            return 0
        if args.apply != digest(plan):
            raise ImportFailure("计划摘要与确认值不同，请重新核对预览")
        session = client.login(args.tenant, args.username, getpass.getpass("密码："))
        if session["user"]["tenantId"] != args.tenant:
            raise ImportFailure("实际登录租户与请求不一致")
        with args.receipt.open("x", encoding="utf-8") as receipt:
            result = publish(client, plan, receipt)
        print(json.dumps(result, ensure_ascii=False, indent=2))
    except (ImportFailure, OSError, ValueError, KeyError, TypeError, ParserError) as error:
        message = str(error) if isinstance(error, ImportFailure) else f"导入失败（{type(error).__name__}）"
        print(message, file=sys.stderr)
        return 1
    finally:
        if client is not None and client.csrf:
            try:
                client.logout()
            except ImportFailure:
                pass
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
