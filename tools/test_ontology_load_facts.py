import unittest
from unittest.mock import Mock, patch
from uuid import uuid4

from tools.knowledge_base.client import ImportFailure
from tools.ontology_facts import export_facts, projection
from tools.ontology_load_facts import LIMIT, review, transaction
from tools.test_ontology_export import BASE, record


class ImportFactTests(unittest.TestCase):
    def setUp(self):
        self.batch = str(uuid4())
        common = dict(mode="schema_2_db", storageLayout="single")
        self.records = {
            "a": record("a", "schema", dict(common, properties=[dict(id="name", dataType="string", required=True)])),
            "b": record("b", "schema", dict(common, properties=[dict(id="amount", dataType="decimal"),
                                                               dict(id="flag", dataType="boolean")])),
            "l": record("l", "link", dict(sourceSchemaId="a", targetSchemaId="b", storageBinding={"mode": "managed"})),
        }
        self.selection = [["a", "name"], ["b", "amount", "flag"]]
        self.client = Mock(base_url="https://local.test")
        a = dict(id=str(uuid4()), schemaId="a", values={"name": '条目\n"一"'})
        b = dict(id=str(uuid4()), schemaId="b", values={"amount": "9007199254740993.000", "flag": False})
        self.client.request.side_effect = [dict(data=[item], hasMore=False) for item in (a, b, b)]
        self.raw = export_facts(self.client, BASE, *projection(self.records, self.selection, ["l"]))
        self.client.reset_mock(side_effect=True)

    def plan(self, raw):
        return transaction(raw, BASE, self.records, self.selection, ["l"], self.batch)

    def test_same_export_fresh_ids_exact_types_and_local_endpoints(self):
        body = self.plan(self.raw)
        a, b = body["operations"]
        self.assertNotIn("id", a)
        self.assertEqual(a["values"], {"name": '条目\n"一"'})
        self.assertEqual(b["values"], {"amount": "9007199254740993.000", "flag": False})
        self.assertEqual(body["links"][0]["source"], {"clientKey": a["clientKey"]})
        self.assertEqual(body["links"][0]["target"], {"clientKey": b["clientKey"]})
        self.assertEqual(body, self.plan(b"\n".join(reversed(self.raw.splitlines()))))

    def test_unknown_field_bad_type_duplicate_missing_or_dangling(self):
        for raw in (self.raw.replace(b"/name>", b"/unknown>"), self.raw.replace(b"#decimal>", b"#double>"),
                    self.raw + self.raw, self.raw.replace(b"/link/l>", b"/link/other>"),
                    self.raw.replace(b"/instance/b/", b"/instance/a/", 1),
                    b"\n".join(line for line in self.raw.splitlines() if b"/name>" not in line),
                    b"\n".join(line for line in self.raw.splitlines() if b"instance/b/" not in line.split(b" ")[0])):
            with self.assertRaises(ImportFailure):
                self.plan(raw)

    def test_budget_and_storage(self):
        with self.assertRaises(ImportFailure):
            self.plan(b"x" * (LIMIT+1))
        graph = "".join(f"<{BASE}instance/b/{uuid4()}> <http://www.w3.org/1999/02/22-rdf-syntax-ns#type> <{BASE}schema/b> .\n"
                        for _ in range(101))
        with self.assertRaisesRegex(ImportFailure, "100"):
            self.plan(graph.encode())
        self.records["a"]["definition"]["schema"]["storageBinding"] = {"table": "external"}
        with self.assertRaises(ImportFailure):
            self.plan(self.raw)

    @patch("tools.ontology_load_facts.catalog")
    def test_digest_binds_user_data_batch_and_definitions(self, catalog):
        catalog.return_value = self.records

        def run(apply=None, who="owner", data=None):
            return review(self.client, "tenant", who, "category", BASE, self.selection, ["l"],
                          self.batch, data or self.raw, apply)

        digest = run()["plan"]
        with self.assertRaises(ImportFailure):
            run(digest, "other")
        with self.assertRaises(ImportFailure):
            run(digest, data=self.raw.replace(b".000", b".001"))
        self.records["l"]["etag"] = "changed"
        with self.assertRaises(ImportFailure):
            run(digest)
        digest = run()["plan"]
        self.batch = str(uuid4())
        with self.assertRaises(ImportFailure):
            run(digest)
        self.client.request.assert_not_called()
        digest = run()["plan"]
        self.client.request.return_value = {"status": "committed", "committed": True, "atomic": True}
        with self.assertRaises((ImportFailure, KeyError)):
            run(digest)
        self.client.request.return_value.update(results=[{"clientKey": "object-0"}, {"clientKey": "object-1"}],
                                                linkResults=[{"clientKey": "edge-0"}], replayed=True)
        self.assertTrue(run(digest)["replayed"])
        self.client.request.assert_called_with("POST", "/api/data/transactions", self.plan(self.raw))
