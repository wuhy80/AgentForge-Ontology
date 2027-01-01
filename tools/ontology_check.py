"""Check the exported N-Triples profile and resolve its visible class hierarchy."""
import argparse
import json
from pathlib import Path
import sys
from urllib.parse import quote, unquote

from rdflib import Graph, Literal, URIRef
from rdflib.exceptions import ParserError
from rdflib.namespace import OWL, RDF, RDFS, XSD

from tools.knowledge_base.client import ImportFailure
from tools.ontology_composition import composition_cardinality, composition_depths
from tools.ontology_export import TYPES, namespace
from tools.ontology_order import ordered_cardinality
from tools.ontology_properties import PROPERTY_TYPES, property_types
from tools.ontology_temporal import CARDINALITIES, temporal_cardinality
from tools.ontology_topology import topology_cardinality


MAX_GRAPH_BYTES = 8 * 1024 * 1024
MAX_GRAPH_TRIPLES = 100_000
MAX_DEFINITIONS = 1000


def read_graph(path):
    with path.open("rb") as source:
        content = source.read(MAX_GRAPH_BYTES + 1)
    return parse_graph(content)


def parse_graph(content):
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
    plain_card = annotation("cardinality")
    ordered, ordered_card = annotation("ordered"), annotation("orderedCardinality")
    topology, topology_card = annotation("topology"), annotation("topologyCardinality")
    composition, composition_card = annotation("composition"), annotation("compositionCardinality")
    required_owner, cascade = annotation("requiredOwner"), annotation("cascadeDeleteParts")
    prop, count, prop_card, index = (annotation(k) for k in ("linkProperty", "propertyCount", "propertyCardinality", "propertyIndex"))
    topology_terms = {topology, topology_card}
    ordered_terms = {ordered, ordered_card}
    composition_terms = {composition, composition_card, required_owner, cascade}
    temporal_terms = {temporal, cardinality}
    property_terms = {prop, count, prop_card}
    features = (topology_terms, composition_terms, ordered_terms, temporal_terms)
    link_terms = {forward, reverse, context, plain_card}.union(property_terms, *features)
    abstract = annotation("abstract")
    annotations = {field_ref, enum_ref, option_ref, code, index, abstract} | link_terms
    types = {
        OWL.Ontology: ("", set()),
        OWL.Class: ("schema/", {RDFS.subClassOf, field_ref, abstract}),
        OWL.DatatypeProperty: ("field/", {RDFS.range, enum_ref, index}),
        OWL.ObjectProperty: ("link/", {RDFS.domain, RDFS.range} | link_terms),
        enum_type: ("enum/", {option_ref}),
        option_type: ("enum/", {code}),
        OWL.AnnotationProperty: ("vocab/", set()),
    }
    nodes = {}
    node_types = {kind: set() for kind in types}
    for subject, kind in graph.subject_objects(RDF.type):
        edge_field = kind == OWL.DatatypeProperty and str(subject).startswith(base + "linkProperty/")
        if (not isinstance(subject, URIRef) or kind not in types or subject in nodes
                or not (edge_field or str(subject).startswith(base + types[kind][0]))):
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
    abstract_classes = set(graph.subjects(abstract))
    if bool(abstract_classes) != (abstract in node_types[OWL.AnnotationProperty]):
        raise ImportFailure("抽象标记须同时声明注解属性和所属模型")
    for node in abstract_classes:
        if literal(node, abstract, required=True) != "true":
            raise ImportFailure("抽象标记须为纯文本 true")
    concrete_classes = classes - abstract_classes
    edge_fields = {node for node in fields if str(node).startswith(base + "linkProperty/")}
    fields = fields - edge_fields
    enums, options = node_types[enum_type], node_types[option_type]
    for kind in literal_types:
        for node in node_types[kind]:
            literal(node, RDFS.label, required=True)
            literal(node, RDFS.comment)

    field_types = {XSD[datatype] for datatype in TYPES.values()}
    for node in fields:
        if (node, index, None) in graph:
            raise ImportFailure("模型字段不能声明关系属性序号")
        datatype, = references(node, RDFS.range, field_types, required=True)
        if references(node, enum_ref, enums) and datatype != XSD.string:
            raise ImportFailure("绑定枚举的属性须使用字符串范围")
    used_edge_fields = set()
    edge_types = {XSD[TYPES[key]]: key for key in PROPERTY_TYPES}
    has_topology = False
    has_ordered = False
    has_temporal = False
    has_plain_card = False
    compositions = []
    for node in sorted(node_types[OWL.ObjectProperty]):
        source, = references(node, RDFS.domain, classes, required=True)
        target, = references(node, RDFS.range, classes, required=True)
        contexts = references(node, context, concrete_classes)
        if contexts and context not in node_types[OWL.AnnotationProperty]:
            raise ImportFailure("上下文缺少注解属性声明")
        forward_name = literal(node, forward, required=True)
        reverse_name = literal(node, reverse, required=True)
        predicates = set(graph.predicates(node))
        active_features = [terms for terms in features if predicates & terms]
        if plain_card in predicates:
            if (contexts or active_features or predicates & property_terms
                    or plain_card not in node_types[OWL.AnnotationProperty]
                    or literal(node, plain_card, True) not in CARDINALITIES):
                raise ImportFailure("普通关系基数声明无效或与其他关系注解混用")
            has_plain_card = True
        if len(active_features) > 1:
            raise ImportFailure("拓扑、组合归属、有序成员和时间关系不能混用")
        # Legacy context-only annotations are still displayable.
        if contexts and topology_terms not in active_features and (active_features or predicates & property_terms):
            raise ImportFailure("上下文只能与树或 DAG 拓扑一起使用")
        relation = dict(sourceSchemaId=str(source), targetSchemaId=str(target),
                        forwardName=forward_name, reverseName=reverse_name,
                        onDelete="restrict", storageBinding={"mode": "managed"})
        feature_card = None
        if predicates & ordered_terms:
            has_ordered = True
            if not ordered_terms <= node_types[OWL.AnnotationProperty] or literal(node, ordered, True) != "true":
                raise ImportFailure("有序成员注解不完整或标记无效")
            relation.update(ordered=True, cardinality=literal(node, ordered_card, True))
            feature_card = ordered_cardinality(relation)
        if predicates & composition_terms:
            if not composition_terms <= node_types[OWL.AnnotationProperty]:
                raise ImportFailure("组合归属注解声明不完整")
            owner, delete = literal(node, required_owner, True), literal(node, cascade, True)
            if (literal(node, composition, True) != "true" or owner not in ("true", "false")
                    or delete not in ("true", "false")):
                raise ImportFailure("组合归属标记须为 true，强制归属和级联删除须显式为 true 或 false")
            relation.update(composition=True, cardinality=literal(node, composition_card, True),
                            requiredOwner=owner == "true", cascadeDeleteParts=delete == "true")
            feature_card = composition_cardinality(relation)
            compositions.append(relation)
        if predicates & topology_terms:
            has_topology = True
            if not topology_terms <= node_types[OWL.AnnotationProperty]:
                raise ImportFailure("拓扑注解声明不完整")
            relation.update(topology=literal(node, topology, True), cardinality=literal(node, topology_card, True))
            if contexts:
                suffix = str(contexts[0]).removeprefix(base + "schema/")
                context_id = unquote(suffix)
                if quote(context_id, safe="") != suffix:
                    raise ImportFailure("上下文模型 IRI 的编码不符合导出格式")
                relation["contextSchemaId"] = context_id
            feature_card = topology_cardinality(relation)
        if predicates & temporal_terms:
            has_temporal = True
            if not temporal_terms <= node_types[OWL.AnnotationProperty] or literal(node, temporal, True) != "true":
                raise ImportFailure("时间关系标记、基数或注解声明不合法")
            relation.update(temporal=True, cardinality=literal(node, cardinality, True))
            feature_card = temporal_cardinality(relation)
        owned = references(node, prop, edge_fields, multiple=True)
        if predicates & property_terms:
            if (not 1 <= len(owned) <= 16 or literal(node, count, True) != str(len(owned))
                    or not (property_terms | {index}) <= node_types[OWL.AnnotationProperty]):
                raise ImportFailure("关系属性数量或注解不合法")
            property_card = literal(node, prop_card, True)
            if feature_card is not None and property_card != feature_card:
                raise ImportFailure("关系属性基数与关系特性基数不一致")
            prefix = base + "linkProperty/" + str(node).removeprefix(base + "link/") + "/"
            declared = {}
            for field in owned:
                position = literal(field, index, True)
                datatype, = references(field, RDFS.range, edge_types.keys(), required=True)
                if (not str(field).startswith(prefix) or field in used_edge_fields or position in declared
                        or (field, enum_ref, None) in graph or (field, RDFS.comment, None) in graph):
                    raise ImportFailure("关系属性归属或声明有歧义")
                declared[position] = dict(id=str(field).removeprefix(prefix), name=literal(field, RDFS.label, True),
                                          dataType=edge_types[datatype])
                used_edge_fields.add(field)
            if set(declared) != set(map(str, range(len(owned)))):
                raise ImportFailure("关系属性序号不连续")
            property_types(dict(relation, properties=list(declared.values()), cardinality=property_card))
    if not has_plain_card and plain_card in node_types[OWL.AnnotationProperty]:
        raise ImportFailure("普通关系基数注解缺少所属 Link")
    if not has_temporal and temporal_terms & node_types[OWL.AnnotationProperty]:
        raise ImportFailure("时间关系注解缺少所属 Link")
    if not used_edge_fields and (property_terms | {index}) & node_types[OWL.AnnotationProperty]:
        raise ImportFailure("关系属性注解缺少所属 Link")
    if not has_ordered and ordered_terms & node_types[OWL.AnnotationProperty]:
        raise ImportFailure("有序成员注解缺少所属 Link")
    if not has_topology and topology_terms & node_types[OWL.AnnotationProperty]:
        raise ImportFailure("拓扑注解缺少所属 Link")
    if not compositions and composition_terms & node_types[OWL.AnnotationProperty]:
        raise ImportFailure("组合归属注解缺少所属 Link")
    depths_by_owner = composition_depths(compositions)
    if edge_fields != used_edge_fields:
        raise ImportFailure("关系属性缺少所属 Link")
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
               "ancestorCount": depths[node], "fieldCount": field_counts[node],
               **({"abstract": True} if node in abstract_classes else {})} for node in sorted(classes)]
    result = {"namespace": base, "triples": len(graph), "schemas": report, "fields": len(fields),
              "enums": len(enums), "links": len(node_types[OWL.ObjectProperty]), "linkProperties": len(edge_fields)}
    if compositions:
        result["compositionDepths"] = depths_by_owner
    return result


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
