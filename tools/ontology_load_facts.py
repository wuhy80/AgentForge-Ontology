"""Review a canonical fact export and create a fresh, closed graph in one transaction."""
import argparse
import getpass
import hashlib
import json
from pathlib import Path
import re
import sys
from urllib.parse import quote
from uuid import UUID

from tools.knowledge_base.client import ApiFailure, Client, ImportFailure
from tools.ontology_composition import Ownership
from tools.ontology_export import RDF, catalog, namespace
from tools.ontology_facts import literal, projection
from tools.ontology_order import OrderedCreates
from tools.ontology_properties import (StaticEdges, canonical_uuid, check_property_access,
                                       check_scalar, property_types)
from tools.ontology_temporal import Intervals
from tools.ontology_topology import TopologyGraphs


LIMIT = 1024 * 1024


def sha(value):
    return hashlib.sha256(json.dumps(value, ensure_ascii=False, sort_keys=True, separators=(",", ":")).encode()).hexdigest()


def parse_value(token, kind):
    if not token.startswith('"'):
        raise ImportFailure("字段必须是带数据类型的字面量")
    value, _ = json.JSONDecoder().raw_decode(token)
    if kind == "boolean" and value in ("true", "false"):
        value = value == "true"
    if literal(value, kind) != token:
        raise ImportFailure("字段格式或 XSD 类型与当前定义不符")
    return value


def statement_plans(statements, base, edges, keys, schemas, offset, records):
    intervals, creates = Intervals(), []
    static_edges = StaticEdges()
    graphs = TopologyGraphs()
    ownership = Ownership()
    ordered_creates = OrderedCreates()
    for (source_link, _), (link, parts) in sorted(statements.items()):
        source, target = parts.get("subject"), parts.get("object")
        src, dst, cardinality, props, topology, composition, ordered, context, temporal = edges[link]
        expected = {"type", "subject", "predicate", "object"}
        if ordered:
            expected.update({"ordered", "orderedCardinality", "ordinal"})
        elif composition:
            expected.update(composition)
        elif topology:
            expected.update({"topology", "topologyCardinality"})
            if context:
                expected.add("context")
        elif temporal:
            expected.update({"validFrom", "validTo"})
        if props:
            expected.update({"propertyCardinality", *props})
        if (parts.keys() != expected or parts.get("type") != f"<{RDF}Statement>"
                or parts.get("predicate") != f"<{base}link/{source_link}>"
                or schemas.get(source) != src or schemas.get(target) != dst):
            raise ImportFailure("关系声明不完整、谓词不符或端点未闭合")
        item = dict(linkId=link, clientKey=f"edge-{offset+len(creates)}", source={"clientKey": keys[source]},
                    target={"clientKey": keys[target]})
        scope = parts.get("context")
        if context:
            if schemas.get(scope) != context:
                raise ImportFailure("上下文对象未闭合或模型与关系定义不符")
            item["contextRef"] = {"clientKey": keys[scope]}
        group = (link, scope)
        if props:
            if parts["propertyCardinality"] != literal(cardinality, "string"):
                raise ImportFailure("属性关系基数不符")
            # Even an all-unset edge depends on the target property declarations.
            etag = records[link].get("etag")
            if not isinstance(etag, str) or not etag or etag.strip() != etag:
                raise ImportFailure("目标关系缺少有效的定义 ETag")
            item["linkEtag"] = etag
            values = {
                key: check_scalar(parse_value(parts[key], kind), kind)
                for key, kind in props.items() if parts[key] != f"<{base}vocab/unset/{kind}>"}
            if values:
                item["values"] = values
        if not temporal:
            static_edges.add(group, cardinality, source, target)
        if ordered:
            if (parts["ordered"] != literal("true", "string")
                    or parts["orderedCardinality"] != literal(cardinality, "string")):
                raise ImportFailure("有序成员声明或基数与目标定义不符")
            ordered_creates.add(item, parse_value(parts["ordinal"], "int64"))
            continue
        creates.append(item)
        if composition:
            if any(parts[key] != literal(value, "string") for key, value in composition.items()):
                raise ImportFailure("组合归属的基数、强制归属或级联删除开关与目标定义不符")
            ownership.add(source, target)
            continue
        if topology:
            if (parts["topology"] != literal(topology, "string")
                    or parts["topologyCardinality"] != literal(cardinality, "string")):
                raise ImportFailure("关系拓扑或基数与目标定义不符")
            graphs.add(group, source, target)
            continue
        if not temporal:
            continue
        start = parse_value(parts["validFrom"], "timestamp")
        end = None if parts["validTo"] == f"<{base}vocab/unbounded>" else parse_value(parts["validTo"], "timestamp")
        intervals.add(link, cardinality, source, target, start, end)
        item["validFrom"] = start
        if end is not None:
            item["validTo"] = end
    intervals.check()
    graphs.check()
    # Any active declaration on the part model applies, even when that
    # particular Link is not selected. Another ownership Link can satisfy it.
    required = {record["definition"]["link"]["targetSchemaId"] for record in records.values()
                if record["status"] == "active" and record["definition"]["kind"] == "link"
                and record["definition"]["link"].get("requiredOwner")}
    ownership.check(node for node, schema in schemas.items() if schema in required)
    ordered_creates.append_to(creates, offset)
    return creates


