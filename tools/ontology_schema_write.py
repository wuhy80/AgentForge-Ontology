"""Create managed schemas, including children, or append nullable physical fields."""
from copy import deepcopy
import json
import re
from uuid import UUID, uuid5

from tools.knowledge_base.client import ImportFailure
from tools.ontology_enum_write import publish_definition
from tools.ontology_export import TYPES


IMPORT_TYPES = {TYPES[t]: t for t in ("string", "int64", "decimal", "boolean", "timestamp")}


def _enum_binding(field, tenant, category, enums):
    if "enum" not in field:
        return None
    title = field["enum"]
    row = (enums or {}).get(title.casefold())
    if not row or field["range"] != "string":
        raise ImportFailure("枚举字段须为字符串且引用目标可见的枚举")
    definition = row["definition"]
    if (row["status"] != "active" or not row["etag"] or not definition["id"]
            or definition["kind"] != "enum" or definition["tenantId"] != tenant
            or definition["categoryId"] != category or definition["name"] != title
            or not 1 <= len(definition["enum"]["values"]) <= 1024):
        raise ImportFailure("目标枚举与当前计划不一致")
    return definition["id"]


def _encoded_size(values):
    # Match encoding/json's default HTML and line separator escaping.
    raw = json.dumps(values, ensure_ascii=False, separators=(",", ":"))
    return (len(raw.encode()) + 5 * sum(raw.count(c) for c in "<>&")
            + 3 * sum(raw.count(c) for c in "\u2028\u2029"))


def _resolved_schema(payload, enums):
    result = deepcopy(payload)
    by_id = {row["definition"]["id"]: row for row in (enums or {}).values()}
    seen, size = set(), 0
    for prop in result["schema"]["properties"]:
        identity = prop.get("enumId")
        if identity is None:
            continue
        row = by_id.get(identity)
        if (not row or row["status"] != "active" or not row["etag"]
                or row["definition"]["tenantId"] != payload["tenantId"]
                or row["definition"]["categoryId"] != payload["categoryId"]
                or row["definition"]["kind"] != "enum" or prop["dataType"] != "string"):
            raise ImportFailure("有效模型引用的枚举不在可见目录中")
        seen.add(identity)
        prop.update(enumValues=row["definition"]["enum"]["values"], enumEtag=row["etag"])
        size += _encoded_size(prop["enumValues"]) + len(identity.encode()) + len(row["etag"].encode())
        if len(seen) > 32 or size > 256 * 1024:
            raise ImportFailure("模型超过 32 个枚举引用或展开元数据超过 256 KiB")
    if _encoded_size(result) > 1024 * 1024:
        raise ImportFailure("展开后的模型超过 1 MiB")
    return result


def _inherit(schema, parent, tenant, category, item):
    """Mirror CompileSchemaInheritance for the supported managed subset."""
    base = parent["definition"]
    if (parent["status"] != "active" or not parent["etag"] or not base["id"]
            or base["kind"] != "schema" or base["tenantId"] != tenant
            or base["categoryId"] != category or base["name"] != item["parent"]
            or base["name"].casefold() == item["name"].casefold()):
        raise ImportFailure("父模型与目标分类或迁移计划不一致")
    model = base["schema"]
    if (model["mode"] != "schema_2_db" or model["storageLayout"] != "single"
            or any(model.get(key) for key in ("storageBinding", "droppedFieldIds",
                                               "inheritedDroppedFields", "retainedDeclarations"))):
        raise ImportFailure("父模型须为不含移除记录和保留声明的平台托管单表")
    previous = model.get("ancestorIds", [])
    ancestors = [*previous, base["id"]]
    if (len(ancestors) > 8 or len(set(ancestors)) != len(ancestors) or not all(ancestors)
            or model.get("baseSchemaRef") != ({"id": previous[-1]} if previous else None)):
        raise ImportFailure("父模型祖先链不完整、重复或超过八层")
    schema.update(baseSchemaRef={"id": base["id"]}, ancestorIds=ancestors)
    for collection in ("properties", "indexes"):
        inherited = deepcopy(model.get(collection, []))
        for member in inherited:
            if not member["id"] or ("inheritedFrom" in member and member["inheritedFrom"] not in previous):
                raise ImportFailure("继承声明的来源不属于父模型祖先链")
            member.setdefault("inheritedFrom", base["id"])
            if collection == "properties":
                if any(member.get(k) for k in ("deprecated", "fileKind", "mapping", "calculation")):
                    raise ImportFailure("暂不支持继承退役、文件、映射或计算字段")
                for key in ("backfillFromFieldId", "enumValues", "enumEtag"):
                    member.pop(key, None)
        if inherited:
            schema[collection] = inherited + schema.get(collection, [])
    fields = schema["properties"]
    if ((not fields and not schema.get("abstract")) or len(fields) > 128 or len({p["id"] for p in fields}) != len(fields)
            or len({p["name"].strip().casefold() for p in fields}) != len(fields)):
        raise ImportFailure("继承后字段冲突、超过 128 个或具体模型缺少有效字段")


def _local_declarations(schema, parent, tenant, category, item):
    """Verify the target's compiled inheritance before editing local declarations."""
    expected = {"properties": [], "abstract": True}
    _inherit(expected, parent, tenant, category, item)
    for key in ("baseSchemaRef", "ancestorIds"):
        if schema.get(key) != expected[key]:
            raise ImportFailure("已有子模型的父模型或祖先链与目标不一致")
    for key in ("properties", "indexes"):
        members = schema.get(key, [])
        inherited = expected.get(key, [])
        for member in members[:len(inherited)]:
            if key == "properties":
                member.pop("enumEtag", None)
                member.pop("enumValues", None)
        if members[:len(inherited)] != inherited or any(
                m.get("inheritedFrom") for m in members[len(inherited):]):
            raise ImportFailure("已有子模型的继承字段或索引与父模型不一致")
        if inherited:
            schema[key] = members[len(inherited):]


