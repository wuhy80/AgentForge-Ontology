"""Preserve member order within each (Link, source) scope."""
from collections import defaultdict

from tools.knowledge_base.client import ImportFailure
from tools.ontology_temporal import CARDINALITIES


MAX_MEMBERS = 1000


def ordered_cardinality(link):
    if link.get("ordered", False) is False:
        return None
    if (link.get("ordered") is not True or link.get("cardinality") not in CARDINALITIES
            or not link.get("sourceSchemaId") or not link.get("targetSchemaId")
            or link.get("storageBinding") != {"mode": "managed"} or link.get("onDelete") != "restrict"
            or any(link.get(k, False) is not False for k in
                   ("temporal", "composition", "requiredOwner", "cascadeDeleteParts"))
            or any(link.get(k, "") != "" for k in ("topology", "contextSchemaId"))
            or link.get("properties", []) != []):
        raise ImportFailure("有序成员交换仅支持无其他关系特性、限制删除的普通托管关系")
    return link["cardinality"]


class OrderScope:
    def __init__(self):
        self.etag = self.previous = self.expected = None
        self.count = 0

    def page(self, page):
        tag = page.get("etag")
        if (page.get("complete") is not True or not isinstance(tag, str) or not tag or tag.strip() != tag
                or self.etag is not None and self.etag != tag):
            raise ImportFailure("有序成员未完整可见或顺序范围在续页时发生变化")
        self.etag = tag

    def append(self, row):
        self.count += 1
        if (self.count > MAX_MEMBERS or row.get("previousEdgeId") != self.previous
                or self.count > 1 and row["id"] != self.expected
                or any(k in row and not row[k] for k in ("previousEdgeId", "nextEdgeId"))):
            raise ImportFailure("有序成员超过范围预算或前驱后继不一致")
        self.previous = row["id"]
        self.expected = row.get("nextEdgeId")
        return str(self.count)

    def finish(self):
        if self.expected is not None:
            raise ImportFailure("有序成员缺少后继")


class OrderedCreates:
    def __init__(self):
        self.groups = defaultdict(dict)

    def add(self, item, ordinal):
        if not ordinal.isascii() or not ordinal.isdecimal() or len(ordinal) > 4 or ordinal.startswith("0"):
            raise ImportFailure("有序成员序号必须是从 1 开始的整数")
        group = self.groups[item["linkId"], item["source"]["clientKey"]]
        number = int(ordinal)
        if number in group or number > MAX_MEMBERS:
            raise ImportFailure("有序成员序号重复或超出范围")
        group[number] = item

    def append_to(self, creates, offset):
        # Data appends in transaction request order. Sort by explicit ordinals,
        # independently of the source edge UUIDs and N-Triples line order.
        for key in sorted(self.groups):
            group = self.groups[key]
            for number in range(1, len(group)+1):
                if number not in group:
                    raise ImportFailure("同一来源的有序成员序号不连续")
                item = group[number]
                item["clientKey"] = f"edge-{offset+len(creates)}"
                creates.append(item)
