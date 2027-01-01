"""Create plain managed links between confirmed destination schemas."""
import re
import unicodedata

from tools.knowledge_base.client import ImportFailure
from tools.ontology_enum_write import publish_definition
from tools.ontology_property_write import link_properties
from tools.ontology_temporal import CARDINALITIES


PLAIN_KEYS = {"name", "kind", "description", "source", "target", "properties",
              "forwardLabel", "reverseLabel", "cardinality", "propertyCardinality"}


def _endpoint(tenant, category, title, models):
    row = models.get(title.casefold())
    if not row or row["status"] != "active" or not row["etag"]:
        raise ImportFailure("关系端点缺少可见生效模型或前置创建步骤")
    definition = row["definition"]
    schema = definition.get("schema")
    if (definition["kind"] != "schema" or definition["tenantId"] != tenant
            or definition["categoryId"] != category or definition["name"] != title
            or not definition["id"] or not schema or schema.get("abstract")
            or schema.get("mode") != "schema_2_db" or schema.get("storageLayout") != "single"
            or schema.get("storageBinding") is not None):
        raise ImportFailure("关系端点须为目标分类内的平台托管具体单表模型")
    return definition["id"]


def link_payload(tenant, category, group, item, models):
    if item.get("kind") != "link" or item.keys() - PLAIN_KEYS or not isinstance(item.get("properties"), dict):
        raise ImportFailure("仅支持新建无特殊约束的普通托管关系")
    has_properties = bool(item["properties"])
    card_key = "propertyCardinality" if has_properties else "cardinality"
    if item.keys() & {"cardinality", "propertyCardinality"} != {card_key}:
        raise ImportFailure("普通关系与属性关系的基数声明缺失或混用")
    cardinality = item[card_key]
    if cardinality not in CARDINALITIES:
        raise ImportFailure("普通关系缺少有效基数，请重新导出来源定义图")
    for key in ("name", "source", "target", "forwardLabel", "reverseLabel"):
        value = item.get(key)
        if (not isinstance(value, str) or not 1 <= len(value) <= 128
                or value != unicodedata.normalize("NFC", value.strip())
                or any(unicodedata.category(c) == "Cc" for c in value)):
            raise ImportFailure("关系名称、方向名称或端点名称无效")
    link = dict(sourceSchemaId=_endpoint(tenant, category, item["source"], models),
                targetSchemaId=_endpoint(tenant, category, item["target"], models),
                forwardName=item["forwardLabel"], reverseName=item["reverseLabel"],
                cardinality=cardinality, onDelete="restrict", storageBinding={"mode": "managed"})
    if has_properties:
        link["properties"] = link_properties(item, group)
    payload = dict(kind="link", categoryId=category, groupId=group, name=item["name"], link=link)
    if item.get("description"):
        payload["description"] = item["description"]
    return payload


def _creation_preview(statements, has_properties=False):
    if not isinstance(statements, list) or not statements or any(
            not isinstance(s, str) or ";" in s for s in statements):
        return False
    create = statements[0]
    if create.count("edge_values") != int(has_properties):
        return False
    if create.count("ON DELETE RESTRICT ON UPDATE RESTRICT") != 2:
        return False
    if re.fullmatch(r"CREATE TABLE `af_l_[0-9a-f]{32}` \(.+\) ENGINE=InnoDB ROW_FORMAT=DYNAMIC", create):
        return len(statements) == 1 and (not has_properties or ",`edge_values` json NULL," in create)
    # PostgreSQL emits separate index creation statements after the table.
    match = re.fullmatch(r'CREATE TABLE (public\."af_l_[0-9a-f]{32}") \(.+\)', create)
    if (not match or not 3 <= len(statements) <= 5
            or has_properties and ',"edge_values" jsonb,' not in create):
        return False
    pattern = r'CREATE (?:UNIQUE )?INDEX "[a-z0-9_]+" ON ' + re.escape(match[1]) + r' \([a-z_",]+\)'
    return all(re.fullmatch(pattern, sql) for sql in statements[1:])


def publish_link(client, tenant, category, group, item, models, record):
    payload = link_payload(tenant, category, group, item, models)
    if any(payload["link"][side].startswith("pending:") for side in ("sourceSchemaId", "targetSchemaId")):
        raise ImportFailure("关系端点仍是预览标识，不能发布")
    return publish_definition(client, tenant, payload, None, record,
                              lambda statements: _creation_preview(statements, bool(item["properties"])))
