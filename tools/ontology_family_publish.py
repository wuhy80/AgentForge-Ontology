"""Publish one reviewed nullable-field addition across a managed subtree."""
import hashlib
import json
import re
from urllib.parse import quote

from tools.knowledge_base.client import ImportFailure
from tools.ontology_enum_write import ROOT


def _physical(prefix, identity):
    return prefix + hashlib.sha256(json.dumps(identity, ensure_ascii=False).encode()).hexdigest()[:32]


def _statements(identity, added, pg):
    # Mirror the two managed adapters' nullable-column plans, including row ETag refresh.
    mark = '"' if pg else "`"
    table = ("public." if pg else "") + mark + _physical("af_s_", identity) + mark
    types = {
        "string": 'character varying(255) COLLATE "C"' if pg else
                  "varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin",
        "int64": "bigint", "boolean": "boolean" if pg else "tinyint(1)",
        "decimal": "numeric(38,10)" if pg else "decimal(38,10)",
        "timestamp": "timestamp(6) with time zone" if pg else "datetime(6)",
    }
    statements, assignments = [], []
    for index, prop in enumerate(added, 1):
        column = mark + _physical("f_", prop["id"]) + mark
        kind = types[prop["dataType"]] + ("" if pg else " NULL")
        statements.append(f"ALTER TABLE {table} ADD COLUMN {column} {kind}")
        assignments.append(column + ("=$" + str(index) if pg else "=?"))
    assignments.append('"etag"=gen_random_uuid()::text' if pg else "`etag`=UUID()")
    condition = '"tenant_id"=$' + str(len(added) + 1) if pg else "`tenant_id`=?"
    statements.append(f"UPDATE {table} SET {','.join(assignments)} WHERE {condition}")
    return statements


def _digest(value):
    return isinstance(value, str) and re.fullmatch("[0-9a-f]{64}", value)


def _members(response, current, expected, draft, status):
    members = response.get("members")
    root = next(iter(expected))
    if (response.get("rootId") != root or response.get("changeKind") or response.get("ancestors")
            or not isinstance(members, list) or len(members) != len(expected)):
        raise ImportFailure("继承族范围或变更类型与计划不一致")
    tags = {}
    for member in members:
        identity = member["definitionId"]
        etag = member.get("etag")
        if (identity not in expected or identity in tags or member.get("status") != status
                or member.get("name") != expected[identity]["name"]
                or member.get("previousETag") != current[identity]["etag"]
                or not _digest(etag) or etag == current[identity]["etag"]
                or (identity == root and etag != draft)):
            raise ImportFailure("继承族成员或修订与计划不一致")
        tags[identity] = etag
        if status == "preview":
            previous = {p["id"] for p in current[identity]["definition"]["schema"]["properties"]}
            added = [p for p in expected[identity]["schema"]["properties"] if p["id"] not in previous]
            if not added or not any(member.get("statements") == _statements(identity, added, pg)
                                    for pg in (False, True)):
                raise ImportFailure("继承族表变更与可空列追加计划不一致")
    return tags


def publish_family(client, tenant, current, expected, record):
    """The first expected definition owns the draft and the single step receipt."""
    root = next(iter(expected))
    payload = expected[root]
    title = payload["name"]
    path = ROOT + "/" + quote(root, safe="")
    old = current[root]["etag"]
    record(stage="updating", name=title, id=root, etag=old)
    draft = client.request("PUT", path + "/draft", payload, etag=old)
    tag = draft.get("etag")
    if (draft.get("status") != "draft" or draft.get("definition") != payload
            or not _digest(tag) or tag == old):
        raise ImportFailure("继承族根草稿与计划不一致，未发起发布")
    record(stage="draft", name=title, id=root, etag=tag)
    preview = client.request("POST", path + "/family-preview", etag=tag)
    plan = preview.get("etag")
    if not _digest(plan):
        raise ImportFailure("继承族预览缺少有效摘要")
    tags = _members(preview, current, expected, tag, "preview")
    record(stage="publishing", name=title, id=root, etag=tag, familyETags=tags, planETag=plan)
    result = client.request("POST", path + "/family-publish", {"planETag": plan}, etag=tag)
    if (result.get("status") != "succeeded" or result.get("tenantId") != tenant
            or not result.get("id") or result.get("error") or result.get("planETag") != plan
            or _members(result, current, expected, tag, "succeeded") != tags):
        raise ImportFailure("继承族发布未确认，请核对回执")
    rows = {}
    for identity, definition in expected.items():
        active = client.request("GET", ROOT + "/" + quote(identity, safe=""))
        if (active.get("status") != "active" or active.get("etag") != tags[identity]
                or active.get("definition") != definition):
            raise ImportFailure("继承族发布后成员与计划不一致，请核对回执")
        rows[identity] = active
    record(stage="active", name=title, id=root, etag=tag)
    return rows
