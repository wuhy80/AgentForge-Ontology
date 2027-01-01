"""Create flat managed schemas or append nullable physical fields."""
from copy import deepcopy
import json
import re
from uuid import UUID, uuid5

from tools.knowledge_base.client import ImportFailure
from tools.ontology_enum_write import publish_definition
from tools.ontology_export import TYPES


IMPORT_TYPES = {TYPES[t]: t for t in ("string", "int64", "decimal", "boolean", "timestamp")}


def schema_payload(tenant, category, group, item, current):
    if item["kind"] != "schema" or item.get("parent"):
        raise ImportFailure("只支持无父模型的单表对象")
    if current is None:
        payload = dict(kind="schema", categoryId=category, groupId=group, name=item["name"],
                       schema=dict(mode="schema_2_db", storageLayout="single", properties=[]))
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
    if (schema["mode"] != "schema_2_db" or schema["storageLayout"] != "single"
            or any(schema.get(key) for key in ("baseSchemaRef", "abstract", "storageBinding", "ancestorIds",
                                               "inheritedDroppedFields", "retainedDeclarations"))):
        raise ImportFailure("只支持默认平台无继承的具体单表对象")
    fields = item["fields"]
    props = schema["properties"]
    occupied = set(schema.get("droppedFieldIds", []))
    retained = set()
    for prop in props:
        key = prop["name"].casefold()
        if (any(prop.get(k) for k in ("deprecated", "fileKind", "enumId", "enumValues", "enumEtag",
                                     "mapping", "inheritedFrom", "calculation"))
                or not prop["id"] or prop["id"] in occupied or key in retained or key not in fields
                or prop["name"] != fields[key]["name"] or TYPES.get(prop["dataType"]) != fields[key]["range"]):
            raise ImportFailure("已有字段缺失、发生变化或含不支持的字段绑定")
        retained.add(key)
        occupied.add(prop["id"])
    if any(field.get("enum") or field.get("description") for field in fields.values()):
        raise ImportFailure("不支持带枚举引用或字段说明的对象迁移")
    added = fields.keys() - retained
    if not added or len(fields) > 128:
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
        if data_type == "decimal":
            prop.update(precision=38, scale=10)
        props.append(prop)
        occupied.add(identity)
    return payload


def publish_schema(client, tenant, category, group, item, current, record):
    payload = schema_payload(tenant, category, group, item, current)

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

    return publish_definition(client, tenant, payload, current, record, expected)
