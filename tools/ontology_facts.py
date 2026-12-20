"""Export explicitly selected, currently readable business facts as N-Triples."""
import argparse
import getpass
import json
import os
from pathlib import Path
import re
import sys
from typing import NamedTuple
from urllib.parse import quote, urlencode

from tools.knowledge_base.client import ApiFailure, Client, ImportFailure
from tools.ontology_composition import Ownership, composition_terms
from tools.ontology_export import RDF, TYPES, XSD, catalog, namespace
from tools.ontology_order import OrderScope, ordered_cardinality
from tools.ontology_properties import StaticEdges, canonical_uuid, check_readable, check_scalar, property_types
from tools.ontology_temporal import Intervals, temporal_cardinality
from tools.ontology_topology import TopologyGraphs, context_schema_id, topology_cardinality


MAX_PAGES = 250
MAX_ROWS = 5000
MAX_BYTES = 8 * 1024 * 1024


class EdgeSpec(NamedTuple):
    source: str
    target: str
    cardinality: str | None  # Direct triples carry no statement metadata.
    properties: dict
    topology: str
    composition: dict[str, str]
    ordered: bool
    context: str | None
    temporal: bool


def projection(records, selections, links):
    active = {key: value["definition"] for key, value in records.items() if value["status"] == "active"}
    fields, edges = {}, {}
    for schema, *selected in selections:
        definition = active.get(schema, {})
        if (definition.get("kind") != "schema" or schema in fields or not selected
                or len(set(selected)) != len(selected) or definition["schema"].get("abstract")):
            raise ImportFailure("请选择可读的具体模型和至少一个字段，模型与字段不得重复")
        available = {f["id"]: f for f in definition["schema"]["properties"]
                     if not f.get("deprecated") and not f.get("fileKind")}
        fields[schema] = {}
        for identity in selected:
            field = available.get(identity)
            if not field or field["dataType"] not in TYPES:
                raise ImportFailure("字段未找到、已退役或没有可导出的标量类型")
            owner = field.get("inheritedFrom") or schema
            declared = active.get(owner, {}).get("schema", {}).get("properties", [])
            if not any(f["id"] == identity and f["dataType"] == field["dataType"] and not f.get("inheritedFrom")
                       and not f.get("deprecated") and not f.get("fileKind") for f in declared):
                raise ImportFailure("字段声明不在可见分类内")
            fields[schema][identity] = (owner, field["dataType"])
    for identity in links:
        link = active.get(identity, {}).get("link")
        if (not link or identity in edges or link["sourceSchemaId"] not in fields or link["targetSchemaId"] not in fields
                or not link.get("storageBinding")):
            raise ImportFailure("关系须有存储且两端已选，不能重复")
        context = context_schema_id(link)
        if context is not None and context not in fields:
            raise ImportFailure("所选拓扑关系须用 --select 同时选择上下文模型")
        props = property_types(link)
        composition = composition_terms(link)
        ordered = ordered_cardinality(link)
        temporal = temporal_cardinality(link)
        topology = topology_cardinality(link)
        cardinality = link["cardinality"] if props or composition or ordered or topology or temporal else None
        edges[identity] = EdgeSpec(link["sourceSchemaId"], link["targetSchemaId"], cardinality, props,
                                   link.get("topology", ""), composition, bool(ordered), context, bool(temporal))
    return fields, edges


def literal(value, kind):
    if kind == "boolean" and isinstance(value, bool):
        value = "true" if value else "false"
    elif not isinstance(value, str) or kind == "boolean":
        raise ImportFailure("事实值与字段声明类型不符")
    if ((kind == "int64" and not re.fullmatch(r"-?[0-9]+", value))
            or (kind == "decimal" and not re.fullmatch(r"-?[0-9]+(?:\.[0-9]+)?", value))):
        raise ImportFailure("精确数值格式有误")
    text = json.dumps(value, ensure_ascii=False).replace("\x7f", "\\u007F")
    return f'{text}^^<{XSD}{TYPES[kind]}>'


