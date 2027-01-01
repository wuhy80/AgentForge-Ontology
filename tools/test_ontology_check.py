import importlib.util
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

from tools.knowledge_base.client import ImportFailure
from tools.ontology_export import export_graph
from tools.test_ontology_export import BASE, record


@unittest.skipUnless(importlib.util.find_spec("rdflib"), "install tools/ontology-requirements.txt")
class CheckTests(unittest.TestCase):
    def setUp(self):
        from rdflib import Graph

        field = {"id": "status", "name": "状态", "dataType": "string", "enumId": "states"}
        self.export = export_graph({
            "root": record("root", "schema", {"properties": [field]}),
            "child": record("child", "schema", {"properties": [{**field, "inheritedFrom": "root"}], "baseSchemaRef": {"id": "root"}}),
            "leaf": record("leaf", "schema", {"properties": [{**field, "inheritedFrom": "root"}], "baseSchemaRef": {"id": "child"}}),
            "states": record("states", "enum", {"values": [{"code": "valid", "label": "有效"}]}),
            "link": record("link", "link", {"sourceSchemaId": "child", "targetSchemaId": "leaf",
                                           "forwardName": "正向", "reverseName": "反向"}),
        }, BASE)
        self.graph = Graph().parse(data=self.export, format="nt")

    def test_cli_checks_its_export_and_computes_transitive_depth(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "definitions.nt"
            path.write_bytes(self.export)
            result = subprocess.run([sys.executable, "-m", "tools.ontology_check", str(path)],
                                    capture_output=True, encoding="utf-8", check=True)
            report = json.loads(result.stdout)
        self.assertEqual([report[key] for key in ("fields", "enums", "links")], [1, 1, 1])
        self.assertEqual(report["schemas"], [
            {"iri": BASE + "schema/child", "parent": BASE + "schema/root", "ancestorCount": 1, "fieldCount": 1},
            {"iri": BASE + "schema/leaf", "parent": BASE + "schema/child", "ancestorCount": 2, "fieldCount": 1},
            {"iri": BASE + "schema/root", "parent": None, "ancestorCount": 0, "fieldCount": 1},
        ])

    def test_abstract_requires_declared_true_on_model_only(self):
        from rdflib import Literal, URIRef
        from rdflib.namespace import OWL, RDF, XSD
        from tools.ontology_check import check_graph

        root = URIRef(BASE + "schema/root")
        marker = URIRef(BASE + "vocab/abstract")
        declaration = (marker, RDF.type, OWL.AnnotationProperty)
        self.graph.add(declaration)
        with self.assertRaises(ImportFailure):
            check_graph(self.graph)
        for value in (Literal("false"), Literal(""), Literal("true", lang="en"),
                      Literal("true", datatype=XSD.boolean), root):
            self.graph.set((root, marker, value))
            with self.subTest(value=value), self.assertRaises(ImportFailure):
                check_graph(self.graph)
        self.graph.set((root, marker, Literal("true")))
        self.assertTrue(check_graph(self.graph)["schemas"][-1]["abstract"])
        link = URIRef(BASE + "link/link")
        for extra in ((link, marker, Literal("true")), (root, marker, Literal("false")),
                      (link, URIRef(BASE + "vocab/context"), root)):
            self.graph.add(extra)
            with self.subTest(extra=extra), self.assertRaises(ImportFailure):
                check_graph(self.graph)
            self.graph.remove(extra)
        self.graph.remove(declaration)
        with self.assertRaises(ImportFailure):
            check_graph(self.graph)

    def test_rejects_dangling_links_and_cycles(self):
        from rdflib import URIRef
        from rdflib.namespace import RDFS
        from tools.ontology_check import check_graph

        link, leaf = URIRef(BASE + "link/link"), URIRef(BASE + "schema/leaf")
        self.graph.set((link, RDFS.range, URIRef(BASE + "schema/missing")))
        with self.assertRaisesRegex(ImportFailure, "引用缺失"):
            check_graph(self.graph)
        self.graph.set((link, RDFS.range, leaf))
        root = URIRef(BASE + "schema/root")
        self.graph.add((leaf, RDFS.subClassOf, root))
        with self.assertRaisesRegex(ImportFailure, "值数量"):
            check_graph(self.graph)
        self.graph.remove((leaf, RDFS.subClassOf, root))
        self.graph.add((root, RDFS.subClassOf, leaf))
        with self.assertRaisesRegex(ImportFailure, "循环"):
            check_graph(self.graph)

    def test_rejects_imports_and_duplicate_enum_codes(self):
        from rdflib import Literal, URIRef
        from rdflib.namespace import OWL, RDF, RDFS
        from tools.ontology_check import check_graph

        imported = (URIRef(BASE), OWL.imports, URIRef("https://example.test/outside"))
        self.graph.add(imported)
        with self.assertRaisesRegex(ImportFailure, "之外"):
            check_graph(self.graph)
        self.graph.remove(imported)
        entry = URIRef(BASE + "enum/states/value/duplicate")
        vocab = BASE + "vocab/"
        self.graph.add((URIRef(BASE + "enum/states"), URIRef(vocab + "value"), entry))
        self.graph.add((entry, RDF.type, URIRef(vocab + "EnumValue")))
        self.graph.add((entry, RDFS.label, Literal("第二个值")))
        self.graph.add((entry, URIRef(vocab + "code"), Literal("valid")))
        with self.assertRaisesRegex(ImportFailure, "编码重复"):
            check_graph(self.graph)
