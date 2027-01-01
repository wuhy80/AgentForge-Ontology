"""Export authorized current ontology definitions as UTF-8 N-Triples."""
import argparse
import getpass
import json
from pathlib import Path
import re
import sys
from urllib.parse import quote, urlencode, urlsplit

from tools.knowledge_base.client import Client, ImportFailure
from tools.ontology_composition import composition_depths, composition_terms
from tools.ontology_order import ordered_cardinality
from tools.ontology_properties import check_property_access, property_types
from tools.ontology_temporal import CARDINALITIES, temporal_cardinality
from tools.ontology_topology import context_schema_id, topology_cardinality


RDF = "http://www.w3.org/1999/02/22-rdf-syntax-ns#"
RDFS = "http://www.w3.org/2000/01/rdf-schema#"
OWL = "http://www.w3.org/2002/07/owl#"
XSD = "http://www.w3.org/2001/XMLSchema#"
TYPES = {"string": "string", "text": "string", "longtext": "string", "uuid": "string",
         "int64": "long", "decimal": "decimal", "boolean": "boolean", "timestamp": "dateTime"}


def namespace(value):
    uri = urlsplit(value)
    if (uri.scheme != "https" or not uri.hostname or uri.username or uri.password or uri.query or uri.fragment
            or re.fullmatch(r"https://[A-Za-z0-9.-]+(?::[0-9]+)?(?:/[A-Za-z0-9._~/-]*)?", value) is None
            or not value.endswith("/") or any(part in {".", ".."} for part in uri.path.split("/"))):
        raise ImportFailure("IRI 命名空间须为以斜杠结尾的 HTTPS 地址")
    port = uri.port
    if port == 0:
        raise ImportFailure("IRI 命名空间端口不合法")
    return value


def catalog(client, tenant, category):
    results = {}
    for kind in ("schema", "enum", "link"):
        after = ""
        while True:
            query = urlencode({"view": "current", "categoryId": category, "kind": kind, "limit": 50, "after": after})
            page = client.request("GET", "/api/metadata/definitions?" + query)
            entries = page["data"]
            if len(entries) > 50:
                raise ImportFailure("定义目录页超过预算")
            for record in entries:
                definition = record["definition"]
                if (definition["tenantId"] != tenant or definition["categoryId"] != category
                        or definition["kind"] != kind or definition["id"] <= after or definition["id"] in results
                        or not record["etag"]):
                    raise ImportFailure("定义目录返回了重复或超出范围的定义")
                if record["status"] not in {"active", "disabled"}:
                    raise ImportFailure("定义目录返回了未知状态")
                after = definition["id"]
                results[after] = record
                if len(results) > 1000:
                    raise ImportFailure("导出最多核对 1,000 项定义，请缩小分类范围")
            if not page["hasMore"]:
                break
            if not entries or page["nextCursor"] != after:
                raise ImportFailure("定义目录续页未推进")
    return results