def transaction(raw, base, records, selections, links, batch, iris=None):
    """Accept only ontology_facts' line format. No IRI resolution or lexical normalization."""
    if len(raw) > LIMIT or not raw:
        raise ImportFailure("实例文件须非空且不超过 1 MiB")
    if str(UUID(batch)) != batch:
        raise ImportFailure("批次应为小写标准 UUID")
    fields, edges = projection(records, selections, links)
    predicates, required, sources = {}, {}, {}
    for schema, selected in fields.items():
        source = iris[schema].removeprefix(base + "schema/") if iris else schema
        sources[source] = schema
        model = records[schema]["definition"]["schema"]
        if model["mode"] != "schema_2_db" or model.get("storageBinding") or model["storageLayout"] != "single":
            raise ImportFailure("只支持默认托管单表模型")
        required[schema] = set()
        for field in model["properties"]:
            identity = field["id"]
            if field.get("deprecated"):
                continue
            if field.get("readOnly") or field.get("calculation") or field.get("fileKind"):
                if identity in selected:
                    raise ImportFailure("不能导入只读、计算或文件字段")
                continue
            if field.get("required") and field.get("default") is None:
                required[schema].add(identity)
        predicates[schema] = {}
        for key, (owner, kind) in selected.items():
            iri = iris[key] if iris else f"{base}field/{owner}/{quote(key, safe='')}"
            predicates[schema][f"<{iri}>"] = (key, kind)
    link_ids = {"<" + (iris[key] if iris else base + "link/" + key) + ">": key for key in links}
    for link in links:
        if records[link]["definition"]["link"]["storageBinding"]["mode"] != "managed":
            raise ImportFailure("只支持平台托管关系")
    instance = re.compile(r"<" + re.escape(base) + r"instance/([a-z0-9-]+)/([a-z0-9-]+)>")
    edge = re.compile(r"<" + re.escape(base) + r"edge/([a-z0-9-]+)/([a-z0-9-]+)>")
    terms = {f"<{RDF}{name}>": name for name in ("type", "subject", "predicate", "object")}
    terms.update({f"<{base}vocab/{key}>": key for key in ("validFrom", "validTo", "topology", "topologyCardinality", "context")})
    terms.update({f"<{base}vocab/{key}>": key for spec in edges.values() for key in spec.composition})
    terms.update({f"<{base}vocab/{key}>": key for key in ("ordered", "orderedCardinality", "ordinal", "propertyCardinality")})
    property_terms = {}
    for link, spec in edges.items():
        property_terms[link] = {
            "<" + (iris[key] if iris else base + "linkProperty/" + link + "/" + key) + ">": key for key in spec.properties}
    declared, values, relations, statements = {}, {}, set(), {}

    def check_budget():
        if len(values) + len(relations) + len(statements) > 100:
            raise ImportFailure("一次事务最多创建 100 个对象及关系，不能拆分实例图")

    for line in raw.decode().removesuffix("\n").split("\n"):
        if not line.endswith(" ."):
            raise ImportFailure("实例语句缺少结束标记")
        subject, predicate, obj = line[:-2].split(" ", 2)
        statement = edge.fullmatch(subject)
        if statement:
            link = link_ids.get(f"<{base}link/{statement[1]}>")
            if not link or not edges[link].cardinality or not canonical_uuid(statement[2]):
                raise ImportFailure("关系标识、声明或选择不符")
            _, parts = statements.setdefault(statement.groups(), (link, {}))
            term = terms.get(predicate) or property_terms[link].get(predicate)
            if term is None:
                raise ImportFailure("存在未声明或归属错误的关系属性")
            if term in parts:
                raise ImportFailure("关系不能重复声明同一项")
            parts[term] = obj
            check_budget()
            continue
        match = instance.fullmatch(subject)
        if not match or match[1] not in sources or not canonical_uuid(match[2]):
            raise ImportFailure("实例标识不属于所选模型或命名空间")
        schema = sources[match[1]]
        row = values.setdefault(subject, {})
        if predicate == f"<{RDF}type>":
            if obj != f"<{base}schema/{match[1]}>" or subject in declared:
                raise ImportFailure("实例类型重复或与标识不符")
            declared[subject] = schema
        elif predicate in predicates[schema]:
            key, kind = predicates[schema][predicate]
            if key in row:
                raise ImportFailure("同一个字段不能有多个值")
            row[key] = parse_value(obj, kind)
        elif predicate in link_ids:
            link = link_ids[predicate]
            target = instance.fullmatch(obj)
            relation = (link, subject, obj)
            spec = edges[link]
            if (not target or spec.cardinality or spec.source != schema or spec.target != sources.get(target[1])
                    or relation in relations):
                raise ImportFailure("关系重复、方向不符或不在选择范围内")
            relations.add(relation)
        else:
            raise ImportFailure("存在未声明的谓词或字段")
        check_budget()
    if not declared or declared.keys() != values.keys() or any(target not in declared for _, _, target in relations):
        raise ImportFailure("每个对象及关系两端均须在同一文件中声明")
    keys = {subject: f"object-{i}" for i, subject in enumerate(sorted(declared))}
    operations = []
    for subject, key in keys.items():
        schema = declared[subject]
        if required[schema] - values[subject].keys():
            raise ImportFailure("对象缺少必填字段")
        operations.append(dict(schemaId=schema, schemaEtag=records[schema]["etag"], clientKey=key,
                               operation="create", values=values[subject]))
    creates = [dict(linkId=link, clientKey=f"edge-{i}", source={"clientKey": keys[source]},
                    target={"clientKey": keys[target]}) for i, (link, source, target) in enumerate(sorted(relations))]
    creates.extend(statement_plans(statements, base, edges, keys, declared, len(creates), records))
    body = dict(idempotencyKey="rdf-facts:"+batch, operations=operations, links=creates)
    if len(json.dumps(body, ensure_ascii=False, separators=(",", ":")).encode()) > LIMIT:
        raise ImportFailure("生成的事务超过 1 MiB")
    return body


