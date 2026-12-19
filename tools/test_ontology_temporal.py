from copy import deepcopy
import importlib.util
import unittest
from unittest.mock import Mock, patch
from urllib.parse import parse_qs, urlsplit
from uuid import uuid4

from tools.knowledge_base.client import ApiFailure, ImportFailure
from tools.ontology_export import export_graph
from tools.ontology_facts import export_facts, projection, verified_export
from tools.ontology_load_facts import transaction
from tools.ontology_temporal import Intervals
from tools.test_ontology_export import BASE, record


class TemporalFactsTests(unittest.TestCase):
    def setUp(self):
        model = dict(mode="schema_2_db", storageLayout="single",
                     properties=[dict(id="f", name="编号", dataType="string")])
        self.link = dict(sourceSchemaId="a", targetSchemaId="b", temporal=True, cardinality="1:1",
                         forwardName="指向", reverseName="来自", storageBinding={"mode": "managed"})
        self.records = {"a": record("a", "schema", model), "b": record("b", "schema", model),
                        "l": record("l", "link", self.link)}
        self.selected = [["a", "f"], ["b", "f"]]
        self.batch = str(uuid4())
        self.client = Mock()
        self.a, self.b = str(uuid4()), str(uuid4())
        self.objects = [dict(data=[dict(id=key, schemaId=schema, values={"f": schema})], hasMore=False)
                        for key, schema in ((self.a, "a"), (self.b, "b"))]
        points = ["2000-02-29T23:59:59.999999Z", "2000-03-01T00:00:00.000000Z",
                  "2001-01-01T00:00:00.123456Z", "2090-12-31T00:00:00.000001Z"]
        self.rows = [dict(id=str(uuid4()), linkId="l", sourceId=self.a, targetId=self.b, etag="r", validFrom=start)
                     for start in (points[0], points[1], points[3])]
        self.rows[0]["validTo"], self.rows[1]["validTo"] = points[1:3]
        self.pages = [dict(data=self.rows[:2], readableFields=[], hasMore=True, nextCursor="a+/="),
                      dict(data=self.rows[2:], readableFields=[], hasMore=False)]

    def export(self, *pages):
        self.client.request.side_effect = self.objects + list(pages or self.pages)
        return export_facts(self.client, BASE, *projection(self.records, self.selected, ["l"]))

    def plan(self, raw):
        return transaction(raw, BASE, self.records, self.selected, ["l"], self.batch)

    def test_all_intervals_closed_graph_preserves_microseconds_and_edge_identity(self):
        raw = self.export()
        self.assertEqual(raw.count(b"\n"), 4 + 6*3)
        self.assertEqual(raw.count(b"/vocab/unbounded>"), 1)
        for call in self.client.request.call_args_list[2:]:
            method, url = call.args
            self.assertEqual((method, urlsplit(url).path), ("GET", "/api/data/links/l/instances"))
            params = parse_qs(urlsplit(url).query)
            self.assertEqual(params["allIntervals"], ["true"])
            self.assertEqual(params["instanceId"], [self.a])
            self.assertNotIn("asOf", params)
        self.assertEqual(params["cursor"], ["a+/="])
        body = self.plan(raw)
        self.assertEqual(body, self.plan(b"\n".join(reversed(raw.splitlines()))))
        self.assertEqual(len(body["operations"]), 2)
        self.assertEqual(len({row["clientKey"] for row in body["links"]}), 3)
        for expected, item in zip(self.rows, sorted(body["links"], key=lambda row: row["validFrom"]), strict=True):
            self.assertEqual(item["source"], {"clientKey": "object-0"})
            self.assertEqual(item["target"], {"clientKey": "object-1"})
            self.assertEqual(item["validFrom"], expected["validFrom"])
            self.assertEqual(item.get("validTo"), expected.get("validTo"))
            self.assertNotIn("id", item)
            self.assertIn(("/edge/l/" + expected["id"]).encode(), raw)

    def test_rejects_missing_ambiguous_untyped_or_dangling_statements(self):
        raw = self.export()
        lines = raw.splitlines(keepends=True)
        for line in lines:
            if b"/edge/l/" in line:
                for invalid in (raw.replace(line, b""), raw + line):
                    with self.assertRaises(ImportFailure):
                        self.plan(invalid)
        for old, new in ((b"/link/l>", b"/link/other>"), (b"#Statement>", b"#Property>"),
                         (b"#dateTime>", b"#string>"), (b"/unbounded>", b"/unknown>"),
                         (b".123456Z", b".1234567Z"), (b".123456Z", b".123456+00:00"),
                         (b"2000-02-29", b"2000-02-30"), (b"2001-01-01", b"1999-01-01"),
                         (b"2090-12-31", b"2000-06-01"), (self.b.encode(), str(uuid4()).encode()),
                         (b"/instance/b/", b"/instance/a/"), (b"/edge/l/", b"/edge/unknown/")):
            with self.subTest(old=old), self.assertRaises(ImportFailure):
                self.plan(raw.replace(old, new, 1))
        direct = f"<{BASE}instance/a/{self.a}> <{BASE}link/l> <{BASE}instance/b/{self.b}> .\n".encode()
        with self.assertRaises(ImportFailure):
            self.plan(raw + direct)
        self.link.pop("temporal")
        with self.assertRaises(ImportFailure):
            self.plan(raw)

    def test_mixed_graph_preserves_plain_triple_and_distinct_transaction_keys(self):
        ordinary = dict(self.link, temporal=False, cardinality="N:M")
        self.records["plain"] = record("plain", "link", ordinary)
        links = ["l", "plain"]
        self.client.request.side_effect = self.objects + self.pages + [self.objects[1]]
        raw = export_facts(self.client, BASE, *projection(self.records, self.selected, links))
        self.assertIn(f"<{BASE}instance/a/{self.a}> <{BASE}link/plain> <{BASE}instance/b/{self.b}> .".encode(), raw)
        body = transaction(raw, BASE, self.records, self.selected, links, self.batch)
        plain, *intervals = body["links"]
        self.assertEqual(plain["linkId"], "plain")
        self.assertNotIn("validFrom", plain)
        self.assertEqual([edge["linkId"] for edge in intervals], ["l"]*3)
        self.assertEqual(len({edge["clientKey"] for edge in body["links"]}), 4)

    def test_conflict_groups_match_temporal_cardinality(self):
        for cardinality in ("1:1", "1:N", "N:1", "N:M"):
            for source, target in (("x", "y"), ("x", "z"), ("z", "y"), ("z", "w")):
                intervals = Intervals()
                for a, b in (("x", "y"), (source, target)):
                    intervals.add("l", cardinality, a, b, self.rows[0]["validFrom"], None)
                if ((source, target) == ("x", "y") or source == "x" and cardinality in ("1:1", "N:1")
                        or target == "y" and cardinality in ("1:1", "1:N")):
                    with self.assertRaises(ImportFailure):
                        intervals.check()
                else:
                    intervals.check()

    def test_inconsistent_responses_and_denied_pages_stop_export(self):
        for change in (dict(id=self.rows[0]["id"]), dict(validFrom=None), dict(validTo=""), dict(validTo=None),
                       dict(linkId="other"), dict(sourceId=self.b), dict(targetId=str(uuid4())),
                       dict(validFrom=self.rows[0]["validFrom"]), dict(values={"hidden": "x"})):
            page = deepcopy(self.pages[1])
            page["data"][0].update(change)
            with self.assertRaises(ImportFailure):
                self.export(self.pages[0], page)
        for page in (dict(self.pages[1], asOf="today"), dict(self.pages[1], readableFields=["x"]),
                     dict(self.pages[1], hasMore=True, nextCursor="a+/="), dict(self.pages[0], data=[])):
            with self.assertRaises(ImportFailure):
                self.export(self.pages[0], page)
        with self.assertRaises(ApiFailure):
            self.export(self.pages[0], ApiFailure(403, "denied", ""))
        self.objects[0]["data"] = []
        with self.assertRaisesRegex(ImportFailure, "权限"):
            self.export()

    def test_temporal_pages_rows_and_transaction_share_the_budgets(self):
        raw = self.export()
        for key, limit in (("MAX_PAGES", 3), ("MAX_ROWS", 4), ("MAX_BYTES", len(raw)-1)):
            with patch("tools.ontology_facts."+key, limit), self.assertRaises(ImportFailure):
                self.export()
        extra = "".join(f"<{BASE}edge/l/{uuid4()}> <{BASE}vocab/validTo> <{BASE}vocab/unbounded> .\n"
                        for _ in range(96))
        with self.assertRaisesRegex(ImportFailure, "100"):
            self.plan(raw + extra.encode())

    @patch("tools.ontology_facts.catalog")
    def test_validity_drift_rejected_on_reread(self, catalog):
        catalog.return_value = self.records
        changed = deepcopy(self.pages)
        changed[1]["data"][0]["validFrom"] = "2091-01-01T00:00:00.000001Z"
        self.client.request.side_effect = self.objects + self.pages + self.objects + changed
        with self.assertRaisesRegex(ImportFailure, "两次"):
            verified_export(self.client, "tenant", "category", BASE, self.selected, ["l"])

    def test_rejects_complex_or_unmanaged_time_links(self):
        for change in (dict(properties=[{}]), dict(ordered=True), dict(composition=True), dict(contextSchemaId="a"),
                       dict(topology="dag"), dict(storageBinding={"mode": "junction"}), dict(cardinality="")):
            with patch.dict(self.link, change):
                with self.assertRaises(ImportFailure):
                    projection(self.records, self.selected, ["l"])
                with self.assertRaises(ImportFailure):
                    export_graph(self.records, BASE)

    @unittest.skipUnless(importlib.util.find_spec("rdflib"), "install tools/ontology-requirements.txt")
    def test_definition_profile_requires_both_annotations_and_one_cardinality(self):
        from rdflib import Graph, URIRef, Literal
        from tools.ontology_check import check_graph
        from tools.ontology_import import plan_import

        graph = Graph().parse(data=export_graph(self.records, BASE), format="nt")
        node = URIRef(BASE+"link/l")
        marker, card = (URIRef(BASE+"vocab/"+name) for name in ("temporal", "temporalCardinality"))
        args = (graph, "https://target.test", "tenant", "user", "新分类", "分组", ["l"])
        for value in ("1:1", "N:1", "1:N", "N:M"):
            graph.set((node, card, Literal(value)))
            self.assertEqual(plan_import(*args)["definitions"][-1]["link"]["cardinality"], value)
        for prop, invalid in ((card, "bad"), (marker, "false")):
            original = graph.value(node, prop)
            graph.add((node, prop, Literal(invalid)))
            with self.assertRaises(ImportFailure):
                check_graph(graph)
            graph.remove((node, prop, original))
            with self.assertRaises(ImportFailure):
                check_graph(graph)
            graph.remove((node, prop, None))
            with self.assertRaises(ImportFailure):
                check_graph(graph)
            graph.add((node, prop, original))