def export_facts(client, base, fields, edges):
    triples, objects = set(), {}
    pages = rows = size = 0

    def iri(kind, *parts):
        return "<" + base + kind + "/" + "/".join(quote(item, safe="") for item in parts) + ">"

    def add(subject, predicate, target):
        nonlocal size
        triple = f"{subject} {predicate} {target} .\n".encode()
        size += len(triple)
        if size > MAX_BYTES or triple in triples:
            raise ImportFailure("实例图超过 8 MiB 或出现重复事实")
        triples.add(triple)

    def paginate(fetch):
        nonlocal pages, rows
        cursor, cursors = None, set()
        while True:
            pages += 1
            if pages > MAX_PAGES:
                raise ImportFailure("实例图查询超过 250 页")
            result = fetch(cursor)
            data = result.get("data")
            if (result.get("rowMode") or result.get("aggregateMode") or not isinstance(data, list)
                    or len(data) > 100 or not isinstance(result.get("hasMore"), bool)):
                raise ImportFailure("返回的实例页不符合查询计划")
            rows += len(data)
            if rows > MAX_ROWS:
                raise ImportFailure("对象与关系合计超过 5,000 行")
            yield from data
            cursor = result.get("nextCursor")
            if not result["hasMore"] and cursor in (None, ""):
                break
            if not result["hasMore"] or not data or not isinstance(cursor, str) or not cursor or cursor in cursors:
                raise ImportFailure("实例续页游标异常")
            cursors.add(cursor)

    def query(schema, via=None):
        def fetch(cursor):
            spec = {"from": {"schemaId": schema}, "select": list(fields[schema]), "page": {"limit": 100}}
            if via:
                spec["via"] = via
            if cursor:
                spec["page"]["cursor"] = cursor
            return client.request("POST", "/api/data/query", spec)

        seen = set()
        for row in paginate(fetch):
            identity = row["id"]
            if (not isinstance(identity, str) or not identity or identity in seen or row["schemaId"] != schema
                    or not isinstance(row["values"], dict) or row["values"].keys() != fields[schema].keys()):
                raise ImportFailure("实例重复或返回的模型、字段与选择不符")
            seen.add(identity)
            yield identity, row["values"]

    intervals = Intervals()
    static_edges = StaticEdges()
    graphs = TopologyGraphs()
    ownership = Ownership()
    edge_ids = set()

    def managed_edges(link, spec, anchor, context_id):
        source, target, cardinality, props, topology, composition, ordered, context, temporal = spec
        group = (link, context_id)
        scope = OrderScope() if ordered else None
        if not canonical_uuid(anchor):
            raise ImportFailure("关系锚点缺少合法对象 ID")

        def fetch(cursor):
            params = dict(direction="out", instanceId=anchor, limit=100)
            if context:
                params["contextId"] = context_id
            elif ordered:
                params = dict(direction="asc", sourceId=anchor, limit=100)
            elif temporal:
                params["allIntervals"] = "true"
            if cursor:
                params["cursor"] = cursor
            route = "/order?" if ordered else "/instances?"
            page = client.request("GET", "/api/data/links/" + quote(link, safe="") + route + urlencode(params))
            if not isinstance(page, dict) or "asOf" in page:
                raise ImportFailure("返回的关系列表不符合导出范围")
            if scope:
                scope.page(page)
            check_readable(page.get("readableFields"), props)
            return page

        allowed = {"id", "linkId", "etag", "sourceId", "targetId"}
        if context:
            allowed.add("contextId")
        elif ordered:
            allowed.update({"previousEdgeId", "nextEdgeId"})
        elif temporal:
            allowed.update({"validFrom", "validTo"})
        if props:
            allowed.add("values")
        for row in paginate(fetch):
            if not isinstance(row, dict):
                raise ImportFailure("关系实例格式无效")
            edge, endpoint = row.get("id"), row.get("targetId")
            if (not canonical_uuid(edge) or (link, edge) in edge_ids or not isinstance(row.get("etag"), str) or not row["etag"]
                    or row.get("linkId") != link or row.get("sourceId") != anchor
                    or not canonical_uuid(endpoint) or endpoint not in objects[target]
                    or set(row) - allowed or row.get("contextId") != context_id
                    or "validTo" in row and row["validTo"] is None):
                raise ImportFailure("关系实例重复、端点缺失或返回值与选择不符")
            edge_ids.add((link, edge))
            subject = iri("edge", link, edge)
            add(subject, f"<{RDF}type>", f"<{RDF}Statement>")
            add(subject, f"<{RDF}subject>", iri("instance", source, anchor))
            add(subject, f"<{RDF}predicate>", iri("link", link))
            add(subject, f"<{RDF}object>", iri("instance", target, endpoint))
            if props:
                values = row.get("values", {})
                if not isinstance(values, dict) or not values.keys() <= props.keys():
                    raise ImportFailure("存在未声明的关系属性或值格式不符")
                add(subject, iri("vocab", "propertyCardinality"), literal(cardinality, "string"))
                for key, kind in props.items():
                    token = (literal(check_scalar(values[key], kind), kind) if key in values
                             else iri("vocab", "unset", kind))
                    add(subject, iri("linkProperty", link, key), token)
            if not temporal:
                static_edges.add(group, cardinality, anchor, endpoint)
            if scope:
                add(subject, iri("vocab", "ordered"), literal("true", "string"))
                add(subject, iri("vocab", "orderedCardinality"), literal(cardinality, "string"))
                add(subject, iri("vocab", "ordinal"), literal(scope.append(row), "int64"))
                continue
            if composition:
                ownership.add((source, anchor), (target, endpoint))
                for name, value in composition.items():
                    add(subject, iri("vocab", name), literal(value, "string"))
                continue
            if topology:
                graphs.add(group, anchor, endpoint)
                if context:
                    add(subject, iri("vocab", "context"), iri("instance", context, context_id))
                add(subject, iri("vocab", "topology"), literal(topology, "string"))
                add(subject, iri("vocab", "topologyCardinality"), literal(cardinality, "string"))
                continue
            if not temporal:
                continue
            start, end = row.get("validFrom"), row.get("validTo")
            intervals.add(link, cardinality, anchor, endpoint, start, end)
            add(subject, iri("vocab", "validFrom"), literal(start, "timestamp"))
            add(subject, iri("vocab", "validTo"), literal(end, "timestamp") if end else iri("vocab", "unbounded"))

        if scope:
            scope.finish()

    for schema, selected in fields.items():
        objects[schema] = {}
        for identity, values in query(schema):
            subject = iri("instance", schema, identity)
            add(subject, f"<{RDF}type>", iri("schema", schema))
            for field, (owner, kind) in selected.items():
                if values[field] is not None:
                    add(subject, iri("field", owner, field), literal(values[field], kind))
            objects[schema][identity] = values
    for link, spec in edges.items():
        source, target, cardinality = spec.source, spec.target, spec.cardinality
        if cardinality and not objects[source]:
            raise ImportFailure("缺少可读来源对象，无法核对关系权限")
        if cardinality:
            scopes = objects[spec.context] if spec.context else (None,)
            if spec.context and (not scopes or not all(canonical_uuid(key) for key in scopes)):
                raise ImportFailure("上下文模型缺少可读实例或上下文实例 ID 无效")
            if len(scopes) * len(objects[source]) > MAX_PAGES - pages:
                raise ImportFailure("关系和上下文查询超过 250 页")
            for context_id in scopes:
                for anchor in objects[source]:
                    managed_edges(link, spec, anchor, context_id)
            continue
        for anchor in objects[source]:
            via = {"linkId": link, "direction": "out", "instanceId": anchor}
            for identity, values in query(target, via):
                if objects[target].get(identity) != values:
                    raise ImportFailure("关系目标缺失或值在查询期间发生变化")
                add(iri("instance", source, anchor), iri("link", link), iri("instance", target, identity))
    intervals.check()
    graphs.check()
    required = {s.target for s in edges.values() if s.composition.get("requiredOwner") == "true"}
    ownership.check((schema, node) for schema in required for node in objects[schema])
    return b"".join(sorted(triples))


