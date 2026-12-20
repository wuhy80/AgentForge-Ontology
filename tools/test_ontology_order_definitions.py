import importlib.util
import io
import json
import unittest
from unittest.mock import Mock, patch
from uuid import uuid4

from tools.knowledge_base.client import ImportFailure
from tools.ontology_export import export_graph
from tools.test_ontology_export import BASE, record


@unittest.skipUnless(importlib.util.find_spec("rdflib"), "install tools/ontology-requirements.txt")
class OrderDefinitionTests(unittest.TestCase):
    def setUp(self):
        from rdflib import URIRef

        self.link = dict(sourceSchemaId="a", targetSchemaId="b", forwardName="工位", reverseName="路线",
                         ordered=True, cardinality="1:N", onDelete="restrict", storageBinding={"mode": "managed"})
        self.records = {key: record(key, "schema", dict(properties=[dict(id="f", name="名称", dataType="string")]))
                        for key in ("a", "b")}
        self.records["l"] = record("l", "link", self.link)
        self.node = URIRef(BASE + "link/l")
        self.marker = URIRef(BASE + "vocab/ordered")
        self.card = URIRef(BASE + "vocab/orderedCardinality")

    def graph(self):
        from rdflib import Graph

        return Graph().parse(data=export_graph(self.records, BASE), format="nt")

    def plan(self, graph, managed=("l",)):
        from tools.ontology_import import plan_import

        return plan_import(graph, "https://target.test", "tenant", "user", "目标", "分组", managed)

    def test_round_trip_requires_managed_and_binds_original_cardinality(self):
        from rdflib import Literal
        from rdflib.namespace import OWL, RDF
        from tools.ontology_import import preview, receipt_header, resolve

        digests = set()
        for card in ("1:1", "1:N", "N:1", "N:M"):
            with self.subTest(card=card):
                self.link["cardinality"] = card
                graph = self.graph()
                for term, value in ((self.marker, "true"), (self.card, card)):
                    self.assertIn((term, RDF.type, OWL.AnnotationProperty), graph)
                    self.assertEqual(list(graph.objects(self.node, term)), [Literal(value)])
                with self.assertRaisesRegex(ImportFailure, "managed-link"):
                    self.plan(graph, ())
                plan = self.plan(graph)
                header = receipt_header(plan)
                self.assertEqual(header["managed"], [str(self.node)])
                self.assertEqual(preview(plan), {"sha256": header["sha256"], "plan": plan})
                digests.add(header["sha256"])
                a, b, item = plan["definitions"]
                payload = resolve(item, {a["iri"]: "route", b["iri"]: "station"}, "category", "group")
                self.assertEqual(payload["link"], dict(self.link, sourceSchemaId="route", targetSchemaId="station"))
        self.assertEqual(len(digests), 4)
        self.link["ordered"] = False
        plain = self.graph()
        self.assertNotIn((self.marker, None, None), plain)
        self.assertNotIn((self.card, None, None), plain)
        self.assertNotIn(preview(self.plan(plain))["sha256"], digests)

    def test_export_never_downgrades_invalid_ordered_links(self):
        for change in (dict(ordered=1), dict(ordered="true"), dict(cardinality=""), dict(cardinality="1:M"),
                       dict(storageBinding=None), dict(storageBinding={"mode": "junction"}), dict(onDelete="cascade"),
                       dict(properties=[{}]), dict(contextSchemaId="a"), dict(temporal=True), dict(composition=True),
                       dict(targetSchemaId="a", topology="tree"), dict(requiredOwner=True),
                       dict(cascadeDeleteParts=True)):
            with self.subTest(change=change), patch.dict(self.link, change), self.assertRaises(ImportFailure):
                export_graph(self.records, BASE)

    def test_annotations_must_be_declared_unique_plain_text_and_attached(self):
        from rdflib import Literal, URIRef
        from rdflib.namespace import OWL, RDF, XSD
        from tools.ontology_check import check_graph

        graph = self.graph()
        for term, other in ((self.marker, "false"), (self.card, "1:1")):
            original = graph.value(self.node, term)
            for triple in ((term, RDF.type, OWL.AnnotationProperty), (self.node, term, original)):
                graph.remove(triple)
                with self.assertRaises(ImportFailure):
                    check_graph(graph)
                graph.add(triple)
            graph.add((self.node, term, Literal(other)))
            with self.assertRaises(ImportFailure):
                check_graph(graph)
            for invalid in (Literal("false"), Literal("1:M"), Literal(""), Literal(str(original), lang="en"),
                            Literal(str(original), datatype=XSD.string), URIRef(BASE + "schema/a")):
                graph.set((self.node, term, invalid))
                with self.assertRaises(ImportFailure):
                    check_graph(graph)
            graph.set((self.node, term, original))
        graph.remove((self.node, self.marker, None))
        graph.remove((self.node, self.card, None))
        with self.assertRaises(ImportFailure):
            check_graph(graph)

    def test_features_may_coexist_only_on_separate_links(self):
        from rdflib import Literal, URIRef
        from tools.ontology_check import check_graph
        from tools.ontology_import import preview

        self.link["targetSchemaId"] = "a"
        plain = dict(self.link, ordered=False)
        prop = dict(id=str(uuid4()), name="权重", dataType="decimal")
        for key, options in (("tree", dict(topology="tree")),
                             ("whole", dict(composition=True, cascadeDeleteParts=True)),
                             ("time", dict(temporal=True)), ("props", dict(properties=[prop], cardinality="1:1"))):
            self.records[key] = record(key, "link", dict(plain, **options))
        graph = self.graph()
        plan = self.plan(graph, ("l", "tree", "whole", "time", "props"))
        self.assertEqual([i["name"] for i in plan["definitions"] if i.get("link", {}).get("ordered")], ["l"])
        self.assertEqual([w["linkId"] for w in preview(plan)["warnings"]], ["whole"])
        for key in ("tree", "whole", "time", "props"):
            node = URIRef(BASE + "link/" + key)
            for term in (self.marker, self.card):
                graph.add((node, term, graph.value(self.node, term)))
            with self.subTest(key=key), self.assertRaises(ImportFailure):
                check_graph(graph)
            for term in (self.marker, self.card):
                graph.remove((node, term, None))
        for key, value in (("context", URIRef(BASE + "schema/a")), ("ordinal", Literal("1"))):
            triple = (self.node, URIRef(BASE + "vocab/" + key), value)
            graph.add(triple)
            with self.assertRaises(ImportFailure):
                check_graph(graph)
            graph.remove(triple)

    def test_receipt_mapping_and_target_verification_reject_changed_order(self):
        from tools.ontology_import import digest, field_ids, receipt_header, verify_bindings
        from tools.ontology_mapping import read_mapping, select_mapping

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
        schemas, links = select_mapping(records, ids, iris, BASE, [["a", "f"], ["b", "f"]], ["l"])
        definition = records[links[0]]["definition"]
        expected = dict(self.link, sourceSchemaId=schemas[0][0], targetSchemaId=schemas[1][0])
        self.assertEqual(definition["link"], expected)
        verify_bindings(definition, {"link": expected}, effective=True)
        for change in (dict(ordered=False), dict(ordered=1), dict(cardinality="1:1")):
            with self.subTest(change=change), patch.dict(self.link, change):
                with self.assertRaises(ImportFailure):
                    mapping()
                with self.assertRaises(ImportFailure):
                    verify_bindings({"link": dict(expected, **change)}, definition, effective=True)
