"""Build target-local LinkProperty declarations from an ordered RDF projection."""
import json
from uuid import UUID, uuid5

from tools.knowledge_base.client import ImportFailure
from tools.ontology_export import TYPES
from tools.ontology_properties import PROPERTY_TYPES, canonical_uuid, property_types


IMPORT_TYPES = {TYPES[kind]: kind for kind in PROPERTY_TYPES}


def link_properties(item, group):
    fields = item.get("properties")
    title = item.get("name")
    if (not isinstance(fields, dict) or not 1 <= len(fields) <= 16
            or not isinstance(title, str) or not title.strip() or not canonical_uuid(group)):
        raise ImportFailure("关系属性须有目标分组、关系名称和 1 至 16 个声明")
    namespace = UUID(group)
    ordered = [None] * len(fields)
    for key, field in fields.items():
        if (not isinstance(field, dict) or field.keys() - {"name", "index", "range", "description"}
                or field.get("description", "") != "" or not isinstance(field.get("name"), str)
                or field["name"].casefold() != key or not isinstance(field.get("range"), str)
                or field["range"] not in IMPORT_TYPES):
            raise ImportFailure("关系属性名称、类型或声明不合法")
        index = field.get("index")
        if type(index) is not int or not 0 <= index < len(fields) or ordered[index] is not None:
            raise ImportFailure("关系属性序号须从零开始、连续且不重复")
        seed = json.dumps(["linkProperty", title.casefold(), key], ensure_ascii=False, separators=(",", ":"))
        ordered[index] = dict(id=str(uuid5(namespace, seed)), name=field["name"], dataType=IMPORT_TYPES[field["range"]])
    property_types(dict(properties=ordered, storageBinding={"mode": "managed"},
                        cardinality=item.get("propertyCardinality"), onDelete="restrict"))
    return ordered