def check_link_access(client, records, links, body, *, writing):
    # An all-unset edge still needs link.create, but no property write grant.
    required = {}
    if writing:
        for item in body["links"]:
            required.setdefault(item["linkId"], set()).update(item.get("values", {}))
    for link in links:
        definition = records[link]["definition"]["link"]
        props = property_types(definition)
        context = definition.get("contextSchemaId")
        if context and not props:
            continue  # Keep existing unannotated graph compatibility.
        if props or definition.get("topology") or definition.get("composition") or definition.get("ordered"):
            check_property_access(client, link, props, writing=required.get(link), context=context,
                                  ordered=definition.get("ordered", False), temporal=definition.get("temporal", False))


def review(client, tenant, user_id, category, base, selections, links, batch, raw, apply):
    records = catalog(client, tenant, category)
    body = transaction(raw, base, records, selections, links, batch)
    chosen = [item[0] for item in selections] + links
    revisions = {key: records[key]["etag"] for key in chosen}
    inputs = [client.base_url, tenant, user_id, category, base, selections, links,
              revisions, hashlib.sha256(raw).hexdigest(), body]
    declarations = {key: records[key]["definition"]["link"] for key in links
                    if any(records[key]["definition"]["link"].get(k)
                           for k in ("properties", "topology", "composition", "ordered"))}
    if declarations:
        inputs.append(declarations)
    digest = sha(inputs)
    report = dict(plan=digest, objects=len(body["operations"]), links=len(body["links"]), batch=batch,
                  schemas=[item[0] for item in selections], linkIds=links)
    report.update(edge_counts(body, records))
    if apply is not None and apply != digest:
        raise ImportFailure("文件、目标、账号或定义与预览不符，请重新核对")
    check_link_access(client, records, links, body, writing=apply is not None)
    if apply is None:
        return report
    return commit(client, body, report)


