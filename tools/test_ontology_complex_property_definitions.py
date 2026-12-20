import importlib.util
import io
import json
from itertools import combinations
import unittest
from unittest.mock import Mock, patch
from uuid import uuid4

from tools.knowledge_base.client import ImportFailure
from tools.ontology_export import export_graph
from tools.ontology_properties import check_property_access, property_types
from tools.test_ontology_export import BASE, record


CASES = (
    ("ordered", dict(ordered=True, cardinality="N:M")),
    ("temporal", dict(temporal=True, cardinality="N:1")),
    ("composition", dict(composition=True, targetSchemaId="b", requiredOwner=True, cascadeDeleteParts=True)),
    ("topology", dict(topology="tree", cardinality="1:1")),
    ("topology", dict(topology="dag", cardinality="N:M")),
    ("topology", dict(topology="tree", contextSchemaId="b")),
    ("topology", dict(topology="dag", contextSchemaId="b", cardinality="N:1")),
)


class ComplexPropertyTests(unittest.TestCase):
    def setUp(self):
        self.props = [dict(id=str(uuid4()), name=name, dataType=kind) for name, kind in
                      (("成本", "decimal"), ("数量", "int64"), ("说明", "string"), ("可用", "boolean"))]
        self.link = dict(sourceSchemaId="a", targetSchemaId="a", forwardName="下级", reverseName="上级",
                         cardinality="1:N", onDelete="restrict", storageBinding={"mode": "managed"},
                         properties=self.props)
        self.records = {key: record(key, "schema", dict(properties=[dict(id="f", name="名称", dataType="string")]))
                        for key in ("a", "b")}
        self.records["l"] = record("l", "link", self.link)

    def test_property_access_uses_feature_and_context_of_this_link(self):
        for _, change in CASES:
            with self.subTest(change=change), patch.dict(self.link, change):
                client = Mock()
                caps = dict(linkId="l", canQuery=True, ordered=self.link.get("ordered", False),
                            temporal=self.link.get("temporal", False), readableFields=[p["id"] for p in self.props])
                path = "/api/data/links/l/write-capabilities"
                if "contextSchemaId" in self.link:
                    caps["contextSchemaId"] = "b"
                    path += "?contextSchemaId=b"
                client.request.return_value = caps
                export_graph(self.records, BASE, client)
                client.request.assert_called_once_with("GET", path)
                for bad in (dict(temporal=not caps["temporal"]), dict(ordered=not caps["ordered"]),
                            dict(contextSchemaId="a"), dict(readableFields=caps["readableFields"][:-1])):
                    with patch.dict(caps, bad), self.assertRaises(ImportFailure):
                        export_graph(self.records, BASE, client)
                client.reset_mock()
                with patch.dict(self.link, properties=[]):
                    export_graph(self.records, BASE, client)
                client.request.assert_not_called()

    def test_context_capabilities_require_exact_context_and_only_assigned_writes(self):
        client = Mock()
        context = "a/b&c"
        props = property_types(self.link)
        first, second, *_ = props
        caps = dict(linkId="l/x", contextSchemaId=context, canQuery=True, canCreate=True, ordered=False,
                    temporal=False, readableFields=list(props), writableFields=[first])
        client.request.return_value = caps

        def check(writing):
            check_property_access(client, "l/x", props, writing=writing, context=context)

        check({first})
        path = "/api/data/links/l%2Fx/write-capabilities?contextSchemaId=a%2Fb%26c"
        client.request.assert_called_once_with("GET", path)
        with self.assertRaises(ImportFailure):
            check({second})
        with patch.dict(caps, writableFields=[]):
            check(set())
        with patch.dict(caps, canCreate=False), self.assertRaises(ImportFailure):
            check(set())
        del caps["contextSchemaId"]
        with self.assertRaises(ImportFailure):
            check({first})

    def test_properties_do_not_relax_feature_or_storage_constraints(self):
        features = (dict(ordered=True), dict(composition=True), dict(temporal=True), dict(topology="tree"))
        invalid = [{**a, **b} for a, b in combinations(features, 2)]
        invalid.extend([dict(contextSchemaId="b"), dict(topology="tree", cardinality="N:M"),
                        dict(composition=True, cardinality="N:1"), dict(topology="dag", targetSchemaId="b"),
                        dict(ordered=True, onDelete="cascade"), dict(temporal=True, storageBinding=None),
                        dict(temporal=True, requiredOwner=True), dict(composition=True, properties=[{}])])
        for change in invalid:
            with self.subTest(change=change), patch.dict(self.link, change):
                with self.assertRaises(ImportFailure):
                    property_types(self.link)
                with self.assertRaises(ImportFailure):
                    export_graph(self.records, BASE)

    def plan(self, graph, managed=("l",)):
        from tools.ontology_import import plan_import

        return plan_import(graph, "https://target.test", "tenant", "user", "目标", "分组", managed)

    @unittest.skipUnless(importlib.util.find_spec("rdflib"), "install tools/ontology-requirements.txt")
    def test_feature_and_properties_round_trip_with_equal_cardinalities(self):
        from rdflib import Graph, Literal, URIRef
        from tools.ontology_check import check_graph
        from tools.ontology_import import field_ids, resolve, verify_bindings

        node = URIRef(BASE + "link/l")
        prop_card = URIRef(BASE + "vocab/propertyCardinality")
        group = str(uuid4())
        schemas = {BASE + "schema/" + key: str(uuid4()) for key in ("a", "b")}
        for feature, change in CASES:
            with self.subTest(change=change), patch.dict(self.link, change):
                raw = export_graph(self.records, BASE)
                graph = Graph().parse(data=raw, format="nt")
                self.assertEqual(check_graph(graph)["linkProperties"], len(self.props))
                with patch.dict(self.link, properties=[]):
                    bare = Graph().parse(data=export_graph(self.records, BASE), format="nt")
                    self.assertFalse(set(bare) - set(graph))
                feature_card = URIRef(BASE + "vocab/" + feature + "Cardinality")
                for term in (feature_card, prop_card):
                    self.assertEqual(graph.value(node, term), Literal(self.link["cardinality"]))
                with self.assertRaisesRegex(ImportFailure, "managed-link"):
                    self.plan(graph, ())
                item = self.plan(graph)["definitions"][-1]
                mapped = field_ids(item, group)
                expected = dict(self.link)
                for key in ("sourceSchemaId", "targetSchemaId", "contextSchemaId"):
                    if key in expected:
                        expected[key] = schemas[BASE + "schema/" + expected[key]]
                expected["properties"] = [dict(p, id=mapped[BASE + "linkProperty/l/" + p["id"]]) for p in self.props]
                payload = resolve(item, schemas, "category", group)
                self.assertEqual(payload["link"], expected)
                verify_bindings({"link": expected}, payload)
                with self.assertRaises(ImportFailure):
                    verify_bindings({"link": dict(expected, properties=[])}, payload)
                for term in (feature_card, prop_card):
                    value = graph.value(node, term)
                    graph.remove((node, term, None))
                    with self.assertRaises(ImportFailure):
                        self.plan(graph)
                    graph.add((node, term, value))
                graph.set((node, prop_card, Literal("1:1" if self.link["cardinality"] != "1:1" else "1:N")))
                with self.assertRaisesRegex(ImportFailure, "基数"):
                    self.plan(graph)

    @unittest.skipUnless(importlib.util.find_spec("rdflib"), "install tools/ontology-requirements.txt")
    def test_receipt_binds_context_topology_and_property_ids_together(self):
        from rdflib import Graph
        from tools.ontology_import import digest, field_ids, receipt_header
        from tools.ontology_mapping import read_mapping, select_mapping

        self.link.update(topology="dag", contextSchemaId="b")
        plan = self.plan(Graph().parse(data=export_graph(self.records, BASE), format="nt"))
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
        models, links = select_mapping(records, ids, iris, BASE, [["a", "f"], ["b", "f"]], ["l"])
        link = records[links[0]]["definition"]["link"]
        self.assertEqual(link["topology"], "dag")
        self.assertEqual(link["contextSchemaId"], models[1][0])
        for original, mapped in zip(self.props, link["properties"], strict=True):
            self.assertEqual(iris[mapped["id"]], BASE + "linkProperty/l/" + original["id"])
        for change in (dict(contextSchemaId="a"), dict(topology="tree"), dict(properties=self.props[::-1])):
            with self.subTest(change=change), patch.dict(self.link, change), self.assertRaises(ImportFailure):
                mapping()
