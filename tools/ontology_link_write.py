"""Create managed links between confirmed destination schemas."""
import unicodedata

from tools.knowledge_base.client import ImportFailure
from tools.ontology_composition import composition_cardinality
from tools.ontology_enum_write import publish_definition
from tools.ontology_link_preview import creation_preview
from tools.ontology_order import ordered_cardinality
from tools.ontology_property_write import link_properties
from tools.ontology_temporal import CARDINALITIES, temporal_cardinality
from tools.ontology_topology import topology_cardinality


LINK_KEYS = {"name", "kind", "description", "source", "target", "properties",
             "forwardLabel", "reverseLabel", "cardinality", "propertyCardinality",
             "ordered", "orderedCardinality", "temporal", "temporalCardinality",
             "topology", "topologyCardinality", "context",
             "composition", "compositionCardinality", "requiredOwner", "cascadeDeleteParts"}


def model_roles(item):
    return ("source", "target", "context") if "context" in item else ("source", "target")


def _constraints(item):
    features = [key for key in ("ordered", "temporal", "topology", "composition")
                if key in item or key + "Cardinality" in item]
    if len(features) > 1 or any(item.get(key) != "true" for key in features if key != "topology"):
        raise ImportFailure("有序、时间、拓扑和组合归属关系须使用单一有效标记")
    if "topology" in features and item.get("topology") not in ("tree", "dag"):
        raise ImportFailure("关系拓扑须为树或 DAG")
    keys = {key + "Cardinality" for key in features}
    if item["properties"]:
        keys.add("propertyCardinality")
    if not keys:
        keys.add("cardinality")
    declared = {key for key in item if key.lower().endswith("cardinality")}
    if declared != keys:
        raise ImportFailure("关系基数声明缺失或混用，请重新导出来源定义图")
    cardinality = item[next(iter(keys))]
    if cardinality not in CARDINALITIES or any(item[key] != cardinality for key in keys):
        raise ImportFailure("关系基数无效或与属性基数不一致")
    constraints = {"cardinality": cardinality}
    for key in features:
        constraints[key] = item[key] if key == "topology" else True
    for key in ("requiredOwner", "cascadeDeleteParts"):
        if "composition" in features:
            if item.get(key) not in ("true", "false"):
                raise ImportFailure("组合关系须显式声明强制归属和级联删除开关")
            # The API omits false booleans from the stored definition and ETag.
            if item[key] == "true":
                constraints[key] = True
        elif key in item:
            raise ImportFailure("非组合关系不能声明强制归属或级联删除")
    return constraints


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
    if item.get("kind") != "link" or item.keys() - LINK_KEYS or not isinstance(item.get("properties"), dict):
        raise ImportFailure("关系含不支持的约束或属性声明")
    constraints = _constraints(item)
    for key in ("name", *model_roles(item), "forwardLabel", "reverseLabel"):
        value = item.get(key)
        if (not isinstance(value, str) or not 1 <= len(value) <= 128
                or value != unicodedata.normalize("NFC", value.strip())
                or any(unicodedata.category(c) == "Cc" for c in value)):
            raise ImportFailure("关系名称、方向名称或端点名称无效")
    link = dict(forwardName=item["forwardLabel"], reverseName=item["reverseLabel"],
                onDelete="restrict", storageBinding={"mode": "managed"}, **constraints)
    for role in model_roles(item):
        link[role + "SchemaId"] = _endpoint(tenant, category, item[role], models)
    topology_cardinality(link)
    composition_cardinality(link)
    ordered_cardinality(link)
    temporal_cardinality(link)
    if item["properties"]:
        link["properties"] = link_properties(item, group)
    payload = dict(kind="link", categoryId=category, groupId=group, name=item["name"], link=link)
    if item.get("description"):
        payload["description"] = item["description"]
    return payload


def publish_link(client, tenant, category, group, item, models, record):
    payload = link_payload(tenant, category, group, item, models)
    if any(payload["link"][role + "SchemaId"].startswith("pending:") for role in model_roles(item)):
        raise ImportFailure("关系端点仍是预览标识，不能发布")
    return publish_definition(client, tenant, payload, None, record,
                              lambda statements: creation_preview(statements, payload["link"]))
