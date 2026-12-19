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
from tools.ontology_export import RDF, catalog, namespace
from tools.ontology_facts import canonical_uuid, literal, projection
from tools.ontology_temporal import Intervals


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


def temporal_creates(statements, base, edges, keys, schemas, offset):
    intervals, creates = Intervals(), []
    for (source_link, _), (link, parts) in sorted(statements.items()):
        source, target = parts.get("subject"), parts.get("object")
        src, dst, cardinality = edges[link]
        if (len(parts) != 6 or parts.get("type") != f"<{RDF}Statement>"
                or parts.get("predicate") != f"<{base}link/{source_link}>"
                or schemas.get(source) != src or schemas.get(target) != dst):
            raise ImportFailure("时间关系声明不完整、谓词不符或端点未闭合")
        start = parse_value(parts["validFrom"], "timestamp")
        end = None if parts["validTo"] == f"<{base}vocab/unbounded>" else parse_value(parts["validTo"], "timestamp")
        intervals.add(link, cardinality, source, target, start, end)
        item = dict(linkId=link, clientKey=f"edge-{offset+len(creates)}", source={"clientKey": keys[source]},
                    target={"clientKey": keys[target]}, validFrom=start)
        if end is not None:
            item["validTo"] = end
        creates.append(item)
    intervals.check()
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
    terms.update({f"<{base}vocab/{key}>": key for key in ("validFrom", "validTo")})
    declared, values, relations, statements = {}, {}, set(), {}

    def check_budget():
        if len(values) + len(relations) + len(statements) > 100:
            raise ImportFailure("一次事务最多创建 100 个对象及关系，不能拆分实例图")

    for line in raw.decode().removesuffix("\n").split("\n"):
        if not line.endswith(" ."):
            raise ImportFailure("实例语句缺少结束标记")
        subject, predicate, obj = line[:-2].split(" ", 2)
        temporal = edge.fullmatch(subject)
        if temporal:
            link = link_ids.get(f"<{base}link/{temporal[1]}>")
            if not link or not edges[link][2] or not canonical_uuid(temporal[2]) or predicate not in terms:
                raise ImportFailure("时间关系标识、声明或选择不符")
            _, parts = statements.setdefault(temporal.groups(), (link, {}))
            term = terms[predicate]
            if term in parts:
                raise ImportFailure("时间关系不能重复声明同一项")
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
            if not target or edges[link] != (schema, sources.get(target[1]), None) or relation in relations:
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
    creates.extend(temporal_creates(statements, base, edges, keys, declared, len(creates)))
    body = dict(idempotencyKey="rdf-facts:"+batch, operations=operations, links=creates)
    if len(json.dumps(body, ensure_ascii=False, separators=(",", ":")).encode()) > LIMIT:
        raise ImportFailure("生成的事务超过 1 MiB")
    return body


def review(client, tenant, user_id, category, base, selections, links, batch, raw, apply):
    records = catalog(client, tenant, category)
    body = transaction(raw, base, records, selections, links, batch)
    chosen = [item[0] for item in selections] + links
    revisions = {key: records[key]["etag"] for key in chosen}
    digest = sha([client.base_url, tenant, user_id, category, base, selections, links,
                  revisions, hashlib.sha256(raw).hexdigest(), body])
    report = dict(plan=digest, objects=len(body["operations"]), links=len(body["links"]), batch=batch,
                  schemas=[item[0] for item in selections], linkIds=links)
    report.update(interval_counts(body))
    if apply is None:
        return report
    if apply != digest:
        raise ImportFailure("文件、目标、账号或定义与预览不符，请重新核对")
    return commit(client, body, report)


def interval_counts(body):
    timed = [item for item in body["links"] if "validFrom" in item]
    if not timed:
        return {}
    return dict(intervals=len(timed), unbounded=sum("validTo" not in item for item in timed))


def verify_intervals(body, receipt):
    objects = {row["clientKey"]: row for row in receipt["results"]}
    edges = {row["clientKey"]: row for row in receipt["linkResults"]}
    seen = set()
    for item in body["links"]:
        if "validFrom" not in item:
            continue
        edge = edges[item["clientKey"]].get("instance", {})
        identity = edge.get("id")
        if (not canonical_uuid(identity) or (item["linkId"], identity) in seen
                or edge.get("linkId") != item["linkId"] or edge.get("validFrom") != item["validFrom"]
                or ("validTo" in edge) != ("validTo" in item) or edge.get("validTo") != item.get("validTo")):
            raise ImportFailure("时间关系回执与预览不符，请保留原批次核对")
        seen.add((item["linkId"], identity))
        for side in ("source", "target"):
            endpoint = objects[item[side]["clientKey"]].get("id")
            if not canonical_uuid(endpoint) or edge.get(side+"Id") != endpoint:
                raise ImportFailure("时间关系回执未指向本批新对象，请保留原批次核对")


def commit(client, body, report):
    receipt = client.request("POST", "/api/data/transactions", body)
    if receipt.get("status") == "failed" and receipt.get("committed") is False:
        raise ImportFailure("事务未提交，请核对约束、权限和批次回执")
    if (receipt.get("atomic") is not True or receipt.get("committed") is not True
            or receipt.get("status") != "committed"
            or sorted(row["clientKey"] for row in receipt["results"]) != sorted(row["clientKey"] for row in body["operations"])
            or sorted(row["clientKey"] for row in receipt.get("linkResults", [])) != sorted(row["clientKey"] for row in body["links"])):
        raise ImportFailure("回执无法确认，请用原批次、原文件和原摘要核对")
    if report.get("intervals"):
        verify_intervals(body, receipt)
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
    revisions = {key: records[key]["etag"] for key in sorted(chosen)}
    report = dict(url=client.base_url, tenant=args.tenant, username=args.username, userId=args.user_id,
                  categoryId=args.category, namespace=base, batch=args.batch, mapping=mapping, receipt=receipt_digest,
                  schemas=[item[0] for item in selections], linkIds=links, etags=revisions,
                  objects=len(body["operations"]), links=len(body["links"]))
    report.update(interval_counts(body))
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
