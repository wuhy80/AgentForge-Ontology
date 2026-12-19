"""Exact UTC intervals shared by the definition and closed fact graph tools."""
from collections import defaultdict
from datetime import datetime
from itertools import pairwise
import re

from tools.knowledge_base.client import ImportFailure


CARDINALITIES = ("1:1", "1:N", "N:1", "N:M")
UTC_MICROS = re.compile(r"[1-9][0-9]{3}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}\.[0-9]{6}Z")


def temporal_cardinality(link):
    if link.get("temporal", False) is False:
        return None
    if (link["temporal"] is not True or link.get("storageBinding") != {"mode": "managed"}
            or link.get("cardinality") not in CARDINALITIES
            or any(link.get(k) for k in ("composition", "topology", "ordered", "properties", "contextSchemaId"))):
        raise ImportFailure("时间关系只支持明确基数的普通托管 Link，不能组合属性、上下文、顺序、拓扑或组合归属")
    return link["cardinality"]


def validate_time(value):
    if not isinstance(value, str) or not UTC_MICROS.fullmatch(value):
        raise ImportFailure("有效时间须为六位小数的 UTC 时间")
    try:
        datetime.fromisoformat(value)
    except ValueError as error:
        raise ImportFailure("有效时间日期或时刻不合法") from error


class Intervals:
    """Check half-open intervals in bulk, scoped by Link and cardinality."""

    def __init__(self):
        self.groups = defaultdict(list)

    def add(self, link, cardinality, source, target, start, end):
        validate_time(start)
        if end is not None:
            validate_time(end)
            if start >= end:
                raise ImportFailure("生效时间须早于失效时间")
        if cardinality == "N:M":
            self.groups[link, source, target].append((start, end))
        if cardinality in ("1:1", "N:1"):
            self.groups[link, source, None].append((start, end))
        if cardinality in ("1:1", "1:N"):
            self.groups[link, None, target].append((start, end))

    def check(self):
        for group in self.groups.values():
            group.sort(key=lambda interval: interval[0])
            for (_, end), (start, _) in pairwise(group):
                if end is None or end > start:
                    raise ImportFailure("关系区间重叠或违反基数约束")