def edge_counts(body, records):
    timed = [item for item in body["links"] if "validFrom" in item]
    report = {}
    definitions = [records[item["linkId"]]["definition"]["link"] for item in body["links"]]
    topologies = [link.get("topology") for link in definitions]
    ordered = sum(1 for link in definitions if link.get("ordered"))
    if ordered:
        report.update(orderedEdges=ordered)
    compositions = sum(1 for link in definitions if link.get("composition"))
    if compositions:
        report.update(compositionEdges=compositions)
    scoped = sum(1 for item in body["links"] if "contextRef" in item)
    if scoped:
        report.update(contextEdges=scoped)
    if any(topologies):
        report.update(treeEdges=topologies.count("tree"), dagEdges=topologies.count("dag"))
    if timed:
        report.update(intervals=len(timed), unbounded=sum("validTo" not in item for item in timed))
    props = [item for item in body["links"] if "linkEtag" in item]
    if props:
        complex_count = sum(1 for item in props if any(records[item["linkId"]]["definition"]["link"].get(key)
                                                         for key in ("temporal", "topology", "ordered", "composition")))
        if complex_count:
            report["complexPropertyEdges"] = complex_count
        report.update(propertyEdges=len(props), propertyValues=sum(len(item.get("values", {})) for item in props),
                      canApply=True)
    return report


def receipt_rows(items, rows):
    if (not isinstance(rows, list) or len(rows) != len(items)
            or not all(isinstance(row, dict) and isinstance(row.get("clientKey"), str) for row in rows)):
        raise ImportFailure("回执项不完整，请保留原批次核对")
    indexed = {row["clientKey"]: row for row in rows}
    if indexed.keys() != {item["clientKey"] for item in items}:
        raise ImportFailure("回执项缺失或重复，请保留原批次核对")
    return indexed


