"""Project a concrete root's nullable additions onto its visible subtree."""
from copy import deepcopy

from tools.knowledge_base.client import ImportFailure
from tools.ontology_schema_write import _inherit, _local_declarations, _resolved_schema


def parent_id(row):
    model = row["definition"].get("schema") or {}
    return (model.get("baseSchemaRef") or {}).get("id")


def family_projection(catalog, payload):
    root = payload["id"]
    tenant, category = payload["tenantId"], payload["categoryId"]
    rows = catalog["current"]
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
                or any(model.get(k) for k in ("abstract", "storageBinding", "droppedFieldIds",
                                              "inheritedDroppedFields", "retainedDeclarations"))
                or any(p.get(k) for p in model["properties"] for k in
                       ("enumId", "deprecated", "fileKind", "mapping", "calculation", "backfillFromFieldId"))):
            raise ImportFailure("整族追加仅支持同分类生效的具体托管单表和普通标量字段")
        parent = parent_id(row)
        if identity == root:
            if parent or model.get("ancestorIds"):
                raise ImportFailure("整族追加须从无父模型的根开始")
        else:
            item = dict(name=definition["name"], parent=expected[parent]["name"])
            _local_declarations(model, rows[parent], tenant, category, item)
            _inherit(model, dict(rows[parent], definition=expected[parent]), tenant, category, item)
        _resolved_schema(definition, {})
        expected[identity] = definition
        queue.extend(children.get(identity, []))
        if len(queue) > 32:
            raise ImportFailure("整族追加超过 32 个模型")
    if any(key in expected or parent_id(row) in expected for key, row in catalog["drafts"].items()):
        raise ImportFailure("继承族含未处理的根或子模型草稿")
    return expected
