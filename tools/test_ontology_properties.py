import importlib.util
import json
import unittest
from unittest.mock import Mock, patch
from uuid import uuid4

from tools.knowledge_base.client import ImportFailure
from tools.ontology_export import export_graph
from tools.ontology_facts import export_facts, projection
from tools.ontology_load_facts import commit, review, transaction
from tools.test_ontology_export import BASE, record
from tools.test_ontology_mapping import MappingFixture


def properties():
    return [dict(id=str(uuid4()), name=name, dataType=kind) for name, kind in
            (("成本", "decimal"), ("标记", "boolean"), ("数量", "int64"), ("备注", "string"))]


class PropertyTests(unittest.TestCase):
    def setUp(self):
        self.props = properties()
        self.fields = [p["id"] for p in self.props]
        self.link = dict(sourceSchemaId="a", targetSchemaId="b", cardinality="1:N", onDelete="restrict",
                         forwardName="包含", reverseName="归属", storageBinding={"mode": "managed"}, properties=self.props)
        model = dict(mode="schema_2_db", storageLayout="single",
                     properties=[dict(id="f", name="字段", dataType="string")])
        self.records = {"a": record("a", "schema", model), "b": record("b", "schema", model),
                        "l": record("l", "link", self.link)}
        self.selected = [["a", "f"], ["b", "f"]]
        self.batch = str(uuid4())
        self.client = Mock(base_url="https://example.test")
        a, b, c = [str(uuid4()) for _ in range(3)]
        self.objects = [dict(hasMore=False, data=[dict(schemaId=key, id=i, values={"f": "x"}) for i in ids])
                        for key, ids in (("a", [a]), ("b", [b, c]))]
        self.values = dict(zip(self.fields, ["9007199254740993.123456789012", False, "-9223372036854775808", ""]))
        self.edge = dict(id=str(uuid4()), sourceId=a, targetId=b, linkId="l", etag="e", values=self.values)
        self.empty = dict(id=str(uuid4()), sourceId=a, targetId=c, linkId="l", etag="e")
        self.first = dict(readableFields=self.fields, data=[self.edge], hasMore=True, nextCursor="next")
        self.last = dict(readableFields=self.fields, data=[self.empty], hasMore=False)
        self.caps = dict(linkId="l", temporal=False, ordered=False, canQuery=True, readableFields=self.fields)

    def export(self):
        self.client.request.side_effect = self.objects + [self.first, self.last]
        return export_facts(self.client, BASE, *projection(self.records, self.selected, ["l"]))

    def plan(self, data):
        return transaction(data, BASE, self.records, self.selected, ["l"], self.batch)

    def test_roundtrip_preview_exact_values_optional_absence_and_empty_edge(self):
        data = self.export()
        self.assertNotIn("allIntervals", self.client.request.call_args.args[1])
        self.assertIn("cursor=next", self.client.request.call_args.args[1])
        self.assertEqual(data.count(b"/vocab/unset/"), 4)
        body = self.plan(data)
        self.assertCountEqual([x["propertyPreview"] for x in body["links"]], [self.values, {}])
        self.assertEqual(body, self.plan(b"\n".join(reversed(data.splitlines()))))
        self.client.reset_mock(side_effect=True)
        with self.assertRaisesRegex(ImportFailure, "仅可预览"):
            commit(self.client, body, {})
        self.client.request.assert_not_called()

    @patch("tools.ontology_load_facts.catalog")
    def test_same_model_preview_checks_caps_and_never_writes(self, catalog):
        data = self.export()
        catalog.return_value = self.records
        self.client.reset_mock(side_effect=True)
        self.client.request.return_value = self.caps
        args = self.client, "tenant", "user", "category", BASE, self.selected, ["l"], self.batch, data
        report = review(*args, None)
        self.assertFalse(report["canApply"])
        self.assertEqual((report["propertyEdges"], report["propertyValues"]), (2, 4))
        self.assertNotIn("9007199254740993", json.dumps(report))
        with self.assertRaisesRegex(ImportFailure, "仅可预览"):
            review(*args, report["plan"])
        self.caps["readableFields"] = self.fields[:-1]
        with self.assertRaises(ImportFailure):
            review(*args, None)
        self.assertTrue(all(call.args[0] == "GET" for call in self.client.request.call_args_list))

    def test_hidden_or_ambiguous_fields_even_on_empty_pages(self):
        self.last["data"] = []
        for fields in (None, [], self.fields[:2], self.fields[:-1]+self.fields[:1], self.fields+["extra"]):
            self.last["readableFields"] = fields
            with self.assertRaisesRegex(ImportFailure, "不可完整读取"):
                self.export()
            client = Mock()
            client.request.return_value = dict(self.caps, readableFields=fields)
            with self.assertRaisesRegex(ImportFailure, "不可完整读取"):
                export_graph(self.records, BASE, client)

    def test_bad_types_ranges_and_noncanonical_strings(self):
        for i, invalid in enumerate(([1.2, "01.2", "1e9", "9"*27, "0."+"1"*13], ["true", 0],
                                     ["-0", "01", "9223372036854775808", 2], [False, "字"*256])):
            for bad in [*invalid, None]:
                with patch.dict(self.values, {self.fields[i]: bad}), self.assertRaises(ImportFailure):
                    self.export()
        with patch.dict(self.values, {"undeclared": "x"}), self.assertRaises(ImportFailure):
            self.export()

    def test_missing_duplicate_wrong_type_scope_or_endpoints(self):
        data = self.export()
        line = next(line for line in data.splitlines(keepends=True) if b"/vocab/unset/" in line)
        for bad in (data + line, data.replace(line, b""), data.replace(b"/linkProperty/l/", b"/linkProperty/x/", 1),
                    data.replace(b"#decimal>", b"#string>"), data.replace(b"1:N", b"N:M"),
                    data.replace(b"/unset/int64", b"/unset/string"), data.replace(b"9007199254740993.", b"01.")):
            with self.assertRaises(ImportFailure):
                self.plan(bad)
        self.empty["targetId"] = self.edge["targetId"]
        with self.assertRaisesRegex(ImportFailure, "基数"):
            self.export()

    def test_invalid_definitions_and_complex_combinations(self):
        for change in (dict(properties=self.props*5), dict(properties=self.props*2),
                       dict(properties=[self.props[0], dict(self.props[1], name="成本")]),
                       dict(properties=[dict(self.props[0], dataType="timestamp")]),
                       dict(temporal=True), dict(topology="dag"), dict(ordered=True),
                       dict(composition=True), dict(contextSchemaId="a"), dict(storageBinding={"mode": "junction"})):
            with patch.dict(self.link, change):
                with self.assertRaises(ImportFailure):
                    self.export()
                with self.assertRaises(ImportFailure):
                    export_graph(self.records, BASE)

    @unittest.skipUnless(importlib.util.find_spec("rdflib"), "RDFLib")
    def test_graph_requires_ownership_index_and_cardinality(self):
        from rdflib import Graph
        from tools.ontology_check import check_graph
        from tools.ontology_import import plan_import

        data = export_graph(self.records, BASE)
        graph = Graph().parse(data=data, format="nt")
        self.assertEqual(check_graph(graph)["linkProperties"], 4)
        with self.assertRaisesRegex(ImportFailure, "managed-link"):
            plan_import(graph, self.client.base_url, "tenant", "user", "目标", "分组")
        for bad in (data.replace(b"linkProperty/l/", b"linkProperty/b/"),
                    data.replace(b'propertyIndex> "1"', b'propertyIndex> "0"'),
                    data.replace(b'propertyCount> "4"', b'propertyCount> "2"'),
                    data.replace(b"#decimal>", b"#dateTime>"),
                    b"\n".join(line for line in data.splitlines() if b"propertyCardinality" not in line)):
            with self.assertRaises(ImportFailure):
                check_graph(Graph().parse(data=bad, format="nt"))


@unittest.skipUnless(importlib.util.find_spec("rdflib"), "RDFLib")
class PropertyMappingTests(MappingFixture):
    def test_complete_mapping_and_fail_closed_before_login(self):
        props = properties()
        self.prepare(properties=props)
        report = self.invoke()
        mapping = report["mapping"]
        link = self.current[mapping[BASE+"link/l"]]["definition"]["link"]
        self.assertEqual(link["cardinality"], "1:N")
        for original, new in zip(props, link["properties"], strict=True):
            key = mapping[BASE+"linkProperty/l/"+original["id"]]
            self.assertNotEqual(key, original["id"])
            self.assertEqual(new, dict(original, id=key))
        self.assertEqual(report["propertyValues"], 1)
        self.assertFalse(report["canApply"])
        self.assertIn("仅可预览", self.invoke("--apply", report["plan"], fail=True))
        self.client.login.assert_not_called()
        self.client.request.assert_not_called()