def verify_edges(body, objects, edges, *, whole_graph):
    if whole_graph:
        created = set()
        for item in body["operations"]:
            identity = objects[item["clientKey"]].get("id")
            if not canonical_uuid(identity) or (item["schemaId"], identity) in created:
                raise ImportFailure("对象回执 ID 无效或重复，请保留原批次核对")
            created.add((item["schemaId"], identity))
    seen = set()
    for item in body["links"]:
        if not whole_graph and "validFrom" not in item:
            continue
        edge = edges[item["clientKey"]].get("instance", {})
        if not isinstance(edge, dict):
            raise ImportFailure("关系回执格式不符，请保留原批次核对")
        identity = edge.get("id")
        if (not canonical_uuid(identity) or (item["linkId"], identity) in seen
                or edge.get("linkId") != item["linkId"]
                or whole_graph and not canonical_uuid(edge.get("etag"))
                or "etag" in edge and (not isinstance(edge["etag"], str) or not edge["etag"])
                or set(edge) - {"id", "linkId", "sourceId", "targetId", "etag", "validFrom", "validTo", "contextId"}
                or ("contextId" in edge) != ("contextRef" in item)
                or any((k in edge) != (k in item) or edge.get(k) != item.get(k) for k in ("validFrom", "validTo"))):
            raise ImportFailure("关系回执与预览不符，请保留原批次核对")
        if "contextRef" in item:
            expected = objects[item["contextRef"]["clientKey"]].get("id")
            if not canonical_uuid(expected) or edge["contextId"] != expected:
                raise ImportFailure("关系回执未指向本批上下文对象，请保留原批次核对")
        seen.add((item["linkId"], identity))
        for side in ("source", "target"):
            endpoint = objects[item[side]["clientKey"]].get("id")
            if not canonical_uuid(endpoint) or edge.get(side+"Id") != endpoint:
                raise ImportFailure("关系回执未指向本批新对象，请保留原批次核对")


def commit(client, body, report):
    # Older Data services may ignore unknown Link fields. Check every attempt,
    # including replays and all-unset edges (linkEtag without values).
    required = set()
    if report.get("complexPropertyEdges"):
        required.add("transactionComplexLinkProperties")
    for item in body["links"]:
        if "linkEtag" in item or "values" in item:
            required.add("transactionLinkProperties")
        if "contextRef" in item:
            required.add("transactionLinkContextRefs")
    if required:
        capabilities = client.request("GET", "/api/data/capabilities")
        for name in sorted(required):
            if not isinstance(capabilities, dict) or capabilities.get(name) is not True:
                raise ImportFailure(f"目标 Data 未明确启用 {name}，未提交整图事务")
    receipt = client.request("POST", "/api/data/transactions", body)
    if not isinstance(receipt, dict):
        raise ImportFailure("回执格式无法确认，请保留原批次核对")
    if receipt.get("status") == "failed" and receipt.get("committed") is False:
        raise ImportFailure("事务未提交，请核对约束、权限和批次回执")
    if (receipt.get("atomic") is not True or receipt.get("committed") is not True
            or receipt.get("status") != "committed" or not isinstance(receipt.get("replayed", False), bool)
            or receipt.get("error") is not None or receipt.get("linkDeleteResults")):
        raise ImportFailure("回执无法确认，请用原批次、原文件和原摘要核对")
    objects = receipt_rows(body["operations"], receipt.get("results"))
    edges = receipt_rows(body["links"], receipt.get("linkResults", []))
    whole_graph = bool(required) or any(report.get(k) for k in ("treeEdges", "dagEdges", "compositionEdges", "orderedEdges"))
    if report.get("intervals") or whole_graph:
        verify_edges(body, objects, edges, whole_graph=whole_graph)
    return dict(report, committed=True, replayed=receipt.get("replayed", False))


def login(client, args):
    user = client.login(args.tenant, args.username, getpass.getpass("密码："))["user"]
    if user["tenantId"] != args.tenant or not user["id"]:
        raise ImportFailure("实际登录身份与请求不符")
    return user


