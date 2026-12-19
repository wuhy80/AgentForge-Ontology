from copy import deepcopy
import importlib.util
import unittest
from unittest.mock import Mock, patch

from tools.knowledge_base.client import ImportFailure
from tools.ontology_facts import export_facts, literal, projection, verified_export
from tools.test_ontology_export import BASE, record


class FactTests(unittest.TestCase):
    def setUp(self):
        field = {"id": "memo", "dataType": "string"}
        self.records = {
            "a": record("a", "schema", {"properties": [field]}),
            "b": record("b", "schema", {"properties": [{**field, "inheritedFrom": "a"},
                {"id": "amount", "dataType": "decimal"}, {"id": "secret", "dataType": "text"}]}),
            "l": record("l", "link", {"sourceSchemaId": "a", "targetSchemaId": "b",
                                       "storageBinding": {"mode": "managed"}}),
        }
        self.selected = [["a", "memo"], ["b", "amount", "memo"]]
        self.source = {"id": "a/1", "schemaId": "a", "values": {"memo": "对象\n名称"}}
        self.target = {"id": "b/2", "schemaId": "b", "values": {"memo": None, "amount": "9007199254740993.123"}}
        self.client = Mock()
        self.pages = [{"data": [row], "hasMore": False} for row in (self.source, self.target, self.target)]

    def export(self, pages):
        self.client.request.side_effect = pages
        return export_facts(self.client, BASE, *projection(self.records, self.selected, ["l"]))

    @unittest.skipUnless(importlib.util.find_spec("rdflib"), "install tools/ontology-requirements.txt")
    def test_typed_literals_ids_inheritance_and_edge(self):
        from rdflib import Graph, Literal, Namespace
        from rdflib.namespace import XSD

        self.target["values"]["memo"] = "子对象"
        graph = Graph().parse(data=self.export(self.pages), format="nt")
        ns = Namespace(BASE)
        a, b = ns["instance/a/a%2F1"], ns["instance/b/b%2F2"]
        self.assertEqual(len(graph), 6)
        self.assertIn((a, ns["link/l"], b), graph)
        self.assertIn((a, ns["field/a/memo"], Literal("对象\n名称", datatype=XSD.string)), graph)
        self.assertIn((b, ns["field/a/memo"], Literal("子对象", datatype=XSD.string)), graph)
        self.assertIn((b, ns["field/b/amount"], Literal("9007199254740993.123", datatype=XSD.decimal)), graph)
        self.assertEqual(self.client.request.call_args.args[2]["via"], {"linkId": "l", "direction": "out", "instanceId": "a/1"})

    def test_null_omission_and_exact_number_types(self):
        self.assertEqual(self.export(self.pages).count(b"\n"), 5)
        self.assertTrue(literal(False, "boolean").startswith('"false"'))
        self.assertTrue(literal("9223372036854775807", "int64").startswith('"9223372036854775807"'))
        for value, kind in [(True, "int64"), (False, "string"), (0.1, "decimal"), ("false", "boolean"), ("3e7", "decimal")]:
            with self.assertRaises(ImportFailure):
                literal(value, kind)

    def test_missing_endpoint_unexpected_columns_or_rows_stop(self):
        for pos, row in [(0, {**self.source, "schemaId": "b"}), (2, {**self.target, "id": "unseen"}),
                         (1, {**self.target, "values": {**self.target["values"], "secret": "secret"}}),
                         (2, {**self.target, "values": {"memo": "new", "amount": None}})]:
            pages = deepcopy(self.pages)
            pages[pos]["data"] = [row]
            with self.assertRaises(ImportFailure):
                self.export(pages)

    def test_rejects_unsupported_link_semantics_and_hidden_declarations(self):
        for flag in ("ordered", "contextSchemaId", "properties", "composition", "topology"):
            records = deepcopy(self.records)
            records["l"]["definition"]["link"][flag] = True
            with self.assertRaises(ImportFailure):
                projection(records, self.selected, ["l"])
        with self.assertRaises(ImportFailure):
            projection(self.records, [["a", "memo"]], ["l"])
        del self.records["a"]
        with self.assertRaises(ImportFailure):
            projection(self.records, [["b", "memo"]], [])

    def test_pagination_advance_and_budgets(self):
        first = {**self.pages[0], "hasMore": True, "nextCursor": "more"}
        second = {"data": [{**self.source, "id": "a/3"}], "hasMore": False}
        result = self.export([first, second, *self.pages[1:], {"data": [], "hasMore": False}])
        self.assertIn(b"a%2F3", result)
        for bad in (first, {**second, "hasMore": True, "nextCursor": "more"}, {**second, "hasMore": True}):
            with self.assertRaises(ImportFailure):
                self.export([first, bad])
        for key in ("MAX_BYTES", "MAX_ROWS", "MAX_PAGES"):
            with patch("tools.ontology_facts." + key, 1), self.assertRaises(ImportFailure):
                self.export(self.pages)

    @patch("tools.ontology_facts.catalog")
    def test_recheck_detects_fact_and_definition_changes(self, catalog):
        catalog.return_value = self.records
        changed = deepcopy(self.pages)
        changed[0]["data"][0]["values"]["memo"] = "changed"
        self.client.request.side_effect = self.pages + changed
        with self.assertRaisesRegex(ImportFailure, "两次"):
            verified_export(self.client, "tenant", "category", BASE, self.selected, ["l"])
        self.client.request.side_effect = self.pages * 2
        catalog.side_effect = [self.records, {}]
        with self.assertRaisesRegex(ImportFailure, "两次"):
            verified_export(self.client, "tenant", "category", BASE, self.selected, ["l"])
