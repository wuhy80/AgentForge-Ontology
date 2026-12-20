import unittest
from unittest.mock import Mock, patch
from urllib.parse import parse_qs, urlsplit
from uuid import uuid4

from tools.knowledge_base.client import ImportFailure
from tools.ontology_facts import export_facts, projection
from tools.ontology_load_facts import commit, review, transaction
from tools.ontology_topology import TopologyGraphs
from tools.test_ontology_export import BASE, record
from tools.test_ontology_properties import committed


class TopologyFactsTests(unittest.TestCase):
    def setUp(self):
        model = dict(mode="schema_2_db", storageLayout="single",
                     properties=[dict(id="f", name="编号", dataType="string")])
        self.link = dict(sourceSchemaId="s", targetSchemaId="s", topology="tree", cardinality="1:N",
                         forwardName="下级", reverseName="上级", onDelete="restrict", storageBinding={"mode": "managed"})
        self.records = {"s": record("s", "schema", model), "l": record("l", "link", self.link)}
        self.selected = [["s", "f"]]
        self.batch = str(uuid4())
        self.client = Mock(base_url="https://example.test")
        self.ids = [str(uuid4()) for _ in range(4)]
        self.caps = dict(linkId="l", temporal=False, ordered=False, canQuery=True, readableFields=[],
                         canCreate=True, writableFields=[])

    def export(self, pairs, **extra):
        rows = [dict(schemaId="s", id=i, values={"f": str(n)}) for n, i in enumerate(self.ids)]
        pages = [dict(data=rows, hasMore=False)]
        for n, anchor in enumerate(self.ids):
            edges = [dict(dict(id=str(uuid4()), linkId="l", etag="e", sourceId=anchor, targetId=self.ids[b]), **extra)
                     for a, b in pairs if a == n]
            pages.extend(dict(readableFields=[], data=[row], hasMore=True, nextCursor=str(i))
                         for i, row in enumerate(edges[:-1]))
            pages.append(dict(readableFields=[], data=edges[-1:], hasMore=False))
        self.client.request.side_effect = pages
        return export_facts(self.client, BASE, *projection(self.records, self.selected, ["l"]))

    def plan(self, data):
        return transaction(data, BASE, self.records, self.selected, ["l"], self.batch)

    def test_paged_tree_and_shared_descendant(self):
        data = self.export([(0, 1), (0, 2)])
        self.assertEqual(data.count(b"/vocab/topology>"), 2)
        self.assertEqual(data.count(b"/vocab/topologyCardinality>"), 2)
        self.assertEqual(self.client.request.call_count, 6)
        params = parse_qs(urlsplit(self.client.request.call_args_list[2].args[1]).query)
        self.assertEqual(params, dict(instanceId=self.ids[:1], cursor=["0"], direction=["out"], limit=["100"]))
        body = self.plan(data)
        self.assertEqual(len(body["links"]), 2)
        for edge in body["links"]:
            self.assertEqual(set(edge), {"clientKey", "source", "target", "linkId"})
        self.link.update(topology="dag", cardinality="N:M")
        dag = self.export([(0, 1), (0, 2), (1, 3), (2, 3)])
        self.assertEqual(len(self.plan(dag)["links"]), 4)
        with self.assertRaises(ImportFailure):
            self.plan(data)

    def test_both_directions_reject_violations(self):
        for topology, cardinality, pairs in [
                ("tree", "1:N", [(0, 1), (2, 1)]), ("tree", "1:1", [(0, 1), (0, 2)]),
                ("dag", "N:1", [(0, 1), (0, 2)]), ("dag", "N:M", [(0, 1), (0, 1)]),
                ("dag", "N:M", [(0, 0)]), ("tree", "1:N", [(0, 1), (1, 2), (2, 0)])]:
            self.link.update(topology=topology, cardinality=cardinality)
            with self.subTest(topology=topology, pairs=pairs):
                with self.assertRaises(ImportFailure):
                    self.export(pairs)
                lines = set()
                for pair in pairs:
                    raw = self.export([pair] if pair[0] != pair[1] else [(0, 1)])
                    for line in raw.splitlines(keepends=True):
                        if pair[0] == pair[1] and b"#object>" in line:
                            line = line.replace(self.ids[1].encode(), self.ids[0].encode())
                        lines.add(line)
                with self.assertRaises(ImportFailure):
                    self.plan(b"".join(sorted(lines)))

    def test_strict_shape_and_direct_triple_rejected(self):
        data = self.export([(0, 1)])
        direct = f"<{BASE}instance/s/{self.ids[0]}> <{BASE}link/l> <{BASE}instance/s/{self.ids[1]}> .".encode()
        for invalid in [data.replace(b'"tree"', b'"dag"'), data.replace(b'"1:N"', b'"1:1"'),
                        data.replace(b"topologyCardinality", b"propertyCardinality"),
                        data.replace(b"#string>", b"#boolean>"), self.export([]) + direct]:
            with self.assertRaises(ImportFailure):
                self.plan(invalid)
        for extra in [dict(contextId=str(uuid4())), dict(values={}), dict(validFrom=""), dict(position=1),
                      dict(targetId=str(uuid4())), dict(sourceId=self.ids[2])]:
            with self.assertRaises(ImportFailure):
                self.export([(0, 1)], **extra)
        self.link.pop("topology")
        with self.assertRaises(ImportFailure):
            self.plan(data)

    def test_permissions_plan_and_receipt(self):
        raw = self.export([(0, 1), (1, 2)])
        body = self.plan(raw)

        def run(digest=None):
            return review(self.client, "tenant", "user", "category", BASE, self.selected, ["l"], self.batch, raw, digest)

        with patch("tools.ontology_load_facts.catalog", return_value=self.records):
            self.client.request.side_effect = [self.caps]
            report = run()
            self.assertEqual((report["treeEdges"], report["dagEdges"]), (2, 0))
            self.client.request.side_effect = [dict(self.caps, canCreate=False)]
            with self.assertRaises(ImportFailure):
                run(report["plan"])
            self.client.request.side_effect = [self.caps, committed(body)]
            self.assertTrue(run(report["plan"])["committed"])
            receipt = committed(body)
            receipt["linkResults"][0]["instance"]["targetId"] = self.ids[3]
            self.client.request.side_effect = [receipt]
            with self.assertRaises(ImportFailure):
                commit(self.client, body, report)

    def test_deep_and_disconnected_topologies_scoped_to_link(self):
        graphs = TopologyGraphs()
        for n in range(1700):
            graphs.add("left", n, n + 1)
            graphs.add("right", n + 1, n)
        graphs.add("left", 1800, 1801)
        graphs.check()
