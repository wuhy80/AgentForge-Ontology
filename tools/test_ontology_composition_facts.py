import unittest
from unittest.mock import Mock, patch
from uuid import uuid4

from tools.knowledge_base.client import ImportFailure
from tools.ontology_facts import export_facts, projection
from tools.ontology_load_facts import commit, review, transaction
from tools.test_ontology_export import BASE, record
from tools.test_ontology_properties import committed


class CompositionFactsTests(unittest.TestCase):
    def setUp(self):
        model = dict(mode="schema_2_db", storageLayout="single",
                     properties=[dict(id="f", name="名称", dataType="string")])
        self.link = dict(sourceSchemaId="a", targetSchemaId="b", composition=True,
                         requiredOwner=True, cascadeDeleteParts=True, cardinality="1:N",
                         onDelete="restrict", storageBinding={"mode": "managed"})
        self.records = {s: record(s, "schema", model) for s in ("a", "b")}
        self.records["l"] = record("l", "link", self.link)
        self.selections = [["a", "f"], ["b", "f"]]
        self.client = Mock(base_url="https://example.test")
        self.batch, self.a, self.b = (str(uuid4()) for _ in range(3))
        self.caps = dict(linkId="l", temporal=False, ordered=False, canQuery=True, readableFields=[],
                         canCreate=True, writableFields=[])
        self.edge = dict(id=str(uuid4()), linkId="l", sourceId=self.a, targetId=self.b, etag="e")

    def export(self, links=("l",), **overrides):
        pages = [dict(data=[dict(schemaId=s, id=i, values={"f": s})], hasMore=False)
                 for s, i in (("a", self.a), ("b", self.b))]
        for key in links:
            pages.append(dict(data=overrides.get(key, [self.edge]), readableFields=[], hasMore=False))
        self.client.request.side_effect = pages
        return export_facts(self.client, BASE, *projection(self.records, self.selections, links))

    def plan(self, raw, links=("l",)):
        return transaction(raw, BASE, self.records, self.selections, links, self.batch)

    def test_complete_roundtrip_and_switches(self):
        for card in ("1:1", "1:N"):
            for required in (True, False):
                for cascade in (True, False):
                    self.link.update(requiredOwner=required, cascadeDeleteParts=cascade, cardinality=card)
                    raw = self.export()
                    self.assertEqual(raw.count(b"/edge/"), 8)
                    self.assertIn(b'/vocab/composition> "true"^^', raw)
                    self.assertNotIn("allIntervals", self.client.request.call_args.args[1])
                    body = self.plan(raw)
                    self.assertEqual(len(body["links"]), 1)
                    self.assertEqual(set(body["links"][0]), {"clientKey", "source", "target", "linkId"})
                    for term, value in (("requiredOwner", required), ("cascadeDeleteParts", cascade)):
                        token = f'/vocab/{term}> "{str(value).lower()}"'.encode()
                        self.assertIn(token, raw)
                        with self.assertRaises(ImportFailure):
                            self.plan(raw.replace(token, token.replace(str(value).lower().encode(),
                                                                       str(not value).lower().encode())))
                    with self.assertRaises(ImportFailure):
                        self.plan(raw.replace(b"/vocab/composition>", b"/vocab/validFrom>"))

    def test_ownership_is_shared_and_id_is_scoped_to_schema(self):
        self.records["p"] = record("p", "link", dict(self.link, requiredOwner=False))
        alt = dict(self.edge, id=str(uuid4()), linkId="p")
        self.assertEqual(len(self.plan(self.export(("p",), p=[alt]), ("p",))["links"]), 1)
        with self.assertRaises(ImportFailure):
            self.export(("l", "p"), p=[alt])
        with self.assertRaises(ImportFailure):
            self.plan(self.export(("p",), p=[]), ("p",))
        with self.assertRaises(ImportFailure):
            self.export(l=[])
        self.b = self.a
        self.edge.update(targetId=self.b)
        self.assertEqual(len(self.plan(self.export())["links"]), 1)

    def test_no_cross_link_cycle_or_double_ownership_on_import(self):
        raw = self.export()
        for cycle in (True, False):
            self.records["p"] = record("p", "link", dict(self.link, requiredOwner=False,
                sourceSchemaId="b" if cycle else "a", targetSchemaId="a" if cycle else "b"))
            alt = dict(self.edge, id=str(uuid4()), linkId="p", sourceId=self.b if cycle else self.a,
                       targetId=self.a if cycle else self.b)
            with self.assertRaises(ImportFailure):
                self.export(("l", "p"), p=[alt])
            merged = sorted(set(raw.splitlines(keepends=True)+self.export(("p",), p=[alt]).splitlines(keepends=True)))
            with self.assertRaises(ImportFailure):
                self.plan(b"".join(merged), ("l", "p"))

    def test_incomplete_and_malformed_rejected(self):
        raw = self.export()
        nodes = b"".join(line for line in raw.splitlines(keepends=True) if b"/edge/" not in line)
        for links in [[], ["l"]]:
            with self.assertRaises(ImportFailure):
                self.plan(nodes, links)
        for attrs in [dict(contextId=self.a), dict(values={}), dict(validTo=""), dict(targetId=str(uuid4()))]:
            with self.assertRaises(ImportFailure):
                self.export(l=[dict(self.edge, **attrs)])
        for flag in ("composition", "requiredOwner", "cascadeDeleteParts"):
            with patch.dict(self.link, {flag: 1}), self.assertRaises(ImportFailure):
                self.plan(raw)
        self.link.clear()
        self.link.update(sourceSchemaId="a", targetSchemaId="b", storageBinding={"mode": "managed"})
        with self.assertRaises(ImportFailure):
            self.plan(raw)

    @patch("tools.ontology_load_facts.catalog")
    def test_check_grants_replay_and_edge_identity(self, catalog):
        catalog.return_value = self.records
        raw = self.export()
        body = self.plan(raw)
        args = (self.client, "tenant", "u", "category", BASE, self.selections, ["l"], self.batch, raw)
        self.client.request.side_effect = [self.caps]
        report = review(*args, None)
        self.assertEqual(report["compositionEdges"], 1)
        self.client.request.side_effect = [dict(self.caps, canCreate=False)]
        with self.assertRaises(ImportFailure):
            review(*args, report["plan"])
        self.client.request.side_effect = [self.caps, dict(committed(body), replayed=True)]
        self.assertTrue(review(*args, report["plan"])["replayed"])
        receipt = committed(body)
        receipt["linkResults"][0]["instance"]["sourceId"] = self.a
        self.client.request.side_effect = [receipt]
        with self.assertRaises(ImportFailure):
            commit(self.client, body, report)
