"""Reconstruct the target of a completed ontology_import without contacting either site."""
import json
from urllib.parse import quote, unquote
from uuid import UUID

from rdflib.exceptions import ParserError

from tools.knowledge_base.client import ImportFailure
from tools.ontology_check import read_graph
from tools.ontology_import import digest, field_ids, plan_import, receipt_header, resolve, source_link_id


def unique_object(pairs):
    obj = dict(pairs)
    if len(obj) != len(pairs):
        raise ImportFailure("回执 JSON 含重复键")
    return obj


def read_mapping(graph_path, receipt_path, url, tenant, category, base):
    with receipt_path.open("rb") as stream:
        raw = stream.read(16 * 1024 * 1024 + 1)
    if len(raw) > 16 * 1024 * 1024 or raw.count(b"\n") > 3004:
        raise ImportFailure("定义回执超过 16 MiB 或定义数量超限")
    try:
        events = [json.loads(line.decode(), object_pairs_hook=unique_object) for line in raw.splitlines()]
        start, destination, folder, *steps, end = events
        group = folder["id"]
        if (end != {"stage": "complete", "sha256": digest(events[:-1])}
                or destination != {"stage": "categories", "id": category}
                or folder != {"stage": "groups", "id": group} or category == group
                or str(UUID(category)) != category or str(UUID(group)) != group):
            raise ImportFailure("定义回执不完整、摘要错误或目标分类不符")
        managed = [source_link_id(iri, base) for iri in start["managed"]]
        plan = plan_import(read_graph(graph_path), url, tenant, start["username"],
                           start["category"], start["group"], managed)
        if (plan["namespace"] != base or receipt_header(plan) != start
                or len(steps) != 3 * len(plan["definitions"])):
            raise ImportFailure("源定义图、命名空间、目标站点或租户与发布计划不符")
        records, ids, iris = reconstruct(plan, category, group, steps)
        return records, ids, iris, end["sha256"]
    except (ParserError, KeyError, TypeError, AttributeError, ValueError, RecursionError) as error:
        raise ImportFailure("无法核对定义图或发布回执，请使用完整的新格式回执") from error


def reconstruct(plan, category, group, steps):
    ids, records, iris = {}, {}, {}
    base = plan["namespace"]

    def bind(iri, identity):
        if (str(UUID(identity)) != identity or identity in iris or iri in ids
                or identity in (category, group, iri.rsplit("/", 1)[-1])):
            raise ImportFailure("回执中的稳定 ID 缺失、重复或冲突")
        ids[iri] = identity
        iris[identity] = iri

    for i, item in enumerate(plan["definitions"]):
        creating, draft, active = steps[3*i:3*i+3]
        iri, identity, etag = item["iri"], draft["id"], draft["etag"]
        fields = field_ids(item, group)
        if (creating != dict(stage="creating", iri=iri) or not isinstance(etag, str) or not etag
                or draft != dict(stage="draft", iri=iri, id=identity, etag=etag)
                or active != dict(stage="active", iri=iri, id=identity, fields=fields)):
            raise ImportFailure("定义创建、草稿、字段或生效 ID 与回执不符")
        bind(iri, identity)
        definition = resolve(item, ids, category, group, fields)
        definition.update(id=identity, tenantId=plan["tenant"])
        if "link" in item:
            for source, key in fields.items():
                bind(source, key)
        if "schema" in item:
            prefix = base + "field/" + iri.removeprefix(base + "schema/") + "/"
            for source, key in fields.items():
                suffix = source.removeprefix(prefix)
                if not source.startswith(prefix) or not suffix or quote(unquote(suffix), safe="") != suffix:
                    raise ImportFailure("字段 IRI 与声明模型不符")
                bind(source, key)
            schema = definition["schema"]
            if "baseSchemaRef" in schema:
                parent = schema["baseSchemaRef"]["id"]
                inherited = records[parent]["definition"]["schema"]["properties"]
                schema["properties"].extend(dict(p, inheritedFrom=p.get("inheritedFrom", parent))
                                            for p in inherited)
        records[identity] = dict(definition=definition, etag=etag, status="active")
    return records, ids, iris


def select_mapping(records, ids, iris, base, selections, links):
    """Resolve field IDs within each effective schema, including the declaring ancestor."""
    selected = []
    try:
        for schema, *keys in selections:
            target = ids[base + "schema/" + quote(schema, safe="")]
            fields = {}
            for prop in records[target]["definition"]["schema"]["properties"]:
                source = unquote(iris[prop["id"]].rsplit("/", 1)[1])
                if source in fields:
                    raise ImportFailure("模型的有效字段 ID 存在歧义")
                fields[source] = prop["id"]
            selected.append([target, *(fields[key] for key in keys)])
        mapped_links = [ids[base + "link/" + quote(link, safe="")] for link in links]
        selected_models = {item[0] for item in selected}
        for identity in mapped_links:
            context = records[identity]["definition"]["link"].get("contextSchemaId")
            if context is not None and context not in selected_models:
                raise ImportFailure("所选拓扑关系须用 --select 同时选择上下文模型")
        return selected, mapped_links
    except KeyError as error:
        raise ImportFailure("所选源模型、字段或关系缺少明确映射") from error
