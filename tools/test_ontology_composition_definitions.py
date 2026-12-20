import importlib.util
import io
from itertools import product
import json
import unittest
from unittest.mock import Mock, patch
from uuid import uuid4

from tools.knowledge_base.client import ImportFailure
from tools.ontology_export import export_graph
from tools.test_ontology_export import BASE, record


@unittest.skipUnless(importlib.util.find_spec("rdflib"), "install tools/ontology-requirements.txt")
class CompositionDefinitionTests(unittest.TestCase):
    def setUp(self):
        from rdflib import URIRef

        self.link = dict(sourceSchemaId="a", targetSchemaId="b", forwardName="部件", reverseName="整体",
                         composition=True, cardinality="1:N", onDelete="restrict", storageBinding={"mode": "managed"})
        self.records = {key: record(key, "schema", dict(properties=[dict(id="f", name="名称", dataType="string")]))
                        for key in ("a", "b")}
        self.records["l"] = record("l", "link", self.link)
        self.node = URIRef(BASE + "link/l")
        self.terms = {key: URIRef(BASE + "vocab/" + key)
                      for key in ("composition", "compositionCardinality", "requiredOwner", "cascadeDeleteParts")}

    def graph(self):
        from rdflib import Graph

        return Graph().parse(data=export_graph(self.records, BASE), format="nt")

    def plan(self, graph, managed=("l",)):
        from tools.ontology_import import plan_import

        return plan_import(graph, "https://target.test", "tenant", "user", "目标", "分组", managed)

    def test_round_trip_explicit_text_and_api_defaults(self):
        from rdflib import Literal
        from rdflib.namespace import OWL, RDF
        from tools.ontology_import import digest, preview, resolve, verify_bindings

        digests = set()
        for card, owner, cascade in product(("1:1", "1:N"), (False, True), (False, True)):
            with self.subTest(card=card, owner=owner, cascade=cascade):
                self.link.update(cardinality=card, requiredOwner=owner, cascadeDeleteParts=cascade)
                graph = self.graph()
                values = dict(composition="true", compositionCardinality=card, requiredOwner=str(owner).lower(),
                              cascadeDeleteParts=str(cascade).lower())
                for key, term in self.terms.items():
                    self.assertIn((term, RDF.type, OWL.AnnotationProperty), graph)
                    self.assertEqual(list(graph.objects(self.node, term)), [Literal(values[key])])
                with self.assertRaisesRegex(ImportFailure, "managed-link"):
                    self.plan(graph, ())
                plan = self.plan(graph)
                digests.add(digest(plan))
                a, b, item = plan["definitions"]
                payload = resolve(item, {a["iri"]: "whole", b["iri"]: "part"}, "cat", "group")
                actual = dict(self.link, sourceSchemaId="whole", targetSchemaId="part")
                self.assertEqual(payload["link"], {k: v for k, v in actual.items() if v is not False})
                verify_bindings({"link": actual}, payload)
                self.assertEqual("warnings" in preview(plan), owner or cascade)
        self.assertEqual(len(digests), 8)

    def test_optional_self_link_defaults_to_explicit_false_in_graph_only(self):
        from rdflib import Literal
        from tools.ontology_import import preview

        self.link["targetSchemaId"] = "a"
        graph = self.graph()
        plan = self.plan(graph)
        for key in ("requiredOwner", "cascadeDeleteParts"):
            self.assertEqual(graph.value(self.node, self.terms[key]), Literal("false"))
            self.assertNotIn(key, plan["definitions"][-1]["link"])
        self.assertNotIn("warnings", preview(plan))
        graph.set((self.node, self.terms["requiredOwner"], Literal("true")))
        with self.assertRaisesRegex(ImportFailure, "根模型"):
            self.plan(graph)

    def test_preview_names_only_enabled_switches_by_decoded_source_id(self):
        from tools.ontology_import import main

        self.records["部/件"] = record("部/件", "link", dict(self.link, requiredOwner=True))
        self.records["other"] = record("other", "link", dict(self.link, cascadeDeleteParts=True))
        args = ["import", "graph.nt", "--url", "https://target.test", "--tenant", "tenant", "--username", "user",
                "--category-name", "目标", "--group-name", "分组", "--managed-link", "l",
                "--managed-link", "部/件", "--managed-link", "other"]
        with patch("sys.argv", args), patch("sys.stdout", new_callable=io.StringIO) as out, \
                patch("tools.ontology_import.read_graph", return_value=self.graph()), \
                patch("tools.ontology_import.Client.login") as login:
            self.assertEqual(main(), 0)
        login.assert_not_called()
        warnings = {item["linkId"]: item["message"] for item in json.loads(out.getvalue())["warnings"]}
        self.assertEqual(warnings.keys(), {"部/件", "other"})
        self.assertIn("强制归属", warnings["部/件"])
        self.assertNotIn("级联", warnings["部/件"])
        self.assertIn("级联删除部件", warnings["other"])
        self.assertNotIn("强制归属", warnings["other"])

    def test_export_rejects_incompatible_features_and_invalid_flags(self):
        for change in (dict(cardinality="N:1"), dict(cardinality="N:M"), dict(storageBinding=None),
                       dict(storageBinding={"mode": "junction"}), dict(onDelete="cascade"), dict(properties=[{}]),
                       dict(temporal=True), dict(ordered=True), dict(contextSchemaId="a"), dict(topology="tree"),
                       dict(composition=1), dict(requiredOwner="false"), dict(cascadeDeleteParts=0),
                       dict(composition=False, requiredOwner=True), dict(composition=False, cascadeDeleteParts=True)):
            with self.subTest(change=change), patch.dict(self.link, change), self.assertRaises(ImportFailure):
                export_graph(self.records, BASE)

    def test_annotations_are_complete_unambiguous_and_exclusive(self):
        from rdflib import Literal, URIRef
        from rdflib.namespace import OWL, RDF, XSD
        from tools.ontology_check import check_graph

        graph = self.graph()
        conflicting = dict(composition="false", compositionCardinality="1:1", requiredOwner="true",
                           cascadeDeleteParts="true")
        for key, term in self.terms.items():
            value = graph.value(self.node, term)
            for triple in ((term, RDF.type, OWL.AnnotationProperty), (self.node, term, value)):
                graph.remove(triple)
                with self.assertRaises(ImportFailure):
                    check_graph(graph)
                graph.add(triple)
            graph.add((self.node, term, Literal(conflicting[key])))
            with self.assertRaises(ImportFailure):
                check_graph(graph)
            for invalid in (Literal("FALSE"), Literal("N:1"), Literal("0"), Literal(str(value), datatype=XSD.string),
                            Literal(str(value), lang="en"), URIRef(BASE + "schema/a")):
                graph.set((self.node, term, invalid))
                with self.assertRaises(ImportFailure):
                    check_graph(graph)
            graph.set((self.node, term, value))
        for key in ("topology", "topologyCardinality", "temporal", "temporalCardinality", "propertyCount", "context"):
            value = URIRef(BASE + "schema/a") if key == "context" else Literal("1")
            triple = (self.node, URIRef(BASE + "vocab/" + key), value)
            graph.add(triple)
            with self.assertRaises(ImportFailure):
                check_graph(graph)
            graph.remove(triple)
        graph.set((self.node, self.terms["composition"], Literal("false")))
        with self.assertRaises(ImportFailure):
            check_graph(graph)
        for term in self.terms.values():
            graph.remove((self.node, term, None))
        with self.assertRaises(ImportFailure):
            check_graph(graph)

    def test_required_cycles_need_an_entry_published_before_the_cycle(self):
        from rdflib import URIRef
        from tools.ontology_check import check_graph

        self.link["requiredOwner"] = True
        self.records["back"] = record("back", "link", dict(self.link, sourceSchemaId="b", targetSchemaId="a"))
        with self.assertRaisesRegex(ImportFailure, "根模型"):
            export_graph(self.records, BASE)
        self.records["c"] = record("c", "schema", dict(properties=[dict(id="f", name="名称", dataType="string")]))
        entry = dict(self.link, sourceSchemaId="c", targetSchemaId="a", requiredOwner=False)
        self.records["z"] = record("z", "link", entry)
        graph = self.graph()
        plan = self.plan(graph, ("l", "back", "z"))
        self.assertEqual([item["name"] for item in plan["definitions"] if "link" in item], ["z", "l", "back"])
        graph.remove((URIRef(BASE + "link/z"), None, None))
        with self.assertRaisesRegex(ImportFailure, "根模型"):
            check_graph(graph)

    def test_receipt_replays_the_same_link_and_rejects_drift(self):
        from tools.ontology_import import digest, field_ids, receipt_header, verify_bindings
        from tools.ontology_mapping import read_mapping, select_mapping

        self.link.update(requiredOwner=True, cascadeDeleteParts=True)
        plan = self.plan(self.graph())
        category, group = str(uuid4()), str(uuid4())
        events = [receipt_header(plan), dict(stage="categories", id=category), dict(stage="groups", id=group)]
        for item in plan["definitions"]:
            iri, key = item["iri"], str(uuid4())
            events.extend([dict(stage="creating", iri=iri), dict(stage="draft", iri=iri, id=key, etag="revision"),
                           dict(stage="active", iri=iri, id=key, fields=field_ids(item, group))])
        events.append(dict(stage="complete", sha256=digest(events)))
        receipt = "".join(json.dumps(event) + "\n" for event in events).encode()

        def mapping():
            source, log = Mock(), Mock()
            source.open.return_value = io.BytesIO(export_graph(self.records, BASE))
            log.open.return_value = io.BytesIO(receipt)
            return read_mapping(source, log, plan["url"], plan["tenant"], category, BASE)

        records, ids, iris, _ = mapping()
        selected, links = select_mapping(records, ids, iris, BASE, [["a", "f"], ["b", "f"]], ["l"])
        definition = records[links[0]]["definition"]
        expected = dict(self.link, sourceSchemaId=selected[0][0], targetSchemaId=selected[1][0])
        self.assertEqual(definition["link"], expected)
        for change in (dict(cardinality="1:1"), dict(requiredOwner=False), dict(cascadeDeleteParts=False)):
            with self.subTest(change=change), patch.dict(self.link, change):
                with self.assertRaises(ImportFailure):
                    mapping()
                with self.assertRaises(ImportFailure):
                    verify_bindings({"link": dict(definition["link"], **change)}, definition, effective=True)
        with self.assertRaises(ImportFailure):
            verify_bindings({"link": dict(definition["link"], requiredOwner=1)}, definition)