def export_graph(records, base, client=None):
    def schema_fields(schema):
        fields = schema["properties"]
        if fields is None and schema.get("abstract") is True:
            return []
        if not isinstance(fields, list):
            raise ImportFailure("模型字段列表无效")
        return fields

    triples = set()
    compositions = []
    byte_count = 0
    af = base + "vocab/"
    definitions = {key: record["definition"] for key, record in records.items() if record["status"] == "active"}
    schemas = {key for key, value in definitions.items() if value["kind"] == "schema"}
    enums = {key for key, value in definitions.items() if value["kind"] == "enum"}
    declared_fields = {
        (key, field["id"]): field
        for key in schemas for field in schema_fields(definitions[key]["schema"])
        if not field.get("inheritedFrom") and not field.get("deprecated") and not field.get("fileKind")
    }

    def add(triple):
        nonlocal byte_count
        if triple in triples:
            return
        byte_count += len(triple.encode("utf-8")) + 1
        if byte_count > 8 * 1024 * 1024:
            raise ImportFailure("导出结果超过 8 MiB，请缩小分类范围")
        triples.add(triple)

    def link(subject, predicate, target):
        add(f"<{subject}> <{predicate}> <{target}> .")

    def literal(subject, predicate, value):
        if not isinstance(value, str):
            raise ImportFailure("模型中的 RDF 文本值无效")
        text = json.dumps(value, ensure_ascii=False).replace("\x7f", "\\u007F")
        add(f"<{subject}> <{predicate}> {text} .")

    def entity(kind, identity):
        return base + kind + "/" + quote(identity, safe="")

    def describe(subject, item, owl_type):
        link(subject, RDF + "type", owl_type)
        literal(subject, RDFS + "label", item["name"])
        if item.get("description"):
            literal(subject, RDFS + "comment", item["description"])

    link(base, RDF + "type", OWL + "Ontology")
    for name in ("field", "enum", "code", "value", "forwardLabel", "reverseLabel", "context"):
        link(af + name, RDF + "type", OWL + "AnnotationProperty")
    for key, definition in definitions.items():
        kind = definition["kind"]
        subject = entity(kind, key)
        if kind == "schema":
            describe(subject, definition, OWL + "Class")
            schema = definition["schema"]
            if not isinstance(schema.get("abstract", False), bool):
                raise ImportFailure("模型抽象标记须为布尔值")
            if schema.get("abstract"):
                link(af + "abstract", RDF + "type", OWL + "AnnotationProperty")
                literal(subject, af + "abstract", "true")
            parent = (schema.get("baseSchemaRef") or {}).get("id")
            if parent in schemas:
                link(subject, RDFS + "subClassOf", entity("schema", parent))
            for field in schema_fields(schema):
                if field.get("deprecated") or field.get("fileKind"):
                    continue
                declared = field.get("inheritedFrom") or key
                declaration = declared_fields.get((declared, field["id"]))
                if declaration is None:
                    continue
                property_iri = entity("field", declared) + "/" + quote(field["id"], safe="")
                describe(property_iri, declaration, OWL + "DatatypeProperty")
                if declaration["dataType"] not in TYPES:
                    raise ImportFailure("属性类型没有对应 RDF 数据类型")
                link(property_iri, RDFS + "range", XSD + TYPES[declaration["dataType"]])
                link(subject, af + "field", property_iri)
                if declaration.get("enumId") in enums:
                    link(property_iri, af + "enum", entity("enum", declaration["enumId"]))
        elif kind == "enum":
            describe(subject, definition, af + "Enum")
            for option in definition["enum"]["values"]:
                if option.get("deprecated"):
                    continue
                choice = subject + "/value/" + quote(option["code"], safe="")
                link(choice, RDF + "type", af + "EnumValue")
                literal(choice, RDFS + "label", option["label"])
                literal(choice, af + "code", option["code"])
                link(subject, af + "value", choice)
        else:
            relation = definition["link"]
            source, target = relation["sourceSchemaId"], relation["targetSchemaId"]
            if source not in schemas or target not in schemas:
                continue
            context = context_schema_id(relation)
            if context is not None:
                if context not in definitions:
                    continue
                model = definitions[context]
                schema = model.get("schema")
                if (context not in schemas or not isinstance(schema, dict)
                        or model.get("categoryId") != definition.get("categoryId")
                        or model.get("tenantId") != definition.get("tenantId")
                        or schema.get("abstract", False) is not False
                        or schema.get("mode", "schema_2_db") != "schema_2_db"
                        or schema.get("storageBinding") is not None):
                    raise ImportFailure("上下文须引用同一租户和分类内可见的具体托管模型")
            topology_card = topology_cardinality(relation)
            composition = composition_terms(relation)
            ordered_card = ordered_cardinality(relation)
            temporal_card = temporal_cardinality(relation)
            if relation.get("onDelete", "restrict") != "restrict":
                raise ImportFailure("定义图不支持非 restrict 删除策略")
            describe(subject, definition, OWL + "ObjectProperty")
            link(subject, RDFS + "domain", entity("schema", source))
            link(subject, RDFS + "range", entity("schema", target))
            if context:
                link(subject, af + "context", entity("schema", context))
            literal(subject, af + "forwardLabel", relation["forwardName"])
            literal(subject, af + "reverseLabel", relation["reverseName"])
            if ordered_card is not None:
                for term, value in (("ordered", "true"), ("orderedCardinality", ordered_card)):
                    link(af + term, RDF + "type", OWL + "AnnotationProperty")
                    literal(subject, af + term, value)
            if composition:
                compositions.append(relation)
                for term, value in composition.items():
                    link(af + term, RDF + "type", OWL + "AnnotationProperty")
                    literal(subject, af + term, value)
            if topology_card is not None:
                for term in ("topology", "topologyCardinality"):
                    link(af + term, RDF + "type", OWL + "AnnotationProperty")
                literal(subject, af + "topology", relation["topology"])
                literal(subject, af + "topologyCardinality", topology_card)
            properties = property_types(relation)
            if ("cardinality" in relation and not any((context, ordered_card, composition,
                                                       topology_card, temporal_card, properties))):
                if relation["cardinality"] not in CARDINALITIES:
                    raise ImportFailure("普通关系基数不合法")
                link(af + "cardinality", RDF + "type", OWL + "AnnotationProperty")
                literal(subject, af + "cardinality", relation["cardinality"])
            if properties:
                if client is not None:
                    check_property_access(client, key, properties, ordered=ordered_card is not None,
                                          temporal=temporal_card is not None, context=context)
                for term in ("linkProperty", "propertyCount", "propertyCardinality", "propertyIndex"):
                    link(af + term, RDF + "type", OWL + "AnnotationProperty")
                literal(subject, af + "propertyCount", str(len(properties)))
                literal(subject, af + "propertyCardinality", relation["cardinality"])
                for index, prop in enumerate(relation["properties"]):
                    node = entity("linkProperty", key) + "/" + prop["id"]
                    link(subject, af + "linkProperty", node)
                    describe(node, prop, OWL + "DatatypeProperty")
                    link(node, RDFS + "range", XSD + TYPES[prop["dataType"]])
                    literal(node, af + "propertyIndex", str(index))
            if temporal_card is not None:
                for term, value in (("temporal", "true"), ("temporalCardinality", temporal_card)):
                    link(af + term, RDF + "type", OWL + "AnnotationProperty")
                    literal(subject, af + term, value)
    composition_depths(compositions)
    return ("\n".join(sorted(triples)) + "\n").encode("utf-8")


