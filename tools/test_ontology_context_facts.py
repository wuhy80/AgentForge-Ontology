import unittest
from unittest.mock import Mock, patch
from urllib.parse import parse_qs, urlsplit
from uuid import uuid4

from tools.knowledge_base.client import ImportFailure
from tools.ontology_facts import export_facts, projection
from tools.ontology_load_facts import commit, review, transaction
from tools.test_ontology_export import BASE, record
from tools.test_ontology_properties import committed


class ContextFactsTests(unittest.TestCase):
    def setUp(self):
        model = dict(mode="schema_2_db", storageLayout="single",
                     properties=[dict(id="f", name="编号", dataType="string")])
        self.link = dict(sourceSchemaId="s", targetSchemaId="s", topology="tree", cardinality="1:N",
                         contextSchemaId="c", forwardName="下级", reverseName="上级", onDelete="restrict",
                         storageBinding={"mode": "managed"})
        self.records = {s: record(s, "schema", model) for s in ("s", "c")}
        self.records["l"] = record("l", "link", self.link)
        self.selected = [["s", "f"], ["c", "f"]]
        self.batch = str(uuid4())
        self.client = Mock(base_url="https://example.test")
        self.nodes = [str(uuid4()) for _ in range(3)]
        self.contexts = [str(uuid4()) for _ in range(2)]

    def pages(self, triples):
        pages = [dict(hasMore=False, data=[dict(schemaId=s, id=i, values={"f": i}) for i in ids])
                 for s, ids in (("s", self.nodes), ("c", self.contexts))]
        for n, scope in enumerate(self.contexts):
            for a, anchor in enumerate(self.nodes):
                rows = [dict(id=str(uuid4()), etag="e", linkId="l", sourceId=anchor, targetId=self.nodes[b],
                             contextId=scope) for c, src, b in triples if (c, src) == (n, a)]
                for i, row in enumerate(rows[:-1]):
                    pages.append(dict(readableFields=[], data=[row], hasMore=True, nextCursor=str(i)))
                pages.append(dict(readableFields=[], data=rows[-1:], hasMore=False))
        return pages

    def export(self, pages):
        self.client.request.side_effect = pages
        return export_facts(self.client, BASE, *projection(self.records, self.selected, ["l"]))

    def plan(self, raw):
        return transaction(raw, BASE, self.records, self.selected, ["l"], self.batch)

    def test_context_pagination_and_local_graphs(self):
        for topology, cardinality in (("tree", "1:N"), ("dag", "N:M")):
            self.link.update(topology=topology, cardinality=cardinality)
            self.client.reset_mock()
            raw = self.export(self.pages([(0, 0, 1), (0, 0, 2), (1, 1, 0), (1, 0, 2)]))
            self.assertEqual(raw.count(b"/vocab/context>"), 4)
            self.assertEqual(len(raw.splitlines()), 5 * 2 + 4 * 7)
            query = parse_qs(urlsplit(self.client.request.call_args_list[3].args[1]).query)
            self.assertEqual(query, dict(instanceId=self.nodes[:1], contextId=self.contexts[:1],
                                         direction=["out"], limit=["100"], cursor=["0"]))
            body = self.plan(raw)
            contexts = {item["contextRef"]["clientKey"] for item in body["links"]}
            self.assertEqual(contexts, {op["clientKey"] for op in body["operations"] if op["schemaId"] == "c"})
            self.assertEqual(len(contexts), 2)

    def test_single_scope_rejects_cycles_and_cardinality_violations(self):
        for pair in [(1, 0), (2, 1), (0, 1)]:
            with self.assertRaises(ImportFailure):
                self.export(self.pages([(0, 0, 1), (0, *pair)]))
            raw = self.export(self.pages([(0, 0, 1), (1, *pair)]))
            bad = b"".join(line.replace(self.contexts[1].encode(), self.contexts[0].encode())
                           if b"/vocab/context>" in line else line for line in raw.splitlines(True))
            with self.assertRaises(ImportFailure):
                self.plan(bad)

    def test_context_must_be_selected_and_closed(self):
        with self.assertRaises(ImportFailure):
            projection(self.records, self.selected[:1], ["l"])
        raw = self.export(self.pages([(0, 0, 1)]))
        line = next(line for line in raw.splitlines(True) if b"/vocab/context>" in line)
        for target in ["s/" + self.nodes[0], "c/" + str(uuid4())]:
            changed = line.replace(("c/" + self.contexts[0]).encode(), target.encode())
            with self.assertRaises(ImportFailure):
                self.plan(raw.replace(line, changed))
        with self.assertRaises(ImportFailure):
            self.plan(raw.replace(line, b""))
        self.link.pop("contextSchemaId")
        with self.assertRaises(ImportFailure):
            self.plan(raw)
        self.assertNotIn("contextRef", self.plan(raw.replace(line, b""))["links"][0])

    def test_bad_pages_and_budget_fail_closed(self):
        for bad in [dict(data=[], hasMore=True), dict(data=[], hasMore=False), ImportFailure("无权")]:
            pages = self.pages([])
            pages[1] = bad
            with self.assertRaises(ImportFailure):
                self.export(pages)
        for value in [None, self.contexts[1]]:
            pages = self.pages([(0, 0, 1)])
            pages[2]["data"][0]["contextId"] = value
            with self.assertRaises(ImportFailure):
                self.export(pages)
        self.client.reset_mock()
        with patch("tools.ontology_facts.MAX_PAGES", 7), self.assertRaises(ImportFailure):
            self.export(self.pages([]))
        self.assertEqual(self.client.request.call_count, 2)

    def test_capabilities_and_receipt_scope(self):
        raw = self.export(self.pages([(0, 0, 1)]))
        body = self.plan(raw)
        with patch("tools.ontology_load_facts.catalog", return_value=self.records):
            report = review(self.client, "tenant", "user", "category", BASE, self.selected, ["l"], self.batch, raw, None)
        self.assertEqual((report["contextEdges"], report["treeEdges"]), (1, 1))
        enabled = dict(transactionLinkContextRefs=True)
        for caps in [{}, dict(transactionLinkContextRefs=1), dict(transactionLinkProperties=True)]:
            self.client.reset_mock()
            self.client.request.side_effect = [caps]
            with self.assertRaises(ImportFailure):
                commit(self.client, body, report)
            self.client.request.assert_called_once_with("GET", "/api/data/capabilities")
        mixed = dict(body, links=body["links"] + [dict(linkEtag="e")])
        self.client.request.side_effect = [enabled]
        with self.assertRaisesRegex(ImportFailure, "transactionLinkProperties"):
            commit(self.client, mixed, report)
        receipt = dict(committed(body), replayed=True)
        edge = receipt["linkResults"][0]["instance"]
        for bad in [{}, dict(contextId=edge["sourceId"])]:
            edge.update(bad)
            self.client.request.side_effect = [enabled, receipt]
            with self.assertRaises(ImportFailure):
                commit(self.client, body, report)
        key = body["links"][0]["contextRef"]["clientKey"]
        edge["contextId"] = next(row["id"] for row in receipt["results"] if row["clientKey"] == key)
        self.client.request.side_effect = [enabled, receipt]
        self.assertTrue(commit(self.client, body, report)["replayed"])
