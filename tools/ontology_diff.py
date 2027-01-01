"""Compare two local AgentForge definition exports without resolving remote IRIs."""
import argparse
import json
from pathlib import Path
import sys

from rdflib import URIRef
from rdflib.exceptions import ParserError
from rdflib.namespace import OWL, RDF, RDFS, XSD

from tools.knowledge_base.client import ImportFailure
from tools.ontology_check import check_graph, read_graph
from tools.ontology_import import name


def definitions(graph):
    """Project only exported semantics. Never synthesize import defaults."""
    report = check_graph(graph)
    base = report["namespace"]

    def vocab(term):
        return URIRef(base + "vocab/" + term)

    def title(node):
        return name(str(graph.value(node, RDFS.label)))

    def describe(node):
        return {"name": title(node), "description": str(graph.value(node, RDFS.comment) or "")}

    def properties(nodes, ordered=False):
        result = {}
        for node in nodes:
            field = describe(node)
            key = field["name"].casefold()
            if key in result:
                raise ImportFailure("同一模型或关系内的属性名称重复")
            field["range"] = str(graph.value(node, RDFS.range)).removeprefix(str(XSD))
            if ordered:
                field["index"] = int(graph.value(node, vocab("propertyIndex")))
            enum = graph.value(node, vocab("enum"))
            if enum is not None:
                field["enum"] = title(enum)
            result[key] = field
        return result

    entries = {}

    def add(node, kind, **body):
        item = describe(node)
        key = item["name"].casefold()
        if key in entries:
            raise ImportFailure("定义名称重复，无法按名称唯一匹配")
        entries[key] = dict(item, kind=kind, **body)

    for node in graph.subjects(RDF.type, vocab("Enum")):
        options = {}
        for option in graph.objects(node, vocab("value")):
            code = str(graph.value(option, vocab("code")))
            options[code] = describe(option)
        add(node, "enum", options=options)

    # Project declarations once, not once per descendant. Verify that the
    # visible class hierarchy really accounts for every shared field.
    declared = set()
    for schema in sorted(report["schemas"], key=lambda item: item["ancestorCount"]):
        node = URIRef(schema["iri"])
        parent = graph.value(node, RDFS.subClassOf)
        fields = set(graph.objects(node, vocab("field")))
        inherited = set(graph.objects(parent, vocab("field"))) if parent is not None else set()
        own = fields - inherited
        if not inherited <= fields or own & declared:
            raise ImportFailure("继承字段缺失或字段声明归属不唯一")
        if len({title(field).casefold() for field in fields}) != len(fields):
            raise ImportFailure("模型内的有效属性名称重复")
        declared.update(own)
        add(node, "schema", parent=title(parent) if parent is not None else None,
            fields=properties(own), **({"abstract": True} if schema.get("abstract") else {}))

    for node in graph.subjects(RDF.type, OWL.ObjectProperty):
        link = {"source": title(graph.value(node, RDFS.domain)),
                "target": title(graph.value(node, RDFS.range)),
                "properties": properties(graph.objects(node, vocab("linkProperty")), ordered=True)}
        context = graph.value(node, vocab("context"))
        if context is not None:
            link["context"] = title(context)
        for term in ("forwardLabel", "reverseLabel", "cardinality", "topology", "topologyCardinality",
                     "temporal", "temporalCardinality", "ordered", "orderedCardinality",
                     "composition", "compositionCardinality", "requiredOwner",
                     "cascadeDeleteParts", "propertyCardinality"):
            value = graph.value(node, vocab(term))
            if value is not None:
                link[term] = str(value)
        add(node, "link", **link)
    return entries


def changes(source, target, path=()):
    for key in sorted(source.keys() | target.keys()):
        left, right = source.get(key), target.get(key)
        if isinstance(left, dict) and isinstance(right, dict):
            yield from changes(left, right, (*path, key))
        elif left != right:
            yield {"path": [*path, key], "source": left, "target": right}


def compare(source, target):
    report = {"sourceOnly": [], "targetOnly": [], "conflicts": [], "changed": [], "unchanged": 0}
    for key in sorted(source.keys() | target.keys()):
        left, right = source.get(key), target.get(key)
        if left is None or right is None:
            item = left or right
            report["sourceOnly" if left else "targetOnly"].append({"name": item["name"], "kind": item["kind"]})
        elif left["kind"] != right["kind"]:
            report["conflicts"].append({"name": left["name"], "sourceKind": left["kind"],
                                        "targetKind": right["kind"]})
        elif left != right:
            report["changed"].append({"name": left["name"], "kind": left["kind"],
                                      "changes": list(changes(left, right))})
        else:
            report["unchanged"] += 1
    return report


def main(argv=None):
    parser = argparse.ArgumentParser(description="按业务名称比较两个分类导出的本地 N-Triples 定义图")
    parser.add_argument("source", type=Path, help="来源定义图")
    parser.add_argument("target", type=Path, help="目标定义图")
    parser.add_argument("--fail-on-change", action="store_true", help="有差异时返回退出码 3")
    parser.add_argument("--plan", action="store_true", help="附加只读增量迁移预览，按依赖排序并标记冲突")
    args = parser.parse_args(argv)
    catalogs = []
    for side, path in (("来源", args.source), ("目标", args.target)):
        try:
            catalogs.append(definitions(read_graph(path)))
        except (ImportFailure, OSError, ValueError, ParserError) as error:
            message = str(error) if isinstance(error, ImportFailure) else "无法读取 N-Triples 文件"
            print(f"{side}定义图无效：{message}", file=sys.stderr)
            return 1
    source, target = catalogs
    report = compare(source, target)
    if args.plan:
        from tools.ontology_plan import preview
        try:
            report["plan"] = preview(source, target)
        except ImportFailure as error:
            print(f"无法生成增量预览：{error}", file=sys.stderr)
            return 1
    print(json.dumps(report, ensure_ascii=True, sort_keys=True, indent=2))
    return 3 if args.fail_on_change and report["unchanged"] != len(source.keys() | target.keys()) else 0


if __name__ == "__main__":
    raise SystemExit(main())
