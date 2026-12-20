"""Scalar property profile for managed Link instances."""
import re
import unicodedata
from urllib.parse import quote, urlencode
from uuid import UUID

from tools.knowledge_base.client import ImportFailure
from tools.ontology_composition import composition_cardinality
from tools.ontology_order import ordered_cardinality
from tools.ontology_temporal import CARDINALITIES, temporal_cardinality
from tools.ontology_topology import context_schema_id, topology_cardinality


PROPERTY_TYPES = ("string", "boolean", "int64", "decimal")


def canonical_uuid(value):
    try:
        return isinstance(value, str) and str(UUID(value)) == value
    except ValueError:
        return False


def property_types(link):
    props = link.get("properties", [])
    if props == []:
        return {}
    if (not isinstance(props, list) or len(props) > 16 or link.get("storageBinding") != {"mode": "managed"}
            or link.get("cardinality") not in CARDINALITIES or link.get("onDelete") != "restrict"):
        raise ImportFailure("关系属性仅支持明确基数、限制删除的托管关系，最多 16 项")
    # Attribute-bearing links must satisfy the same feature rules as bare links.
    composition_cardinality(link)
    ordered_cardinality(link)
    temporal_cardinality(link)
    topology_cardinality(link)
    result, names = {}, set()
    for prop in props:
        if not isinstance(prop, dict) or set(prop) != {"id", "name", "dataType"}:
            raise ImportFailure("关系属性声明不完整或包含未知选项")
        key, name, kind = prop["id"], prop["name"], prop["dataType"]
        if (not canonical_uuid(key) or key in result or kind not in PROPERTY_TYPES
                or not isinstance(name, str) or not 1 <= len(name) <= 128 or name != name.strip()
                or unicodedata.normalize("NFC", name) != name or name.casefold() in names
                or any(unicodedata.category(c) == "Cc" for c in name)):
            raise ImportFailure("关系属性 ID、名称或类型不合法或有歧义")
        result[key] = kind
        names.add(name.casefold())
    return result


def check_scalar(value, kind):
    valid = False
    if kind == "boolean":
        valid = isinstance(value, bool)
    elif isinstance(value, str):
        if kind == "string":
            valid = len(value) <= 255
        elif kind == "decimal":
            valid = re.fullmatch(r"-?(?:0|[1-9][0-9]{0,25})(?:\.[0-9]{1,12})?", value)
        elif kind == "int64":
            valid = (re.fullmatch(r"0|-?[1-9][0-9]{0,18}", value)
                     and -(1 << 63) <= int(value) < 1 << 63)
    if not valid:
        raise ImportFailure("关系属性类型、格式或范围不合法")
    return value


def check_readable(fields, properties):
    if (not isinstance(fields, list) or len(fields) != len(properties)
            or not all(isinstance(k, str) for k in fields) or set(fields) != properties.keys()):
        raise ImportFailure("关系属性不可完整读取或声明已变化")


def check_property_access(client, link_id, properties, *, writing=None, ordered=False, temporal=False, context=None):
    path = "/api/data/links/" + quote(link_id, safe="") + "/write-capabilities"
    if context is not None:
        context_schema_id({"contextSchemaId": context})
        path += "?" + urlencode({"contextSchemaId": context})
    caps = client.request("GET", path)
    if (not isinstance(caps, dict) or caps.get("linkId") != link_id or caps.get("canQuery") is not True
            or caps.get("ordered") is not ordered or caps.get("temporal") is not temporal
            or context_schema_id(caps) != context):
        raise ImportFailure("无法核对关系及其属性读取权限")
    check_readable(caps.get("readableFields"), properties)
    if writing is not None:
        writable = caps.get("writableFields")
        if (caps.get("canCreate") is not True or not isinstance(writable, list)
                or not all(isinstance(key, str) and key in properties for key in writable)
                or len(set(writable)) != len(writable) or not writing.issubset(writable)):
            raise ImportFailure("无权建立关系或写入所选关系属性，未提交事务")


class StaticEdges:
    """Endpoint uniqueness and cardinality for non-temporal statements."""

    def __init__(self):
        self.seen = set()

    def add(self, link, cardinality, source, target):
        keys = [(link, source, target)]
        if cardinality in ("1:1", "N:1"):
            keys.append((link, source, None))
        if cardinality in ("1:1", "1:N"):
            keys.append((link, None, target))
        if self.seen.intersection(keys):
            raise ImportFailure("关系端点重复或违反基数约束")
        self.seen.update(keys)