def main():
    parser = argparse.ArgumentParser(description="导出当前分类中已授权的 RDF/OWL 定义")
    for argument in ("url", "tenant", "username", "category", "iri-base"):
        parser.add_argument("--" + argument, required=True)
    parser.add_argument("--output", type=Path, help="新建 UTF-8 文件，省略时输出到标准输出")
    args = parser.parse_args()
    client = None
    try:
        base = namespace(args.iri_base)
        client = Client(args.url)
        session = client.login(args.tenant, args.username, getpass.getpass("密码："))
        if session["user"]["tenantId"] != args.tenant:
            raise ImportFailure("实际登录租户与请求不一致")
        records = catalog(client, args.tenant, args.category)
        result = export_graph(records, base, client)
        if records != catalog(client, args.tenant, args.category) or result != export_graph(records, base, client):
            raise ImportFailure("导出期间授权目录或定义发生变化，请重试")
        if args.output:
            with args.output.open("xb") as output:
                output.write(result)
        else:
            sys.stdout.buffer.write(result)
    except (ImportFailure, ValueError, TypeError, KeyError, OSError) as error:
        message = str(error) if isinstance(error, ImportFailure) else f"无法完成本体导出（{type(error).__name__}）"
        print(message, file=sys.stderr)
        return 1
    finally:
        if client is not None:
            try:
                client.logout()
            except ImportFailure:
                pass
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
