import importlib.util
import io
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch
from uuid import uuid4

from tools.knowledge_base.client import ImportFailure
from tools.ontology_export import export_graph
from tools.test_ontology_export import BASE, record


def catalog():
    status, root, child, link, field = [str(uuid4()) for _ in range(5)]
    prop = dict(id=field, name="状态", dataType="string", enumId=status)
    return {
        status: record(status, "enum", {"values": [{"code": "a/b", "label": "可借"}]}, name="借阅状态"),
        root: record(root, "schema", {"properties": [prop]}, name="馆藏"),
        child: record(child, "schema", {"baseSchemaRef": {"id": root},
                                        "properties": [dict(prop, inheritedFrom=root)]}, name="图书"),
        link: record(link, "link", dict(sourceSchemaId=child, targetSchemaId=child, contextSchemaId=root,
                                         cardinality="1:N", topology="tree", onDelete="restrict",
                                         storageBinding={"mode": "managed"}, forwardName="下级", reverseName="上级",
                                         properties=[dict(id=str(uuid4()), name="顺序", dataType="int64"),
                                                     dict(id=str(uuid4()), name="说明", dataType="string")]), name="系列"),
    }


@unittest.skipUnless(importlib.util.find_spec("rdflib"), "install tools/ontology-requirements.txt")
class DiffTests(unittest.TestCase):
    def project(self, records, base=BASE):
        from rdflib import Graph
        from tools.ontology_diff import definitions
        return definitions(Graph().parse(data=export_graph(records, base), format="nt"))

    def test_namespaces_and_all_identifiers_may_differ(self):
        from tools.ontology_diff import compare
        source = self.project(catalog())
        target = self.project(catalog(), "https://other.test/")
        self.assertEqual(compare(source, target), dict(sourceOnly=[], targetOnly=[], conflicts=[], changed=[], unchanged=4))
        self.assertEqual(source["图书"]["fields"], {})
        self.assertEqual(source["图书"]["parent"], "馆藏")
        self.assertEqual(source["馆藏"]["fields"]["状态"]["enum"], "借阅状态")
        self.assertEqual(source["系列"]["context"], "馆藏")

    def test_abstract_declaration_is_local_and_distinct_from_legacy_graph(self):
        from tools.ontology_diff import compare
        records = catalog()
        _, root, child, link = records
        del records[link]
        old = self.project(records)
        model = records[root]["definition"]["schema"]
        model["abstract"] = False
        self.assertEqual(self.project(records), old)
        self.assertNotIn("abstract", old["馆藏"])
        model["abstract"] = True
        source = self.project(records)
        self.assertIs(source["馆藏"]["abstract"], True)
        self.assertNotIn("abstract", source["图书"])
        self.assertEqual(compare(source, old)["changed"], [
            dict(name="馆藏", kind="schema", changes=[dict(path=["abstract"], source=True, target=None)])])
        model["abstract"] = "true"
        with self.assertRaises(ImportFailure):
            self.project(records)

    def test_identity_conflicts_and_property_order(self):
        from tools.ontology_diff import compare
        records = catalog()
        status, root, child, link = records
        records[status]["definition"]["enum"]["values"][0]["label"] = "可用"
        relation = records[link]["definition"]["link"]
        relation.update(topology="dag", sourceSchemaId=root, targetSchemaId=root, contextSchemaId=child)
        relation["properties"].reverse()
        records["extra"] = record("extra", "schema", {"properties": []}, name="报刊")
        report = compare(self.project(catalog()), self.project(records))
        self.assertEqual(report["targetOnly"], [{"name": "报刊", "kind": "schema"}])
        changed = {d["name"]: d["changes"] for d in report["changed"]}
        self.assertEqual(changed["借阅状态"], [dict(path=["options", "a/b", "name"], source="可借", target="可用")])
        self.assertEqual([c["path"] for c in changed["系列"]], [
            ["context"], ["properties", "说明", "index"], ["properties", "顺序", "index"],
            ["source"], ["target"], ["topology"]])
        other = self.project({"a": record("a", "enum", {"values": []}, name="图书")})
        mismatch = compare(self.project(catalog()), other)
        self.assertEqual(len(mismatch["sourceOnly"]), 3)
        self.assertEqual(mismatch["conflicts"], [dict(name="图书", sourceKind="schema", targetKind="enum")])

    def test_refuses_ambiguous_names_or_incomplete_inheritance(self):
        records = catalog()
        records["x"] = record("x", "schema", {"properties": []}, name="图书")
        with self.assertRaisesRegex(ImportFailure, "名称重复"):
            self.project(records)
        records = catalog()
        _, _, child, _ = records
        records[child]["definition"]["schema"]["properties"] = []
        with self.assertRaisesRegex(ImportFailure, "继承字段"):
            self.project(records)

    def test_changed_enum_reference_and_dangling_target(self):
        from rdflib import Graph
        from rdflib.namespace import RDFS
        from tools.ontology_diff import compare, definitions
        records = catalog()
        _, root, _, _ = records
        records["new"] = record("new", "enum", {"values": [{"code": "a/b", "label": "可借"}]}, name="流转状态")
        source = self.project(records)
        records[root]["definition"]["schema"]["properties"][0]["enumId"] = "new"
        report = compare(source, self.project(records))
        self.assertEqual(report["changed"], [dict(name="馆藏", kind="schema", changes=[
            dict(path=["fields", "状态", "enum"], source="借阅状态", target="流转状态")])])
        graph = Graph().parse(data=export_graph(records, BASE), format="nt")
        graph.remove((None, RDFS.domain, None))
        with self.assertRaises(ImportFailure):
            definitions(graph)

    def test_local_files_only_and_exit_codes(self):
        from tools.ontology_diff import main
        with tempfile.TemporaryDirectory() as folder, patch("socket.socket.connect", side_effect=AssertionError):
            source, target = Path(folder, "source.nt"), Path(folder, "target.nt")
            source.write_bytes(export_graph(catalog(), BASE))
            args = [str(source), str(target)]
            for records, flags, status in [(catalog(), ["--fail-on-change"], 0), ({}, [], 0), ({}, ["--fail-on-change"], 3)]:
                target.write_bytes(export_graph(records, BASE))
                with patch("sys.stdout", new_callable=io.StringIO) as out:
                    self.assertEqual(main(args + flags), status)
                self.assertEqual(json.loads(out.getvalue())["unchanged"], len(records))
            for raw in [b"invalid", source.read_bytes() + b'<https://example.test/ontology/> <https://unknown.test/x> "x" .\n']:
                target.write_bytes(raw)
                with patch("sys.stdout", new_callable=io.StringIO) as out, patch("sys.stderr"):
                    self.assertEqual(main(args), 1)
                self.assertEqual(out.getvalue(), "")
            self.assertEqual(len(list(Path(folder).iterdir())), 2)
