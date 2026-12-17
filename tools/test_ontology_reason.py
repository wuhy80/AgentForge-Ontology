import importlib.util
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

from tools.knowledge_base.client import ImportFailure
from tools.ontology_export import export_graph
from tools.test_ontology_export import BASE, record


@unittest.skipUnless(importlib.util.find_spec("owlrl"), "install tools/ontology-requirements.txt")
class ReasonTests(unittest.TestCase):
    def test_export_with_local_facts_and_inverse(self):
        from rdflib import Graph, Namespace
        from rdflib.namespace import OWL, RDF

        ns = Namespace(BASE)
        records = {
            "parent": record("parent", "schema", {"properties": []}),
            "child": record("child", "schema", {"properties": [], "baseSchemaRef": {"id": "parent"}}),
            "edge": record("edge", "link", {"sourceSchemaId": "child", "targetSchemaId": "parent",
                                             "forwardName": "属于", "reverseName": "包括"}),
        }
        edge = ns["link/edge"]
        with tempfile.TemporaryDirectory() as folder:
            model, facts, output = [Path(folder) / f"{key}.nt" for key in ("model", "facts", "result")]
            model.write_bytes(export_graph(records, BASE))
            graph = Graph()
            graph.add((ns.a, edge, ns.b))
            graph.add((edge, OWL.inverseOf, ns.inverse))
            graph.serialize(destination=facts, format="nt", encoding="utf-8")
            command = [sys.executable, "-m", "tools.ontology_reason", str(model), str(facts), "--output", str(output)]
            result = subprocess.run(command, capture_output=True, encoding="utf-8", timeout=30, check=True)
            report = json.loads(result.stdout)
            graph = Graph().parse(output, format="nt")
            original = output.read_bytes()
            self.assertNotEqual(subprocess.run(command, capture_output=True, timeout=30).returncode, 0)
            self.assertEqual(output.read_bytes(), original)
        self.assertEqual(report["total"], len(graph))
        self.assertEqual(report["inferred"], len(graph) - report["input"])
        self.assertIn((ns.a, edge, ns.b), graph)
        self.assertIn((ns.a, RDF.type, ns["schema/child"]), graph)
        self.assertIn((ns.a, RDF.type, ns["schema/parent"]), graph)
        self.assertIn((ns.b, RDF.type, ns["schema/parent"]), graph)
        self.assertIn((ns.b, ns.inverse, ns.a), graph)

    def test_inconsistent_input_and_external_import_stop_without_output(self):
        from rdflib import Graph, Namespace
        from rdflib.namespace import OWL, RDF

        ns = Namespace(BASE)
        with tempfile.TemporaryDirectory() as folder:
            source = Path(folder) / "graph.nt"
            output = Path(folder) / "inferred.nt"
            command = [sys.executable, "-m", "tools.ontology_reason", str(source), "--output", str(output)]
            forbidden = [(ns.root, OWL.imports, ns.privateValue)]
            conflict = [(ns.a, OWL.disjointWith, ns.b), (ns.privateValue, RDF.type, ns.a), (ns.privateValue, RDF.type, ns.b)]
            for triples in (forbidden, conflict):
                graph = Graph()
                for triple in triples:
                    graph.add(triple)
                graph.serialize(destination=source, format="nt", encoding="utf-8")
                result = subprocess.run(command, capture_output=True, timeout=30)
                self.assertEqual(result.returncode, 1)
                self.assertNotIn(b"privateValue", result.stderr)
                self.assertFalse(output.exists())

    def test_transitive_closure_and_budgets(self):
        from rdflib import Graph, Namespace
        from rdflib.namespace import OWL, RDF
        from tools import ontology_reason

        ns = Namespace(BASE)
        def chain():
            return Graph().add((ns.edge, RDF.type, OWL.TransitiveProperty)).add(
                (ns.a, ns.edge, ns.b)).add((ns.b, ns.edge, ns.c))
        graph = chain()
        ontology_reason.expand(graph)
        self.assertIn((ns.a, ns.edge, ns.c), graph)
        for limit in ("MAX_CLOSURE", "MAX_INPUT", "MAX_GRAPH_BYTES"):
            with patch.object(ontology_reason, limit, 1), self.assertRaises(ImportFailure):
                ontology_reason.expand(chain())
