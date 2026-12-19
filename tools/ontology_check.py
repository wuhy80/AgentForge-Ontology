"""Check the exported N-Triples profile and resolve its visible class hierarchy."""
import argparse
import json
from pathlib import Path
import sys

from rdflib import Graph, Literal, URIRef
from rdflib.exceptions import ParserError
from rdflib.namespace import OWL, RDF, RDFS, XSD

from tools.knowledge_base.client import ImportFailure
from tools.ontology_export import TYPES, namespace
from tools.ontology_temporal import CARDINALITIES


MAX_GRAPH_BYTES = 8 * 1024 * 1024
MAX_GRAPH_TRIPLES = 100_000
MAX_DEFINITIONS = 1000


def read_graph(path):
    with path.open("rb") as source:
        content = source.read(MAX_GRAPH_BYTES + 1)
    if len(content) > MAX_GRAPH_BYTES:
        raise ImportFailure("N-Triples 文件超过 8 MiB")
    graph = Graph().parse(data=content, format="nt")
    if len(graph) > MAX_GRAPH_TRIPLES:
        raise ImportFailure("N-Triples 图超过 100,000 条不同语句")
    return graph


def check_graph(graph):
    roots = list(graph.subjects(RDF.type, OWL.Ontology, unique=True))
    if len(roots) != 1 or not isinstance(roots[0], URIRef):
        raise ImportFailure("图须声明一个有命名空间的 owl:Ontology")
    root = roots[0]
    base = namespace(str(root))

    def annotation(name):
        return URIRef(base + "vocab/" + name)

    field_ref, enum_ref, option_ref = (annotation(name) for name in ("field", "enum", "value"))
    code, forward, reverse, context = (annotation(name) for name in ("code", "forwardLabel", "reverseLabel", "context"))
    enum_type, option_type = annotation("Enum"), annotation("EnumValue")
    temporal, cardinality = annotation("temporal"), annotation("temporalCardinality")
    annotations = {field_ref, enum_ref, option_ref, code, forward, reverse, context, temporal, cardinality}
    types = {
        OWL.Ontology: ("", set()),
        OWL.Class: ("schema/", {RDFS.subClassOf, field_ref}),
        OWL.DatatypeProperty: ("field/", {RDFS.range, enum_ref}),
        OWL.ObjectProperty: ("link/", {RDFS.domain, RDFS.range, forward, reverse, context, temporal, cardinality}),
        enum_type: ("enum/", {option_ref}),
        option_type: ("enum/", {code}),
        OWL.AnnotationProperty: ("vocab/", set()),
    }
    nodes = {}
    node_types = {kind: set() for kind in types}
    for subject, kind in graph.subject_objects(RDF.type):
        if (not isinstance(subject, URIRef) or kind not in types or subject in nodes
                or not str(subject).startswith(base + types[kind][0])):
            raise ImportFailure("RDF 资源的类型或命名空间超出导出格式")
        if kind == OWL.AnnotationProperty and subject not in annotations:
            raise ImportFailure("图包含未声明格式的注解")
        nodes[subject] = kind
        node_types[kind].add(subject)
    if sum(len(node_types[kind]) for kind in (OWL.Class, OWL.ObjectProperty, enum_type)) > MAX_DEFINITIONS:
        raise ImportFailure("图超过 1,000 项定义")
    literal_types = set(types) - {OWL.Ontology, OWL.AnnotationProperty}
    for subject, predicate, _ in graph:
        kind = nodes.get(subject)
        if kind is None or (predicate != RDF.type and predicate not in types[kind][1]
                            and not (kind in literal_types and predicate in {RDFS.label, RDFS.comment})):
            raise ImportFailure("图包含导出格式之外的 RDF 语句")

    def values(node, predicate, *, required=False, multiple=False):
        items = list(graph.objects(node, predicate))
        if (required and not items) or (not multiple and len(items) > 1):
            raise ImportFailure(f"{predicate} 的值数量不符合导出格式")
        return items

    def literal(node, predicate, required=False):
        items = values(node, predicate, required=required)
        if not items:
            return ""
        item = items[0]
        if not isinstance(item, Literal) or item.language or item.datatype or (required and not str(item)):
            raise ImportFailure(f"{predicate} 须使用纯文本标签")
        return str(item)

    def references(node, predicate, allowed, *, required=False, multiple=False):
        items = values(node, predicate, required=required, multiple=multiple)
        if not set(items) <= allowed:
            raise ImportFailure(f"{predicate} 引用缺失或类型不一致")
        return items

    classes, fields = node_types[OWL.Class], node_types[OWL.DatatypeProperty]
    enums, options = node_types[enum_type], node_types[option_type]
    for kind in literal_types:
        for node in node_types[kind]:
            literal(node, RDFS.label, required=True)
            literal(node, RDFS.comment)

    field_types = {XSD[datatype] for datatype in TYPES.values()}
    for node in fields:
        datatype, = references(node, RDFS.range, field_types, required=True)
        if references(node, enum_ref, enums) and datatype != XSD.string:
            raise ImportFailure("绑定枚举的属性须使用字符串范围")
    for node in node_types[OWL.ObjectProperty]:
        references(node, RDFS.domain, classes, required=True)
        references(node, RDFS.range, classes, required=True)
        references(node, context, classes)
        if (node, temporal, None) in graph or (node, cardinality, None) in graph:
            if (literal(node, temporal, required=True) != "true"
                    or literal(node, cardinality, required=True) not in CARDINALITIES
                    or not {temporal, cardinality} <= node_types[OWL.AnnotationProperty]
                    or (node, context, None) in graph):
                raise ImportFailure("时间关系标记、基数或注解声明不合法，不能带上下文")
        literal(node, forward, required=True)
        literal(node, reverse, required=True)
    seen_options = set()
    for node in sorted(enums):
        owned = references(node, option_ref, options, multiple=True)
        codes = {literal(item, code, required=True) for item in owned}
        if set(owned) & seen_options or len(codes) != len(owned):
            raise ImportFailure("枚举选项被重复归属或编码重复")
        seen_options.update(owned)
    if seen_options != options:
        raise ImportFailure("枚举选项缺少所属枚举")

    parents, field_counts, used_fields = {}, {}, set()
    for node in classes:
        parents[node] = next(iter(references(node, RDFS.subClassOf, classes)), None)
        referenced = references(node, field_ref, fields, multiple=True)
        field_counts[node] = len(referenced)
        used_fields.update(referenced)
    if fields != used_fields:
        raise ImportFailure("图包含未关联到类的属性")
    depths = {}
    for node in classes:
        path, seen = [], set()
        current = node
        while current is not None and current not in depths:
            if current in seen:
                raise ImportFailure("本体类的继承形成循环")
            seen.add(current)
            path.append(current)
            current = parents[current]
        depth = depths.get(current, -1)
        for ancestor in reversed(path):
            depth += 1
            depths[ancestor] = depth
    report = [{"iri": str(node), "parent": str(parents[node]) if parents[node] else None,
               "ancestorCount": depths[node], "fieldCount": field_counts[node]} for node in sorted(classes)]
    return {"namespace": base, "triples": len(graph), "schemas": report, "fields": len(fields),
            "enums": len(enums), "links": len(node_types[OWL.ObjectProperty])}


def main():
    parser = argparse.ArgumentParser(description="核对本地 N-Triples 的导出格式、引用与继承")
    parser.add_argument("file", type=Path)
    args = parser.parse_args()
    try:
        report = check_graph(read_graph(args.file))
        print(json.dumps(report, ensure_ascii=True, indent=2))
    except (ImportFailure, OSError, ValueError, ParserError) as error:
        message = str(error) if isinstance(error, ImportFailure) else f"无法读取 RDF 文件（{type(error).__name__}）"
        print(message, file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
