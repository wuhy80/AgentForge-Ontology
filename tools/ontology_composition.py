"""Exchange rules for managed whole-part relationships."""
from collections import defaultdict, deque
from graphlib import CycleError, TopologicalSorter

from tools.knowledge_base.client import ImportFailure


def composition_cardinality(link):
    flags = ("composition", "requiredOwner", "cascadeDeleteParts")
    if not all(type(link.get(k, False)) is bool for k in flags):
        raise ImportFailure("组合归属及其开关须为布尔值")
    if not link.get("composition"):
        if link.get("requiredOwner") or link.get("cascadeDeleteParts"):
            raise ImportFailure("非组合关系不能设置强制归属或级联删除")
        return None
    if (link.get("cardinality") not in ("1:1", "1:N") or not link.get("sourceSchemaId")
            or not link.get("targetSchemaId") or link.get("onDelete") != "restrict"
            or link.get("storageBinding") != {"mode": "managed"} or link.get("properties", []) != []
            or any(link.get(k, False) is not False for k in ("ordered", "temporal"))
            or any(link.get(k, "") != "" for k in ("topology", "contextSchemaId"))):
        raise ImportFailure("组合归属交换仅支持无其他特性、限制删除的 1:1 或 1:N 托管关系")
    return link["cardinality"]


def composition_terms(link):
    cardinality = composition_cardinality(link)
    if not cardinality:
        return {}
    return {"composition": "true", "compositionCardinality": cardinality,
            "requiredOwner": "true" if link.get("requiredOwner") else "false",
            "cascadeDeleteParts": "true" if link.get("cascadeDeleteParts") else "false"}


def composition_depths(links):
    """Match CompositionRootsReachable, including optional paths into required cycles."""
    parts, required = defaultdict(list), set()
    for link in links:
        target = link["targetSchemaId"]
        parts[link["sourceSchemaId"]].append(target)
        if link.get("requiredOwner"):
            required.add(target)
    depths = {source: 0 for source in parts if source not in required}
    queue = deque(depths)
    while queue:
        source = queue.popleft()
        for target in parts.get(source, ()):
            if target not in depths:
                depths[target] = depths[source] + 1
                queue.append(target)
    if not required <= depths.keys():
        raise ImportFailure("强制归属的部件模型必须能从无需整体的根模型经组合关系到达")
    return depths


class Ownership:
    """All selected composition Links share one ownership forest."""

    def __init__(self):
        self.owned = set()
        self.graph = TopologicalSorter()

    def add(self, whole, part):
        if part in self.owned:
            raise ImportFailure("同一部件不能通过多条组合关系重复归属")
        self.owned.add(part)
        self.graph.add(part, whole)

    def check(self, required_parts):
        if any(node not in self.owned for node in required_parts):
            raise ImportFailure("强制归属的部件缺少整体，请同时选择所需模型和组合关系")
        try:
            self.graph.prepare()
        except CycleError as error:
            raise ImportFailure("组合归属不能形成有向环") from error