def verified_export(client, tenant, category, base, selections, links):
    records = catalog(client, tenant, category)
    fields, edges = projection(records, selections, links)
    data = export_facts(client, base, fields, edges)
    if data != export_facts(client, base, fields, edges) or records != catalog(client, tenant, category):
        raise ImportFailure("两次核对的事实或定义不一致，未生成文件")
    return data


def main():
    parser = argparse.ArgumentParser(description="导出明确选择的有权字段与关系事实")
    for argument in ("url", "tenant", "username", "category", "iri-base"):
        parser.add_argument("--" + argument, required=True)
    parser.add_argument("--select", nargs="+", action="append", required=True, help="模型 ID 和一个或多个字段 ID")
    parser.add_argument("--link", action="append", default=[], help="关系 ID，须同时选择两端模型和已声明的上下文模型")
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()
    client = None
    try:
        base = namespace(args.iri_base)
        client = Client(args.url)
        session = client.login(args.tenant, args.username, getpass.getpass("密码："))
        if session["user"]["tenantId"] != args.tenant:
            raise ImportFailure("实际登录租户与请求不一致")
        result = verified_export(client, args.tenant, args.category, base, args.select, args.link)
        with open(args.output, "xb", opener=lambda path, flags: os.open(path, flags, 0o600)) as output:
            output.write(result)
    except ApiFailure as error:
        print(f"HTTP {error.status}，服务拒绝事实导出", file=sys.stderr)
        return 1
    except (ImportFailure, ValueError, TypeError, KeyError, OSError) as error:
        message = str(error) if isinstance(error, ImportFailure) else f"无法完成事实导出（{type(error).__name__}）"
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
