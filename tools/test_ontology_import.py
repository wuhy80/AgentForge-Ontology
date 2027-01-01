import importlib.util
import io
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import Mock, patch

from tools.knowledge_base.client import ImportFailure
from tools.ontology_export import export_graph
from tools.test_ontology_export import BASE, record


@unittest.skipUnless(importlib.util.find_spec("rdflib"), "install tools/ontology-requirements.txt")
class ImportTests(unittest.TestCase):
    def setUp(self):
        self.state = {"name": "状态", "id": "state", "dataType": "string", "enumId": "e"}
        self.records = {
            "e": record("e", "enum", {"values": [{"code": "a/b", "label": "有效"}]}),
            "p": record("p", "schema", {"properties": [self.state]}),
            "c": record("c", "schema", {"baseSchemaRef": {"id": "p"}, "properties": [
                {**self.state, "inheritedFrom": "p"}, {"id": "amount", "name": "金额", "dataType": "decimal"}]}),
            "l": record("l", "link", {"sourceSchemaId": "c", "targetSchemaId": "p",
                                      "forwardName": "关联", "reverseName": "被关联"}),
        }

    def plan(self):
        from rdflib import Graph
        from tools.ontology_import import plan_import

        graph = Graph().parse(data=export_graph(self.records, BASE), format="nt")
        return plan_import(graph, "https://example.org", "tenant", "user", "目标", "导入")

    def test_plan_has_explicit_defaults_and_resolves_only_new_ids(self):
        from tools.ontology_import import digest, resolve

        plan = self.plan()
        enum, root, child, link = plan["definitions"]
        self.assertEqual(enum["enum"]["values"], [{"code": "a/b", "label": "有效"}])
        ids = {item["iri"]: str(i) for i, item in enumerate(plan["definitions"])}
        payloads = [resolve(item, ids, "category", "group") for item in plan["definitions"]]
        self.assertEqual(payloads[1]["schema"]["properties"], [
            {"name": "状态", "dataType": "string", "nullable": True, "enumId": "0"}])
        self.assertEqual(payloads[2]["schema"]["baseSchemaRef"], {"id": "1"})
        self.assertEqual(payloads[2]["schema"]["properties"], [
            {"name": "金额", "dataType": "decimal", "nullable": True, "precision": 38, "scale": 10}])
        self.assertEqual(payloads[3]["link"], {"sourceSchemaId": "2", "targetSchemaId": "1", "forwardName": "关联",
                                               "reverseName": "被关联", "cardinality": "N:M", "onDelete": "restrict"})
        self.assertNotIn(BASE, json.dumps(payloads))
        self.assertEqual(digest(plan), digest(self.plan()))
        for key in ("url", "tenant", "username", "category", "group"):
            self.assertNotEqual(digest(plan), digest({**plan, key: "other"}))
        child["schema"]["properties"][-1]["scale"] = 2
        self.assertNotEqual(digest(plan), digest(self.plan()))

    def test_abstract_import_binds_flag_without_inheriting_it(self):
        from tools.ontology_import import digest, resolve, verify_bindings

        del self.records["l"]
        legacy = self.plan()
        self.assertNotIn("abstract", legacy["definitions"][1]["schema"])
        self.records["p"]["definition"]["schema"]["abstract"] = True
        plan = self.plan()
        self.assertNotEqual(digest(plan), digest(legacy))
        enum, parent, child = plan["definitions"]
        ids = {enum["iri"]: "status", parent["iri"]: "base"}
        payload = resolve(parent, ids, "category", "group", {parent["schema"]["properties"][0]["iri"]: "field"})
        self.assertTrue(payload["schema"]["abstract"])
        self.assertNotIn("abstract", child["schema"])
        self.assertEqual(resolve(child, ids, "category", "group")["schema"]["baseSchemaRef"], {"id": "base"})
        verify_bindings(payload, payload)
        for changed in (False, "true", 1):
            with self.assertRaisesRegex(ImportFailure, "抽象"):
                verify_bindings({"schema": dict(payload["schema"], abstract=changed)}, payload)

    def test_only_abstract_import_may_lack_fields(self):
        self.records = {"p": record("p", "schema", {"properties": [], "abstract": True})}
        self.assertEqual(self.plan()["definitions"][0]["schema"]["properties"], [])
        del self.records["p"]["definition"]["schema"]["abstract"]
        with self.assertRaisesRegex(ImportFailure, "具体类"):
            self.plan()

    def test_abstract_import_rejects_link_endpoints_before_publish(self):
        for key in ("p", "c"):
            self.records[key]["definition"]["schema"]["abstract"] = True
            with self.assertRaisesRegex(ImportFailure, "抽象"):
                self.plan()
            del self.records[key]["definition"]["schema"]["abstract"]

    def test_rejects_ambiguous_inheritance_name_and_unsupported_context(self):
        self.records["l"]["definition"]["link"]["contextSchemaId"] = "p"
        with self.assertRaisesRegex(ImportFailure, "上下文"):
            self.plan()
        del self.records["l"]
        self.records["e"]["definition"]["name"] = " P "
        with self.assertRaisesRegex(ImportFailure, "名称重复"):
            self.plan()
        self.records["e"]["definition"]["name"] = "E"
        self.records["c"]["definition"]["schema"]["properties"].pop(0)
        with self.assertRaisesRegex(ImportFailure, "继承字段"):
            self.plan()

    def test_plain_cardinality_roundtrip_and_legacy_projection(self):
        from rdflib import Graph
        from tools.ontology_diff import compare, definitions

        def project():
            return definitions(Graph().parse(data=export_graph(self.records, BASE), format="nt"))

        legacy = project()
        self.assertNotIn("cardinality", legacy["l"])
        for card in ("1:1", "1:N", "N:1", "N:M"):
            self.records["l"]["definition"]["link"]["cardinality"] = card
            current = project()
            self.assertEqual(current["l"]["cardinality"], card)
            self.assertEqual(self.plan()["definitions"][-1]["link"]["cardinality"], card)
            self.assertEqual(compare(current, legacy)["changed"][0]["changes"],
                             [dict(path=["cardinality"], source=card, target=None)])
        self.records["l"]["definition"]["link"]["cardinality"] = "1:M"
        with self.assertRaisesRegex(ImportFailure, "基数"):
            self.plan()

    def test_plain_cardinality_requires_one_declared_plain_value(self):
        from rdflib import Graph, Literal, URIRef
        from rdflib.namespace import OWL, RDF
        from tools.ontology_check import check_graph

        self.records["l"]["definition"]["link"]["cardinality"] = "1:N"
        graph = Graph().parse(data=export_graph(self.records, BASE), format="nt")
        link, card = URIRef(BASE + "link/l"), URIRef(BASE + "vocab/cardinality")
        declaration = (card, RDF.type, OWL.AnnotationProperty)
        for invalid in (Literal("1:M"), Literal(""), Literal("1:N", lang="en"), URIRef(BASE)):
            graph.set((link, card, invalid))
            with self.assertRaises(ImportFailure):
                check_graph(graph)
        graph.set((link, card, Literal("1:N")))
        graph.add((link, card, Literal("N:M")))
        with self.assertRaises(ImportFailure):
            check_graph(graph)
        graph.remove((link, card, None))
        with self.assertRaisesRegex(ImportFailure, "缺少所属"):
            check_graph(graph)
        graph.remove(declaration)
        graph.add((link, card, Literal("1:N")))
        with self.assertRaisesRegex(ImportFailure, "基数"):
            check_graph(graph)

    def test_rejects_oversize_families_before_writing(self):
        for number in range(31):
            key = f"extra-{number}"
            self.records[key] = record(key, "schema", {"baseSchemaRef": {"id": "p"},
                                       "properties": [{**self.state, "inheritedFrom": "p"}]})
        with self.assertRaisesRegex(ImportFailure, "继承族"):
            self.plan()

    def test_preview_and_wrong_digest_do_not_login_or_write(self):
        from tools.ontology_import import main

        with tempfile.TemporaryDirectory() as directory, patch("tools.ontology_import.Client.login") as login:
            source, receipt = Path(directory) / "graph.nt", Path(directory) / "result.jsonl"
            source.write_bytes(export_graph(self.records, BASE))
            args = ["import", str(source), "--url", "https://example.org", "--tenant", "tenant",
                    "--username", "user", "--category-name", "目标", "--group-name", "导入"]
            with patch("sys.argv", args), patch("sys.stdout", new_callable=io.StringIO) as stdout:
                self.assertEqual(main(), 0)
            confirmation = json.loads(stdout.getvalue())["sha256"]
            self.state["name"] = "新名称"
            source.write_bytes(export_graph(self.records, BASE))
            with patch("sys.argv", args + ["--apply", confirmation, "--receipt", str(receipt)]), patch("sys.stderr"):
                self.assertEqual(main(), 1)
            login.assert_not_called()
            self.assertFalse(receipt.exists())

    def test_drift_stops_before_dependents_and_retains_draft_receipt(self):
        from tools.ontology_import import publish

        plan = self.plan()
        client, receipt = Mock(), io.StringIO()
        enum = {"tenantId": "tenant", "name": "e", "kind": "enum", "categoryId": "cat", "groupId": "g", "id": "new"}
        client.request.side_effect = [
            {"tenantId": "tenant", "id": "cat", "name": "目标"},
            {"tenantId": "tenant", "id": "g", "categoryId": "cat", "name": "导入"},
            {"definition": enum, "status": "draft", "etag": "original"},
            {},
            {"status": "succeeded", "tenantId": "tenant", "definitionId": "new"},
            {"definition": enum, "status": "active", "etag": "changed"},
        ]
        with self.assertRaisesRegex(ImportFailure, "当前定义"):
            publish(client, plan, receipt)
        self.assertEqual(client.request.call_args_list[4].kwargs, {"etag": "original"})
        self.assertEqual(json.loads(receipt.getvalue().splitlines()[-1])["stage"], "draft")


if __name__ == "__main__":
    unittest.main()
