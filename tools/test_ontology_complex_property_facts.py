import unittest
from unittest.mock import patch
from uuid import uuid4

from tools import test_ontology_context_facts as contexts
from tools import test_ontology_properties as props
from tools.knowledge_base.client import ImportFailure
from tools.ontology_load_facts import commit, edge_counts, review
from tools.test_ontology_export import BASE


class ComplexPropertyFacts(unittest.TestCase):
    def setUp(self):
        self.f = f = props.PropertyTests()
        f.setUp()
        self.caps = dict(transactionComplexLinkProperties=True, transactionLinkProperties=True)

    def ordered(self):
        f = self.f
        f.link["ordered"] = True
        f.caps["ordered"] = True
        for page in (f.first, f.last):
            page.update(complete=True, etag="order")
        f.edge["nextEdgeId"] = f.empty["id"]
        f.empty["previousEdgeId"] = f.edge["id"]
        return f.export()

    def test_order_survives_sorted_graph_and_preserves_unset(self):
        f = self.f
        raw = self.ordered()
        self.assertIn("/order?", f.client.request.call_args.args[1])
        body = f.plan(b"".join(reversed(raw.splitlines(True))))
        first, second = body["links"]
        self.assertEqual(first["values"], f.values)
        self.assertNotIn("values", second)
        self.assertEqual(first["linkEtag"], second["linkEtag"])
        self.assertEqual(edge_counts(body, f.records),
                         dict(orderedEdges=2, complexPropertyEdges=2, propertyEdges=2, propertyValues=4, canApply=True))
        for term in [b"/vocab/ordinal>", b"/vocab/propertyCardinality>", b"/linkProperty/l/"]:
            with self.assertRaises(ImportFailure):
                f.plan(b"".join(line for line in raw.splitlines(True) if term not in line))
        with self.assertRaises(ImportFailure):
            f.plan(raw.replace(b'propertyCardinality> "1:N"', b'propertyCardinality> "N:M"'))

    def test_temporal_attributes_can_change_at_touching_boundary(self):
        f = self.f
        f.link.update(temporal=True, cardinality="1:1")
        f.edge.update(validFrom="2001-01-01T00:00:00.000001Z", validTo="2002-01-01T00:00:00.000001Z")
        f.empty.update(targetId=f.edge["targetId"], validFrom=f.edge["validTo"])
        data = f.export()
        self.assertIn("allIntervals=true", f.client.request.call_args.args[1])
        body = f.plan(data)
        early, late = sorted(body["links"], key=lambda row: row["validFrom"])
        self.assertEqual(early["target"], late["target"])
        self.assertEqual(early["values"], f.values)
        self.assertEqual(early["validTo"], late["validFrom"])
        self.assertNotIn("validTo", late)
        self.assertNotIn("values", late)
        counts = edge_counts(body, f.records)
        self.assertEqual((counts["intervals"], counts["unbounded"], counts["complexPropertyEdges"]), (2, 1, 2))
        f.empty.update(validFrom=f.edge["validFrom"])
        with self.assertRaises(ImportFailure):
            f.export()
        with self.assertRaises(ImportFailure):
            f.plan(data.replace(b'validFrom> "2002-', b'validFrom> "2001-'))

    def test_composition_requires_both_sets_of_declarations(self):
        f = self.f
        f.link.update(composition=True, requiredOwner=True, cascadeDeleteParts=True)
        raw = f.export()
        body = f.plan(raw)
        self.assertEqual(edge_counts(body, f.records)["compositionEdges"], 2)
        with self.assertRaises(ImportFailure):
            f.plan(raw.replace(b'cascadeDeleteParts> "true"', b'cascadeDeleteParts> "false"'))
        f.last.update(readableFields=f.fields[:-1])
        with self.assertRaises(ImportFailure):
            f.export()

    def test_complex_capability_and_field_checks_before_each_post(self):
        f = self.f
        raw = self.ordered()
        body = f.plan(raw)

        def run(digest=None):
            return review(f.client, "t", "u", "cat", BASE, f.selected, ["l"], f.batch, raw, digest)

        with patch("tools.ontology_load_facts.catalog", return_value=f.records):
            f.client.request.side_effect = [f.caps]
            plan = run()["plan"]
            for caps in [props.DATA_CAPS, dict(self.caps, transactionComplexLinkProperties=1),
                         dict(transactionComplexLinkProperties=True)]:
                f.client.reset_mock()
                f.client.request.side_effect = [f.caps, caps]
                with self.assertRaises(ImportFailure):
                    run(plan)
                self.assertEqual([c.args[0] for c in f.client.request.call_args_list], ["GET", "GET"])
            for bad in [dict(ordered=False), dict(temporal=True), dict(writableFields=f.fields[:-1])]:
                f.client.request.side_effect = [dict(f.caps, **bad)]
                with self.assertRaises(ImportFailure):
                    run(plan)
            f.client.request.side_effect = [f.caps, self.caps, dict(props.committed(body), replayed=True)]
            self.assertTrue(run(plan)["replayed"])

    def test_scoped_properties_require_matching_model_and_transaction_flags(self):
        f = contexts.ContextFactsTests()
        f.setUp()
        prop = dict(id=str(uuid4()), name="费用", dataType="decimal")
        f.link["properties"] = [prop]
        pages = f.pages([(0, 0, 1), (1, 1, 0)])
        for page in pages[2:]:
            page["readableFields"] = [prop["id"]]
        pages[2]["data"][0]["values"] = {prop["id"]: "9007199254740993.123456789012"}
        raw = f.export(pages)
        body = f.plan(raw)
        report = edge_counts(body, f.records)
        self.assertEqual((report["contextEdges"], report["complexPropertyEdges"], report["propertyValues"]), (2, 2, 1))
        f.client.request.side_effect = [self.caps]
        with self.assertRaisesRegex(ImportFailure, "transactionLinkContextRefs"):
            commit(f.client, body, report)
        caps = dict(linkId="l", canQuery=True, temporal=False, ordered=False, readableFields=[prop["id"]])
        with patch("tools.ontology_load_facts.catalog", return_value=f.records):
            args = (f.client, "t", "u", "cat", BASE, f.selected, ["l"], f.batch, raw, None)
            for cap in [caps, dict(caps, contextSchemaId="s")]:
                f.client.request.side_effect = [cap]
                with self.assertRaises(ImportFailure):
                    review(*args)
            f.client.request.side_effect = [dict(caps, contextSchemaId="c")]
            self.assertEqual(review(*args)["contextEdges"], 2)
            self.assertEqual(f.client.request.call_args.args[1], "/api/data/links/l/write-capabilities?contextSchemaId=c")