def schema_payload(tenant, category, group, item, current, enums=None, parent=None, *, family=False):
    abstract = item.get("abstract", False)
    if type(abstract) is not bool:
        raise ImportFailure("模型抽象标记无效")
    if item["kind"] != "schema" or bool(item.get("parent")) != (parent is not None):
        raise ImportFailure("子模型须解析已生效父模型")
    if current is None:
        payload = dict(kind="schema", categoryId=category, groupId=group, name=item["name"],
                       schema=dict(mode="schema_2_db", storageLayout="single", properties=[]))
        if abstract:
            payload["schema"]["abstract"] = True
        if item.get("description"):
            payload["description"] = item["description"]
    else:
        payload = deepcopy(current["definition"])
        if (current["status"] != "active" or not current["etag"] or not payload["id"]
                or payload["tenantId"] != tenant or payload["categoryId"] != category
                or not payload["groupId"] or payload["kind"] != "schema"
                or payload["name"] != item["name"]
                or payload.get("description", "") != item.get("description", "")):
            raise ImportFailure("追加对象的当前定义与计划不一致")
    schema = payload["schema"]
    if schema.get("abstract", False) is not abstract:
        raise ImportFailure("来源与目标抽象性质不同，请核对来源图，不支持自动转换")
    if (schema["mode"] != "schema_2_db" or schema["storageLayout"] != "single"
            or (current is not None and abstract and not family)
            or any(schema.get(key) for key in ("storageBinding",
                                               "inheritedDroppedFields", "retainedDeclarations"))):
        raise ImportFailure("仅支持默认平台单表，已有抽象模型须通过整族步骤追加")
    if current is not None and parent is not None:
        _local_declarations(schema, parent, tenant, category, item)
    elif schema.get("baseSchemaRef") or schema.get("ancestorIds"):
        raise ImportFailure("已有子模型不能移除父模型")
    fields = item["fields"]
    props = schema["properties"]
    occupied = set(schema.get("droppedFieldIds", []))
    retained = set()
    for prop in props:
        key = prop["name"].casefold()
        if (any(prop.get(k) for k in ("deprecated", "fileKind",
                                     "mapping", "inheritedFrom", "calculation"))
                or not prop["id"] or prop["id"] in occupied or key in retained or key not in fields
                or prop["name"] != fields[key]["name"] or TYPES.get(prop["dataType"]) != fields[key]["range"]):
            raise ImportFailure("已有字段缺失、发生变化或含不支持的字段绑定")
        identity = _enum_binding(fields[key], tenant, category, enums)
        if prop.get("enumId") != identity or (identity and prop["dataType"] != "string"):
            raise ImportFailure("已有字段不能改绑、移除或新增枚举引用")
        # Expanded values are read-only and can change when an earlier step appends codes.
        prop.pop("enumValues", None)
        prop.pop("enumEtag", None)
        retained.add(key)
        occupied.add(prop["id"])
    if any(field.get("description") for field in fields.values()):
        raise ImportFailure("不支持带字段说明的对象迁移")
    added = fields.keys() - retained
    if (not added and (current is not None or (parent is None and not abstract))) or len(fields) > 128:
        raise ImportFailure("缺少新增属性或合并后超过 128 个属性")
    namespace = UUID(payload["groupId"])
    for key in sorted(added):
        field = fields[key]
        data_type = IMPORT_TYPES.get(field["range"])
        identity = str(uuid5(namespace, json.dumps([item["name"].casefold(), key], ensure_ascii=False,
                                                   separators=(",", ":"))))
        if not data_type or identity in occupied:
            raise ImportFailure("属性类型不支持或新增属性标识已被使用")
        prop = dict(id=identity, name=field["name"], dataType=data_type, nullable=True)
        enum_id = _enum_binding(field, tenant, category, enums)
        if enum_id:
            prop["enumId"] = enum_id
        if data_type == "decimal":
            prop.update(precision=38, scale=10)
        props.append(prop)
        occupied.add(identity)
    if parent is not None:
        _inherit(schema, parent, tenant, category, item)
    # Creation gains the server's UUID and tenant in the read response.
    _resolved_schema(payload if current else dict(payload, id="0" * 36, tenantId=tenant), enums)
    return payload


def publish_schema(client, tenant, category, group, item, current, record, enums=None, parent=None):
    payload = schema_payload(tenant, category, group, item, current, enums, parent)

    def expected(statements):
        if not isinstance(statements, list) or any(not isinstance(s, str) or ";" in s for s in statements):
            return False
        if current is None:
            return len(statements) == 1 and statements[0].startswith("CREATE TABLE ")
        count = len(payload["schema"]["properties"]) - len(current["definition"]["schema"]["properties"])
        # Platform additions refresh row ETags after installing all nullable columns.
        return (len(statements) == count + 1
                and all(re.fullmatch(r"ALTER TABLE \S+ ADD COLUMN .+", s) for s in statements[:-1])
                and statements[-1].startswith("UPDATE ") and "etag" in statements[-1])

    return publish_definition(client, tenant, payload, current, record, expected,
                              resolve_active=lambda definition: _resolved_schema(definition, enums))
