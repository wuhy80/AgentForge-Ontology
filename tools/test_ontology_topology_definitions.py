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
class TopologyDefinitionTests(unittest.TestCase):
    def setUp(self):
        from rdflib import URIRef

        self.link = dict(sourceSchemaId="a", targetSchemaId="a", forwardName="下级", reverseName="上级",
                         topology="tree", cardinality="1:N", onDelete="restrict", storageBinding={"mode": "managed"})
        self.records = {
            "a": record("a", "schema", dict(properties=[dict(id="f", name="名称", dataType="string")])),
            "l": record("l", "link", self.link),
        }
        self.node = URIRef(BASE + "link/l")
        self.marker = URIRef(BASE + "vocab/topology")
        self.card = URIRef(BASE + "vocab/topologyCardinality")
        self.context = URIRef(BASE + "vocab/context")

    def graph(self):
        from rdflib import Graph

        return Graph().parse(data=export_graph(self.records, BASE), format="nt")

    def plan(self, graph, managed=("l",)):
        from tools.ontology_import import plan_import

        return plan_import(graph, "https://target.test", "tenant", "user", "目标", "分组", managed)

    def test_managed_roundtrip_all_cardinalities_and_directions(self):
        from rdflib import Literal
        from rdflib.namespace import OWL, RDF
        from tools.ontology_import import digest, resolve

        digests = set()
        for topology, cards in (("tree", ("1:1", "1:N")), ("dag", ("1:1", "1:N", "N:1", "N:M"))):
            for card in cards:
                with self.subTest(topology=topology, card=card):
                    self.link.update(topology=topology, cardinality=card)
                    graph = self.graph()
                    for term, value in ((self.marker, topology), (self.card, card)):
                        self.assertIn((term, RDF.type, OWL.AnnotationProperty), graph)
                        self.assertEqual(list(graph.objects(self.node, term)), [Literal(value)])
                    with self.assertRaisesRegex(ImportFailure, "managed-link"):
                        self.plan(graph, ())
                    plan = self.plan(graph)
                    digests.add(digest(plan))
                    schema, link = plan["definitions"]
                    resolved = resolve(link, {schema["iri"]: "new"}, "category", "group")
                    self.assertEqual(resolved["link"], dict(self.link, sourceSchemaId="new", targetSchemaId="new"))
        self.assertEqual(len(digests), 6)

    def test_annotations_are_scoped_to_each_link(self):
        from rdflib import URIRef
        from tools.ontology_check import check_graph

        plain = dict(self.link)
        del plain["topology"]
        prop = dict(id=str(uuid4()), name="权重", dataType="decimal")
        self.records.update(
            plain=record("plain", "link", plain),
            time=record("time", "link", dict(plain, temporal=True, cardinality="N:1")),
            props=record("props", "link", dict(plain, properties=[prop], cardinality="1:1")))
        graph = self.graph()
        plan = self.plan(graph, ("l", "time", "props"))
        links = {item["name"]: item["link"] for item in plan["definitions"] if "link" in item}
        self.assertEqual({key: link["cardinality"] for key, link in links.items()},
                         {"l": "1:N", "plain": "1:N", "time": "N:1", "props": "1:1"})
        self.assertNotIn("storageBinding", links["plain"])
        self.assertTrue(links["time"]["temporal"])
        self.assertEqual(links["props"]["properties"][0]["name"], prop["name"])
        plain_card = URIRef(BASE + "vocab/cardinality")
        for key in ("l", "time", "props"):
            node = URIRef(BASE + "link/" + key)
            self.assertIsNone(graph.value(node, plain_card))
            graph.add((node, plain_card, graph.value(URIRef(BASE + "link/plain"), plain_card)))
            with self.assertRaisesRegex(ImportFailure, "普通关系基数"):
                check_graph(graph)
            graph.remove((node, plain_card, None))
        for key in ("time", "props"):
            node = URIRef(BASE + "link/" + key)
            for term in (self.marker, self.card):
                graph.add((node, term, graph.value(self.node, term)))
            with self.assertRaises(ImportFailure):
                check_graph(graph)
            for term in (self.marker, self.card):
                graph.remove((node, term, None))

    def test_unsupported_features_never_become_plain_links(self):
        self.records["b"] = record("b", "schema", dict(properties=[]))
        for change in (dict(topology="chain"), dict(cardinality="N:1"), dict(cardinality="N:M"),
                       dict(targetSchemaId="b"), dict(storageBinding=None), dict(storageBinding={"mode": "junction"}),
                       dict(onDelete="cascade"), dict(temporal=True), dict(properties=[{}]), dict(ordered=True),
                       dict(composition=True), dict(requiredOwner=True), dict(cascadeDeleteParts=True),
                       dict(topology="", ordered=True, storageBinding=None),
                       dict(topology="", composition=True, requiredOwner=True)):
            with self.subTest(change=change), patch.dict(self.link, change), self.assertRaises(ImportFailure):
                export_graph(self.records, BASE)

    def test_context_preserves_topology_and_maps_to_the_new_schema(self):
        from rdflib import Literal, URIRef
        from tools.ontology_import import digest, resolve

        self.records["b"] = record("b", "schema", dict(mode="schema_2_db", properties=[
            dict(id="g", name="场景", dataType="string")]))
        ids = {BASE + "schema/a": "new-a", BASE + "schema/b": "new-b"}
        for topology, card in (("tree", "1:1"), ("tree", "1:N"), ("dag", "N:1"), ("dag", "N:M")):
            self.link.update(topology=topology, cardinality=card)
            digests = set()
            for context in ("a", "b"):
                with self.subTest(topology=topology, card=card, context=context):
                    self.link["contextSchemaId"] = context
                    graph = self.graph()
                    iri = BASE + "schema/" + context
                    self.assertEqual(list(graph.objects(self.node, self.context)), [URIRef(iri)])
                    self.assertEqual(graph.value(self.node, self.marker), Literal(topology))
                    self.assertEqual(graph.value(self.node, self.card), Literal(card))
                    with self.assertRaisesRegex(ImportFailure, "managed-link"):
                        self.plan(graph, ())
                    plan = self.plan(graph)
                    item = plan["definitions"][-1]
                    self.assertEqual(item["link"]["contextSchemaId"], iri)
                    resolved = resolve(item, ids, "category", "group")
                    expected = dict(self.link, sourceSchemaId="new-a", targetSchemaId="new-a", contextSchemaId=ids[iri])
                    self.assertEqual(resolved["link"], expected)
                    digests.add(digest(plan))
            del self.link["contextSchemaId"]
            digests.add(digest(self.plan(self.graph())))
            self.assertEqual(len(digests), 3)

    def test_legacy_context_without_topology_is_display_only(self):
        from rdflib import URIRef
        from tools.ontology_check import check_graph

        self.link["contextSchemaId"] = "a"
        graph = self.graph()
        for term in (self.marker, self.card):
            graph.remove((self.node, term, None))
            graph.remove((term, None, None))
        self.assertEqual(check_graph(graph)["links"], 1)
        self.assertIn((self.node, self.context, URIRef(BASE + "schema/a")), graph)
        with self.assertRaisesRegex(ImportFailure, "上下文"):
            self.plan(graph)

    def test_context_requires_a_visible_concrete_local_schema_and_valid_topology(self):
        from tools.ontology_check import check_graph
        from tools.ontology_topology import topology_cardinality

        for context in (None, "", "  ", "a ", "a\x00", 0, False, [], {}):
            with self.subTest(context=context), patch.dict(self.link, contextSchemaId=context):
                with self.assertRaises(ImportFailure):
                    topology_cardinality(self.link)
                with self.assertRaises(ImportFailure):
                    export_graph(self.records, BASE)
        self.link["contextSchemaId"] = "b"
        self.assertEqual(check_graph(self.graph())["links"], 0)
        self.records["b"] = record("b", "enum", dict(values=[]))
        with self.assertRaises(ImportFailure):
            export_graph(self.records, BASE)
        self.records["b"] = record("b", "schema", dict(properties=[]), status="disabled")
        self.assertEqual(check_graph(self.graph())["links"], 0)
        self.records["b"]["status"] = "active"
        model = self.records["b"]["definition"]
        for change in (dict(categoryId="other"), dict(tenantId="other")):
            with patch.dict(model, change), self.assertRaises(ImportFailure):
                export_graph(self.records, BASE)
        for change in (dict(abstract=True), dict(mode="db_2_schema"), dict(storageBinding={})):
            with patch.dict(model["schema"], change), self.assertRaises(ImportFailure):
                export_graph(self.records, BASE)
        for change in (dict(topology=""), dict(properties=[{}]), dict(onDelete="cascade"), dict(targetSchemaId="b"),
                       dict(storageBinding=None), dict(ordered=True), dict(temporal=True), dict(composition=True)):
            with self.subTest(change=change), patch.dict(self.link, change), self.assertRaises(ImportFailure):
                export_graph(self.records, BASE)

    def test_context_graph_rejects_ambiguous_or_invalid_references(self):
        from rdflib import Literal, URIRef
        from rdflib.namespace import OWL, RDF, RDFS
        from tools.ontology_check import check_graph

        self.link["contextSchemaId"] = "a"
        self.records["b"] = record("b", "schema", dict(properties=[]))
        graph = self.graph()
        for term in (self.context, self.marker, self.card):
            declaration = (term, RDF.type, OWL.AnnotationProperty)
            graph.remove(declaration)
            with self.assertRaises(ImportFailure):
                check_graph(graph)
            graph.add(declaration)
        graph.add((self.node, self.context, URIRef(BASE + "schema/b")))
        with self.assertRaises(ImportFailure):
            check_graph(graph)
        for invalid in (Literal(BASE + "schema/a"), self.node, URIRef(BASE + "schema/missing")):
            graph.set((self.node, self.context, invalid))
            with self.assertRaises(ImportFailure):
                check_graph(graph)
        for suffix in ("", "%20", "a%00", "a/b", "%ZZ"):
            invalid = URIRef(BASE + "schema/" + suffix)
            graph.add((invalid, RDF.type, OWL.Class))
            graph.add((invalid, RDFS.label, Literal("无效模型")))
            graph.set((self.node, self.context, invalid))
            with self.subTest(suffix=suffix), self.assertRaises(ImportFailure):
                check_graph(graph)
            graph.remove((invalid, None, None))

    def test_rejects_incomplete_ambiguous_or_mixed_annotations(self):
        from rdflib import Literal, URIRef
        from rdflib.namespace import OWL, RDF, RDFS, XSD
        from tools.ontology_check import check_graph

        self.records["b"] = record("b", "schema", dict(properties=[]))
        graph = self.graph()
        for term, other in ((self.marker, "dag"), (self.card, "1:1")):
            original = graph.value(self.node, term)
            for triple in ((term, RDF.type, OWL.AnnotationProperty), (self.node, term, original)):
                graph.remove(triple)
                with self.assertRaises(ImportFailure):
                    check_graph(graph)
                graph.add(triple)
            graph.add((self.node, term, Literal(other)))
            with self.assertRaises(ImportFailure):
                check_graph(graph)
            graph.remove((self.node, term, Literal(other)))
            for invalid in (Literal(""), Literal("unknown"), Literal(str(original), lang="en"),
                            Literal(str(original), datatype=XSD.string), URIRef(BASE + "schema/a")):
                graph.set((self.node, term, invalid))
                with self.assertRaises(ImportFailure):
                    check_graph(graph)
            graph.set((self.node, term, original))
        for predicate, value in (("context", URIRef(BASE + "schema/missing")), ("propertyCount", Literal("1")),
                                 ("temporal", Literal("true")), ("temporalCardinality", Literal("1:N"))):
            triple = (self.node, URIRef(BASE + "vocab/" + predicate), value)
            graph.add(triple)
            with self.assertRaises(ImportFailure):
                check_graph(graph)
            graph.remove(triple)
        graph.set((self.node, self.card, Literal("N:1")))
        with self.assertRaises(ImportFailure):
            check_graph(graph)
        graph.set((self.node, self.card, Literal("1:N")))
        graph.set((self.node, RDFS.range, URIRef(BASE + "schema/b")))
        with self.assertRaises(ImportFailure):
            check_graph(graph)
        graph.remove((self.node, self.marker, None))
        graph.remove((self.node, self.card, None))
        with self.assertRaises(ImportFailure):
            check_graph(graph)

    def test_receipt_reconstructs_mapped_link_and_binds_annotations(self):
        self.check_receipt()

    def test_receipt_maps_and_requires_selected_context_schema(self):
        self.records["b"] = record("b", "schema", dict(properties=[dict(id="g", name="场景", dataType="string")]))
        self.link["contextSchemaId"] = "b"
        self.check_receipt()

    def check_receipt(self):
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
        selections = [["a", "f"]]
        changes = [dict(topology="dag"), dict(cardinality="1:1"), dict(forwardName="上级", reverseName="下级")]
        if "contextSchemaId" in self.link:
            with self.assertRaisesRegex(ImportFailure, "--select"):
                select_mapping(records, ids, iris, BASE, selections, ["l"])
            selections.append(["b", "g"])
            changes.append(dict(contextSchemaId="a"))
        selected, links = select_mapping(records, ids, iris, BASE, selections, ["l"])
        target = selected[0][0]
        definition = records[links[0]]["definition"]
        expected = dict(self.link, sourceSchemaId=target, targetSchemaId=target)
        if "contextSchemaId" in self.link:
            expected["contextSchemaId"] = selected[1][0]
            with self.assertRaises(ImportFailure):
                verify_bindings({"link": dict(expected, contextSchemaId=target)}, definition, effective=True)
        self.assertEqual(definition["link"], expected)
        for change in changes:
            with self.subTest(change=change), patch.dict(self.link, change):
                with self.assertRaises(ImportFailure):
                    mapping()
                with self.assertRaises(ImportFailure):
                    verify_bindings({"link": dict(definition["link"], **change)}, definition, effective=True)
