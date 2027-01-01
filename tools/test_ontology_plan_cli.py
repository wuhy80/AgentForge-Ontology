"""Exercise the read-only migration preview through the public module CLI."""
import importlib.util
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

from tools.ontology_export import export_graph
from tools.test_ontology_diff import catalog
from tools.test_ontology_export import BASE, record


@unittest.skipUnless(importlib.util.find_spec("rdflib"), "install tools/ontology-requirements.txt")
class PlanCommandTests(unittest.TestCase):
    def run_cli(self, source, target, *flags, status=0):
        with tempfile.TemporaryDirectory() as folder:
            files = {}
            for side, records, namespace in (("来源", source, BASE), ("目标", target, "https://other.test/")):
                path = Path(folder, side + " 定义.nt")
                files[path] = records if isinstance(records, bytes) else export_graph(records, namespace)
                path.write_bytes(files[path])
            result = subprocess.run(
                [sys.executable, "-B", "-X", "utf8", "-m", "tools.ontology_diff", *map(str, files), *flags],
                cwd=Path(__file__).resolve().parents[1], capture_output=True, encoding="utf-8", timeout=30,
            )
            self.assertEqual(result.returncode, status, result.stderr)
            self.assertEqual({p: p.read_bytes() for p in Path(folder).iterdir()}, files)
        if status == 1:
            self.assertEqual(result.stdout, "")
            self.assertTrue(result.stderr.strip())
            return
        return json.loads(result.stdout)

    def test_preview_preserves_diff_and_orders_dependencies(self):
        source = catalog()
        target = {"other": record("other", "schema", {"properties": [
            {"id": "title", "name": "标题", "dataType": "string"},
        ]}, name="期刊")}
        diff = self.run_cli(source, target)
        report = self.run_cli(source, target, "--plan", "--fail-on-change", status=3)
        plan = report.pop("plan")
        self.assertEqual(report, diff)
        self.assertIs(plan["previewOnly"], True)
        self.assertIs(plan["blocked"], False)
        self.assertEqual(plan["preserve"], ["期刊"])
        steps = plan["steps"]
        self.assertEqual([step["name"] for step in steps], ["借阅状态", "馆藏", "图书", "系列"])
        self.assertEqual([step["kind"] for step in steps], ["enum", "schema", "schema", "link"])
        self.assertTrue(all(step["action"] == "create" for step in steps))
        self.assertEqual(steps[1]["dependsOn"], ["借阅状态"])
        self.assertEqual(steps[2]["dependsOn"], ["馆藏"])
        self.assertCountEqual(steps[3]["dependsOn"], ["图书", "馆藏"])

    def test_unchanged_graph_with_new_ids_has_no_steps(self):
        report = self.run_cli(catalog(), catalog(), "--fail-on-change", "--plan")
        self.assertEqual(report["unchanged"], 4)
        self.assertEqual(report["plan"]["steps"], [])
        self.assertIs(report["plan"]["blocked"], False)

    def test_kind_conflict_blocks_transitive_dependents(self):
        target = {"wrong": record("wrong", "schema", {"properties": [
            {"id": "code", "name": "编码", "dataType": "string"},
        ]}, name="借阅状态")}
        plan = self.run_cli(catalog(), target, "--plan")["plan"]
        self.assertIs(plan["blocked"], True)
        self.assertCountEqual([step["name"] for step in plan["steps"]], ["借阅状态", "馆藏", "图书", "系列"])
        for step in plan["steps"]:
            self.assertEqual(step["action"], "blocked")
            self.assertTrue(step["reasons"])

    def test_append_and_type_change_require_distinct_actions(self):
        def models(new_fields, data_type):
            return {
                "notes": record("notes", "schema", {"properties": [
                    {"id": "title", "name": "标题", "dataType": "string"}, *new_fields,
                ]}, name="笔记"),
                "orders": record("orders", "schema", {"properties": [
                    {"id": "count", "name": "数量", "dataType": data_type},
                ]}, name="订单"),
            }
        source = models([{"id": "summary", "name": "摘要", "dataType": "string"}], "int64")
        report = self.run_cli(source, models([], "string"), "--plan")
        self.assertEqual({s["name"]: s["action"] for s in report["plan"]["steps"]},
                         {"笔记": "append", "订单": "review"})

    def test_invalid_input_never_emits_a_partial_plan(self):
        for args in [(b"malformed", catalog()), (catalog(), b"malformed")]:
            self.run_cli(*args, "--plan", "--fail-on-change", status=1)

    def test_enum_append_and_review_propagation(self):
        source, target = catalog(), catalog()
        values = source[next(iter(source))]["definition"]["enum"]["values"]
        values.append({"code": "B", "label": "借出"})
        plan = self.run_cli(source, target, "--plan")["plan"]
        self.assertFalse(plan["blocked"])
        self.assertEqual(len(plan["steps"]), 1)
        self.assertEqual(plan["steps"][0]["add"], ["B"])
        values[0]["label"] = "待审核"
        plan = self.run_cli(source, target, "--plan")["plan"]
        self.assertTrue(plan["blocked"])
        self.assertEqual([step["action"] for step in plan["steps"]],
                         ["review", "blocked", "blocked", "blocked"])

    def test_composition_order_and_incompatible_combined_roots(self):
        models = {key: record(key, "schema", {"properties": [
            {"id": key + "field", "name": "编号", "dataType": "string"},
        ]}, name=key) for key in ("root", "part", "leaf")}

        def required(key, owner, part):
            return record(key, "link", dict(sourceSchemaId=owner, targetSchemaId=part,
                                            forwardName="包含", reverseName="属于", cardinality="1:N",
                                            composition=True, requiredOwner=True, onDelete="restrict",
                                            storageBinding={"mode": "managed"}), name=key)

        source = {**models, "a": required("a", "part", "leaf"), "z": required("z", "root", "part")}
        plan = self.run_cli(source, models, "--plan")["plan"]
        self.assertEqual([step["name"] for step in plan["steps"]], ["z", "a"])
        self.assertFalse(plan["blocked"])
        self.assertEqual(plan, self.run_cli(dict(reversed(source.items())), models, "--plan")["plan"])
        target = {**models, "back": required("back", "leaf", "root")}
        blocked = self.run_cli(source, target, "--plan")["plan"]
        self.assertEqual(blocked["preserve"], ["back"])
        self.assertTrue(blocked["blocked"])
        self.assertEqual([step["action"] for step in blocked["steps"]], ["blocked", "blocked"])
        self.assertIn("强制归属", blocked["steps"][0]["reasons"][0])
