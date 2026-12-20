"""Managed tree and DAG exchange rules, optionally scoped by a context model."""
from collections import defaultdict
from graphlib import CycleError, TopologicalSorter

from tools.knowledge_base.client import ImportFailure
from tools.ontology_temporal import CARDINALITIES


def context_schema_id(link):
    if "contextSchemaId" not in link:
        return None
    context = link["contextSchemaId"]
    if (not isinstance(context, str) or not context or not context.isprintable()
            or any(char.isspace() for char in context)):
        raise ImportFailure("上下文模型 ID 须为非空字符串，不能包含空白或控制字符")
    return context


def topology_cardinality(link):
    topology = link.get("topology", "")
    context = context_schema_id(link)
    if topology == "":
        if context is not None:
            raise ImportFailure("上下文关系须声明树或 DAG 拓扑")
        return None
    cardinality = link.get("cardinality")
    if (topology not in ("tree", "dag") or cardinality not in CARDINALITIES
            or topology == "tree" and cardinality not in ("1:1", "1:N")
            or not link.get("sourceSchemaId") or link["sourceSchemaId"] != link.get("targetSchemaId")
            or link.get("storageBinding") != {"mode": "managed"} or link.get("onDelete") != "restrict"
            or link.get("properties", []) != []
            or any(link.get(k, False) is not False for k in
                   ("temporal", "ordered", "composition", "requiredOwner", "cascadeDeleteParts"))):
        raise ImportFailure("仅支持两端同模型、限制删除的托管树或 DAG，可带上下文，请核对基数、存储和其他特性")
    return cardinality


class TopologyGraphs:
    """Keep cycles local to each Link. Disconnected visible subgraphs are valid."""

    def __init__(self):
        self.graphs = defaultdict(TopologicalSorter)

    def add(self, link, source, target):
        self.graphs[link].add(target, source)

    def check(self):
        for graph in self.graphs.values():
            try:
                graph.prepare()
            except CycleError as error:
                raise ImportFailure("树或 DAG 中存在有向环") from error