def mapped_review(client, args, base, raw):
    # Keep RDFLib optional for copies within the original deployment.
    from tools.ontology_import import verify_bindings
    from tools.ontology_mapping import read_mapping, select_mapping

    records, ids, iris, receipt_digest = read_mapping(args.definitions, args.definition_receipt, client.base_url,
                                                      args.tenant, args.category, base)
    selections, links = select_mapping(records, ids, iris, base, args.select, args.link)
    body = transaction(raw, base, records, selections, links, args.batch, iris)
    chosen = set(links)
    for schema, *_ in selections:
        while schema:
            chosen.add(schema)
            model = records[schema]["definition"]["schema"]
            schema = model.get("baseSchemaRef", {}).get("id")
    mapping = {iris[key]: key for key in sorted(chosen)}
    for _, *fields in selections:
        mapping.update({iris[key]: key for key in fields})
    for link in links:
        mapping.update({iris[key]: key for key in property_types(records[link]["definition"]["link"])})
    revisions = {key: records[key]["etag"] for key in sorted(chosen)}
    report = dict(url=client.base_url, tenant=args.tenant, username=args.username, userId=args.user_id,
                  categoryId=args.category, namespace=base, batch=args.batch, mapping=mapping, receipt=receipt_digest,
                  schemas=[item[0] for item in selections], linkIds=links, etags=revisions,
                  objects=len(body["operations"]), links=len(body["links"]))
    report.update(edge_counts(body, records))
    report["plan"] = sha([report, args.select, args.link, hashlib.sha256(raw).hexdigest(), body])
    if args.apply is None:
        return report
    if args.apply != report["plan"]:
        raise ImportFailure("实例图、发布映射、账号或目标与预览摘要不符")
    user = login(client, args)
    if user["id"] != args.user_id or user["username"] != args.username:
        raise ImportFailure("实际登录账号与映射预览不符")
    current = catalog(client, args.tenant, args.category)
    for key in chosen:
        record = current.get(key)
        expected = records[key]["definition"]
        if (not record or record["status"] != "active" or record["etag"] != revisions[key]
                or record["definition"]["groupId"] != expected["groupId"]):
            raise ImportFailure("目标定义不可见、已停用或与发布回执不符")
        verify_bindings(record["definition"], expected, effective=True)
    if transaction(raw, base, current, selections, links, args.batch, iris) != body:
        raise ImportFailure("目标字段、关系或事务与映射预览不符")
    check_link_access(client, current, links, body, writing=True)
    return commit(client, body, report)


def main():
    parser = argparse.ArgumentParser(description="按原模型 ID 或定义导入回执预览实例图，在同一事务内创建新对象与关系")
    parser.add_argument("file", type=Path)
    for argument in ("url", "tenant", "username", "category", "iri-base", "batch"):
        parser.add_argument("--"+argument, required=True)
    parser.add_argument("--select", nargs="+", action="append", required=True)
    parser.add_argument("--link", action="append", default=[])
    parser.add_argument("--definitions", type=Path, help="导入时的源定义图")
    parser.add_argument("--definition-receipt", type=Path, help="目标站点定义发布回执 JSONL")
    parser.add_argument("--user-id", help="离线预览绑定的目标用户稳定 ID")
    parser.add_argument("--apply", help="确认预览摘要并创建新对象，重试须保留原批次")
    args = parser.parse_args()
    options = (args.definitions, args.definition_receipt, args.user_id)
    if any(option is not None for option in options) and not all(options):
        parser.error("--definitions、--definition-receipt 和 --user-id 须一起提供")
    client = None
    try:
        base = namespace(args.iri_base)
        with args.file.open("rb") as stream:
            raw = stream.read(LIMIT+1)
        client = Client(args.url)
        if args.definition_receipt:
            result = mapped_review(client, args, base, raw)
        else:
            user = login(client, args)
            result = review(client, args.tenant, user["id"], args.category, base,
                            args.select, args.link, args.batch, raw, args.apply)
        print(json.dumps(result))
    except ModuleNotFoundError:
        print("映射导入需要安装 tools/ontology-requirements.txt 中的 RDFLib", file=sys.stderr)
        return 1
    except ApiFailure as error:
        print(f"HTTP {error.status}，服务拒绝实例导入", file=sys.stderr)
        return 1
    except (ImportFailure, ValueError, TypeError, KeyError, OSError, AttributeError) as error:
        print(str(error) if isinstance(error, ImportFailure) else "无法确认实例文件或 API 结果，请保留原批次核对", file=sys.stderr)
        return 1
    finally:
        if client and client.csrf:
            try:
                client.logout()
            except ImportFailure:
                pass
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
