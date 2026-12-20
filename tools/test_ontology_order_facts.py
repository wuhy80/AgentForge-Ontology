import unittest
from copy import deepcopy
from unittest.mock import Mock, patch
from urllib.parse import parse_qs, urlsplit
from uuid import uuid4

from tools.knowledge_base.client import ImportFailure
from tools.ontology_facts import export_facts, projection
from tools.ontology_load_facts import review, transaction
from tools.test_ontology_export import BASE, record
from tools.test_ontology_properties import committed


class OrderedFactsTests(unittest.TestCase):
    def setUp(self):
        model = dict(mode="schema_2_db", storageLayout="single",
                     properties=[dict(id="f", name="编号", dataType="string")])
        self.link = dict(sourceSchemaId="s", targetSchemaId="t", ordered=True, cardinality="N:M",
                         onDelete="restrict", storageBinding={"mode": "managed"})
        self.records = {s: record(s, "schema", model) for s in ("s", "t")}
        self.records["l"] = record("l", "link", self.link)
        self.selected = [["s", "f"], ["t", "f"]]
        self.batch = str(uuid4())
        self.client = Mock(base_url="https://example.test")
        a, b, c, d = [str(uuid4()) for _ in range(4)]
        self.a = a
        self.pages = [dict(data=[dict(schemaId=schema, id=i, values={"f": name}) for i, name in rows],
                           hasMore=False) for schema, rows in (("s", [(a, "a"), (b, "b")]), ("t", [(c, "c"), (d, "d")]))]
        first, last = sorted([str(uuid4()), str(uuid4())], reverse=True)

        def edge(key, source, target, **extra):
            return dict(id=key, linkId="l", sourceId=source, targetId=target, etag="e", **extra)

        for tag, item in [("a", edge(first, a, d, nextEdgeId=last)),
                          ("a", edge(last, a, c, previousEdgeId=first)), ("b", edge(str(uuid4()), b, c))]:
            self.pages.append(dict(data=[item], hasMore=False, complete=True, etag=tag, readableFields=[]))
        self.pages[2].update(hasMore=True, nextCursor="cursor")

    def export(self, pages=None):
        self.client.request.side_effect = pages or self.pages
        return export_facts(self.client, BASE, *projection(self.records, self.selected, ["l"]))

    def plan(self, raw):
        return transaction(raw, BASE, self.records, self.selected, ["l"], self.batch)

    def test_scope_order_ignores_edge_ids_and_line_order(self):
        raw = self.export()
        self.assertEqual(raw.count(b"/edge/"), 21)
        self.assertEqual(raw.count(b'/vocab/ordinal> "1"^^'), 2)
        path = urlsplit(self.client.request.call_args_list[3].args[1])
        self.assertEqual(path.path, "/api/data/links/l/order")
        self.assertEqual(parse_qs(path.query), dict(direction=["asc"], sourceId=[self.a], limit=["100"], cursor=["cursor"]))
        body = self.plan(raw)
        self.assertEqual(self.plan(b"".join(reversed(raw.splitlines(keepends=True)))), body)
        nodes = {op["clientKey"]: op["values"]["f"] for op in body["operations"]}
        targets = {"a": [], "b": []}
        for i, edge in enumerate(body["links"]):
            self.assertEqual(set(edge), {"linkId", "clientKey", "source", "target"})
            self.assertEqual(edge["clientKey"], f"edge-{i}")
            targets[nodes[edge["source"]["clientKey"]]].append(nodes[edge["target"]["clientKey"]])
        self.assertEqual(targets, {"a": ["d", "c"], "b": ["c"]})

    def test_mixed_transaction_preserves_order_and_composition_constraints(self):
        first, _, shared = [page["data"][0] for page in self.pages[2:]]
        self.records["c"] = record("c", "link", dict(self.link, ordered=False, composition=True,
                                                      requiredOwner=True, cardinality="1:N"))
        self.records["plain"] = record("plain", "link", dict(self.link, ordered=False))
        pages = deepcopy(self.pages)
        owners = [dict(id=str(uuid4()), etag="e", linkId="c", sourceId=edge["sourceId"],
                       targetId=edge["targetId"]) for edge in (first, shared)]
        pages.extend(dict(data=[item], readableFields=[], hasMore=False) for item in owners)
        pages.extend([dict(data=[self.pages[1]["data"][0]], hasMore=False), dict(data=[], hasMore=False)])
        self.client.request.side_effect = pages
        links = ["l", "c", "plain"]
        raw = export_facts(self.client, BASE, *projection(self.records, self.selected, links))
        body = transaction(raw, BASE, self.records, self.selected, links, self.batch)
        self.assertEqual([e["clientKey"] for e in body["links"]], [f"edge-{i}" for i in range(6)])
        self.assertEqual([e["linkId"] for e in body["links"]], ["plain", "c", "c", "l", "l", "l"])
        broken = b"".join(line for line in raw.splitlines(keepends=True) if owners[1]["id"].encode() not in line)
        with self.assertRaisesRegex(ImportFailure, "强制归属"):
            transaction(broken, BASE, self.records, self.selected, links, self.batch)

    def test_partial_changed_and_disconnected_pages_fail_closed(self):
        for i, key, value in [(2, "complete", False), (3, "etag", "other"), (4, "etag", ""),
                              (2, "previousEdgeId", str(uuid4())), (3, "previousEdgeId", None),
                              (3, "nextEdgeId", str(uuid4())), (2, "nextEdgeId", str(uuid4())),
                              (4, "nextEdgeId", None), (4, "targetId", str(uuid4())), (4, "values", {})]:
            pages = deepcopy(self.pages)
            target = pages[i] if key in ("complete", "etag") else pages[i]["data"][0]
            target[key] = value
            with self.subTest(key=key, page=i), self.assertRaises(ImportFailure):
                self.export(pages)
        self.pages[3]["data"].clear()
        with self.assertRaises(ImportFailure):
            self.export()

    def test_bad_flags_and_noncontiguous_or_noncanonical_ordinals(self):
        raw = self.export()
        ordinal = b'/vocab/ordinal> "2"'
        self.assertIn(ordinal, raw)
        for n in [b"0", b"1", b"02", b"3", b"-1", b"1001", b"99999999999999999999999"]:
            with self.assertRaises(ImportFailure):
                self.plan(raw.replace(ordinal, ordinal.replace(b"2", n)))
        for old, new in [(b"#long>", b"#string>"), (b'"true"', b'"false"'),
                         (b"orderedCardinality", b"topologyCardinality"), (b'"N:M"', b'"1:N"')]:
            with self.assertRaises(ImportFailure):
                self.plan(raw.replace(old, new))
        self.link["cardinality"] = "1:N"
        with self.assertRaises(ImportFailure):
            self.export()

    @patch("tools.ontology_load_facts.catalog")
    def test_current_ordered_capabilities_required(self, catalog):
        catalog.return_value = self.records
        raw = self.export()
        body = self.plan(raw)
        args = (self.client, "tenant", "u", "category", BASE, self.selected, ["l"], self.batch, raw)
        caps = dict(linkId="l", temporal=False, ordered=True, canQuery=True, readableFields=[],
                    canCreate=True, writableFields=[])
        self.client.request.side_effect = [caps]
        preview = review(*args, None)
        self.assertEqual(preview["orderedEdges"], 3)
        for denied in [dict(caps, ordered=False), dict(caps, canQuery=False), dict(caps, canCreate=False)]:
            self.client.request.side_effect = [denied]
            with self.assertRaises(ImportFailure):
                review(*args, preview["plan"])
        self.client.request.side_effect = [caps, committed(body)]
        self.assertTrue(review(*args, preview["plan"])["committed"])
