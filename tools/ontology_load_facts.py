"""Review a canonical fact export and create a fresh, closed graph in one transaction."""
import argparse
import getpass
import hashlib
import json
from pathlib import Path
import re
import sys
from uuid import UUID

from tools.knowledge_base.client import ApiFailure, Client, ImportFailure
from tools.ontology_export import RDF, catalog, namespace
from tools.ontology_facts import literal, projection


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


def transaction(raw, base, records, selections, links, batch):
    """Accept only ontology_facts' line format. No IRI resolution or lexical normalization."""
    if len(raw) > LIMIT or not raw:
        raise ImportFailure("实例文件须非空且不超过 1 MiB")
    if str(UUID(batch)) != batch:
        raise ImportFailure("批次应为小写标准 UUID")
    fields, edges = projection(records, selections, links)
    predicates, required = {}, {}
    for schema, selected in fields.items():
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
        predicates[schema] = {f"<{base}field/{owner}/{key}>": (key, kind)
                              for key, (owner, kind) in selected.items()}
    link_ids = {f"<{base}link/{key}>": key for key in links}
    for link in links:
        if records[link]["definition"]["link"]["storageBinding"]["mode"] != "managed":
            raise ImportFailure("只支持平台托管关系")
    instance = re.compile(r"<" + re.escape(base) + r"instance/([a-z0-9-]+)/([a-z0-9-]+)>")
    declared, values, relations = set(), {}, set()
    for line in raw.decode().removesuffix("\n").split("\n"):
        if not line.endswith(" ."):
            raise ImportFailure("实例语句缺少结束标记")
        subject, predicate, obj = line[:-2].split(" ", 2)
        match = instance.fullmatch(subject)
        if not match or match[1] not in fields or str(UUID(match[2])) != match[2]:
            raise ImportFailure("实例标识不属于所选模型或命名空间")
        schema = match[1]
        row = values.setdefault(subject, {})
        if predicate == f"<{RDF}type>":
            if obj != f"<{base}schema/{schema}>" or subject in declared:
                raise ImportFailure("实例类型重复或与标识不符")
            declared.add(subject)
        elif predicate in predicates[schema]:
            key, kind = predicates[schema][predicate]
            if key in row:
                raise ImportFailure("同一个字段不能有多个值")
            row[key] = parse_value(obj, kind)
        elif predicate in link_ids:
            link = link_ids[predicate]
            target = instance.fullmatch(obj)
            relation = (link, subject, obj)
            if not target or edges.get(link) != (schema, target[1]) or relation in relations:
                raise ImportFailure("关系重复、方向不符或不在选择范围内")
            relations.add(relation)
        else:
            raise ImportFailure("存在未声明的谓词或字段")
        if len(values) + len(relations) > 100:
            raise ImportFailure("一次事务最多创建 100 个对象及关系，不能拆分实例图")
    if not declared or declared != values.keys() or any(target not in declared for _, _, target in relations):
        raise ImportFailure("每个对象及关系两端均须在同一文件中声明")
    keys = {subject: f"object-{i}" for i, subject in enumerate(sorted(declared))}
    operations = []
    for subject, key in keys.items():
        schema = instance.fullmatch(subject)[1]
        if required[schema] - values[subject].keys():
            raise ImportFailure("对象缺少必填字段")
        operations.append(dict(schemaId=schema, schemaEtag=records[schema]["etag"], clientKey=key,
                               operation="create", values=values[subject]))
    creates = [dict(linkId=link, clientKey=f"edge-{i}", source={"clientKey": keys[source]},
                    target={"clientKey": keys[target]}) for i, (link, source, target) in enumerate(sorted(relations))]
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
    if apply is None:
        return report
    if apply != digest:
        raise ImportFailure("文件、目标、账号或定义与预览不符，请重新核对")
    receipt = client.request("POST", "/api/data/transactions", body)
    if receipt.get("status") == "failed" and receipt.get("committed") is False:
        raise ImportFailure("事务未提交，请核对约束、权限和批次回执")
    if (receipt.get("atomic") is not True or receipt.get("committed") is not True
            or receipt.get("status") != "committed"
            or sorted(row["clientKey"] for row in receipt["results"]) != sorted(row["clientKey"] for row in body["operations"])
            or sorted(row["clientKey"] for row in receipt.get("linkResults", [])) != sorted(row["clientKey"] for row in body["links"])):
        raise ImportFailure("回执无法确认，请用原批次、原文件和原摘要核对")
    return dict(report, committed=True, replayed=receipt.get("replayed", False))


def main():
    parser = argparse.ArgumentParser(description="按原模型 ID 预览实例图，在同一事务内创建新对象与关系")
    parser.add_argument("file", type=Path)
    for argument in ("url", "tenant", "username", "category", "iri-base", "batch"):
        parser.add_argument("--"+argument, required=True)
    parser.add_argument("--select", nargs="+", action="append", required=True)
    parser.add_argument("--link", action="append", default=[])
    parser.add_argument("--apply", help="确认预览摘要并创建新对象，重试须保留原批次")
    args = parser.parse_args()
    client = None
    try:
        base = namespace(args.iri_base)
        with args.file.open("rb") as stream:
            raw = stream.read(LIMIT+1)
        client = Client(args.url)
        user = client.login(args.tenant, args.username, getpass.getpass("密码："))["user"]
        if user["tenantId"] != args.tenant or not user["id"]:
            raise ImportFailure("实际登录身份与请求不符")
        print(json.dumps(review(client, args.tenant, user["id"], args.category, base,
                                args.select, args.link, args.batch, raw, args.apply)))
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
