"""Managed, context-free tree and DAG exchange rules."""
from collections import defaultdict
from graphlib import CycleError, TopologicalSorter

from tools.knowledge_base.client import ImportFailure
from tools.ontology_temporal import CARDINALITIES


def topology_cardinality(link):
    topology = link.get("topology", "")
    if topology == "":
        return None
    cardinality = link.get("cardinality")
    if (topology not in ("tree", "dag") or cardinality not in CARDINALITIES
            or topology == "tree" and cardinality not in ("1:1", "1:N")
            or not link.get("sourceSchemaId") or link["sourceSchemaId"] != link.get("targetSchemaId")
            or link.get("storageBinding") != {"mode": "managed"} or link.get("onDelete") != "restrict"
            or link.get("contextSchemaId", "") != "" or link.get("properties", []) != []
            or any(link.get(k, False) is not False for k in
                   ("temporal", "ordered", "composition", "requiredOwner", "cascadeDeleteParts"))):
        raise ImportFailure("仅支持同一模型、限制删除、无上下文及其他特性的托管树或 DAG，请核对基数和存储")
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
