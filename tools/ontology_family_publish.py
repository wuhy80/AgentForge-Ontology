"""Publish one reviewed nullable-field addition across a managed subtree."""
import hashlib
import json
import re
from urllib.parse import quote

from tools.knowledge_base.client import ApiFailure, ImportFailure
from tools.ontology_enum_write import ROOT
from tools.ontology_properties import canonical_uuid
from tools.ontology_schema_write import _resolved_schema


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
            # Abstract members keep an empty managed table and need the same DDL.
            previous = {p["id"] for p in current[identity]["definition"]["schema"]["properties"]}
            added = [p for p in expected[identity]["schema"]["properties"] if p["id"] not in previous]
            if not added or not any(member.get("statements") == _statements(identity, added, pg)
                                    for pg in (False, True)):
                raise ImportFailure("继承族表变更与可空列追加计划不一致")
    return tags


def _plan_etag(tenant, root, draft, current, tags, ancestors):
    # Metadata's schemaFamilyPlanETag binds external ancestors in chain order.
    # Only reparenting (never an addition) also exposes them in the response.
    stamp = ["schema-family-addition-v1", tenant, root, draft]
    stamp.extend([key, current[key]["etag"], current[key]["status"], tags[key]] for key in sorted(tags))
    stamp.extend([row["definition"]["id"], row["etag"], row["status"]] for row in ancestors)
    return hashlib.sha256(json.dumps(stamp, ensure_ascii=False, separators=(",", ":")).encode()).hexdigest()


def publish_family(client, tenant, current, expected, record, *, ancestors=(), enums=None):
    """The first expected definition owns the draft and the single step receipt."""
    root = next(iter(expected))
    payload = expected[root]
    for key, definition in expected.items():
        abstract = current[key]["definition"]["schema"].get("abstract", False)
        if not isinstance(abstract, bool) or definition["schema"].get("abstract", False) is not abstract:
            raise ImportFailure("继承族追加不能改变成员的抽象性质")
    if ([row["definition"]["id"] for row in ancestors] != payload["schema"].get("ancestorIds", [])
            or any(row["status"] != "active" or not row["etag"] for row in ancestors)):
        raise ImportFailure("继承族外部祖先与计划不一致")
    resolved = {key: _resolved_schema(definition, enums) for key, definition in expected.items()}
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
    if plan != _plan_etag(tenant, root, tag, current, tags, ancestors):
        raise ImportFailure("继承族预览摘要与成员或外部祖先修订不一致")
    record(stage="publishing", name=title, id=root, etag=tag, familyETags=tags, planETag=plan)

    def record_publication(publication):
        if (not isinstance(publication, dict) or publication.get("tenantId") != tenant
                or publication.get("rootId") != root or publication.get("planETag") != plan
                or not canonical_uuid(publication.get("id"))):
            return False
        record(stage="family_publication", publicationId=publication["id"])
        return True

    try:
        result = client.request("POST", path + "/family-publish", {"planETag": plan}, etag=tag)
    except ApiFailure as error:
        record_publication(error.publication)
        raise
    if (not record_publication(result) or result.get("status") != "succeeded" or result.get("error")
            or _members(result, current, expected, tag, "succeeded") != tags):
        raise ImportFailure("继承族发布未确认，请核对回执")
    rows = {}
    for identity, definition in expected.items():
        active = client.request("GET", ROOT + "/" + quote(identity, safe=""))
        if (active.get("status") != "active" or active.get("etag") != tags[identity]
                or active.get("definition") != resolved[identity]):
            raise ImportFailure("继承族发布后成员与计划不一致，请核对回执")
        rows[identity] = dict(active, definition=definition)
    record(stage="active", name=title, id=root, etag=tag)
    return rows
