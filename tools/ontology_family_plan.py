"""Project nullable additions onto a visible subtree without changing abstract flags."""
from copy import deepcopy

from tools.knowledge_base.client import ImportFailure
from tools.ontology_schema_write import _inherit, _local_declarations, _resolved_schema


def parent_id(row):
    model = row["definition"].get("schema") or {}
    return (model.get("baseSchemaRef") or {}).get("id")


def _ancestors(catalog, payload, enums):
    chain = payload["schema"].get("ancestorIds", [])
    if (len(chain) > 8 or len(set(chain)) != len(chain) or payload["id"] in chain
            or parent_id({"definition": payload}) != (chain[-1] if chain else None)):
        raise ImportFailure("整族追加的外部祖先链无效")
    result = []
    for depth, key in enumerate(chain):
        row = catalog["current"].get(key)
        if not row or row["status"] != "active" or not row["etag"] or key in catalog["drafts"]:
            raise ImportFailure("整族追加的外部祖先不可见、未生效或存在草稿")
        definition = row["definition"]
        if (definition["id"] != key or definition["kind"] != "schema"
                or definition["tenantId"] != payload["tenantId"]
                or definition["categoryId"] != payload["categoryId"]
                or definition["schema"].get("ancestorIds", []) != chain[:depth]
                or parent_id(row) != (chain[depth - 1] if depth else None)):
            raise ImportFailure("整族追加的外部祖先与目标父链不一致")
        _resolved_schema(definition, enums)
        result.append(row)
    return result


def family_projection(catalog, payload, enums):
    root = payload["id"]
    tenant, category = payload["tenantId"], payload["categoryId"]
    rows = catalog["current"]
    ancestors = _ancestors(catalog, payload, enums)
    children = {}
    for identity, row in sorted(rows.items()):
        children.setdefault(parent_id(row), []).append(identity)
    queue = [root]
    expected = {}
    for identity in queue:
        row = rows[identity]
        definition = payload if identity == root else deepcopy(row["definition"])
        model = definition["schema"]
        if (row["status"] != "active" or not row["etag"] or definition["id"] != identity
                or definition["tenantId"] != tenant or definition["categoryId"] != category
                or model["mode"] != "schema_2_db" or model["storageLayout"] != "single"
                or type(model.get("abstract", False)) is not bool
                or model.get("abstract", False) != row["definition"]["schema"].get("abstract", False)
                or any(model.get(k) for k in ("storageBinding", "droppedFieldIds",
                                              "inheritedDroppedFields", "retainedDeclarations"))
                or any(p.get(k) for p in model["properties"] for k in
                       ("deprecated", "fileKind", "mapping", "calculation", "backfillFromFieldId"))):
            raise ImportFailure("整族追加仅支持同分类生效的托管单表和标量或枚举字段，不能改变抽象性质")
        parent = parent_id(row)
        if identity != root:
            item = dict(name=definition["name"], parent=expected[parent]["name"])
            _local_declarations(model, rows[parent], tenant, category, item)
            _inherit(model, dict(rows[parent], definition=expected[parent]), tenant, category, item)
        _resolved_schema(definition, enums)
        expected[identity] = definition
        queue.extend(children.get(identity, []))
        if len(queue) > 32:
            raise ImportFailure("整族追加超过 32 个模型")
    if any(key in expected or parent_id(row) in expected for key, row in catalog["drafts"].items()):
        raise ImportFailure("继承族含未处理的根或子模型草稿")
    return expected, ancestors
