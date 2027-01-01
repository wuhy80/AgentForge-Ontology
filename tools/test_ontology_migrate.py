from copy import deepcopy
import importlib.util
from pathlib import Path
from tempfile import TemporaryDirectory
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

from tools.knowledge_base.client import ImportFailure
from tools.ontology_receipt import inspect_receipt
from tools.ontology_target import read_group
from tools.test_ontology_target import category, client, page


class GroupTests(unittest.TestCase):
    def test_group_scope(self):
        group = dict(category("g"), categoryId="c")
        self.assertEqual(read_group(client(page(group)), "t", "c", "g"), group)
        for response in (page(), page(dict(group, categoryId="other")), page(dict(group, tenantId="x"))):
            with self.assertRaises(ImportFailure):
                read_group(client(response), "t", "c", "g")


@unittest.skipUnless(importlib.util.find_spec("rdflib"), "requires RDFLib")
class MigrationTests(unittest.TestCase):
    def setUp(self):
        from tools import ontology_migrate as cli
        self.cli = cli
        folder = TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.path = Path(folder.name) / "receipt.jsonl"
        self.args = SimpleNamespace(tenant="t", category="c", group="g", receipt=None, apply=None)
        self.catalog = {"category": category(), "current": {}, "drafts": {}}
        self.group = dict(category("g"), categoryId="c")
        self.source = {key: dict(name=key, kind="enum", description="",
                                 options={"ok": {"name": "有效", "description": ""}}) for key in "ab"}
        self.plan = dict(blocked=False, steps=[dict(name=key, action="create", kind="enum") for key in "ab"])
        self.report = dict(plan=self.plan, target=dict(url="https://example.test", tenant="t", category="c"),
                           sha256="1"*64, sourceSha256="2"*64)
        self.read = Mock(return_value=deepcopy(self.catalog))
        self.write = Mock(return_value={"definition": {"id": "created"}})

    def run_cli(self):
        with patch.multiple(self.cli, inspect_target=Mock(return_value=(self.report, self.source, self.catalog)),
                            read_group=Mock(return_value=self.group), read_target=self.read, publish_enum=self.write):
            return self.cli.migrate(self.args, Mock())

    def approve(self):
        result = self.run_cli()
        self.assertTrue(result["previewOnly"])
        self.write.assert_not_called()
        self.args.apply, self.args.receipt = result["sha256"], self.path

    def test_group_and_operation_bound_to_digest(self):
        self.approve()
        self.group["name"] = "changed"
        with self.assertRaisesRegex(ImportFailure, "摘要"):
            self.run_cli()
        self.args.apply = self.report["sha256"]
        with self.assertRaisesRegex(ImportFailure, "摘要"):
            self.run_cli()
        self.assertFalse(self.path.exists())
        self.write.assert_not_called()

    def test_entire_batch_validated_before_receipt(self):
        self.approve()
        self.plan["steps"][1]["kind"] = "link"
        with self.assertRaisesRegex(ImportFailure, "整批"):
            self.run_cli()
        self.plan["steps"][1]["kind"] = "enum"
        self.source["b"]["options"]["ok"]["description"] = "unsupported"
        with self.assertRaisesRegex(ImportFailure, "说明"):
            self.run_cli()
        self.assertFalse(self.path.exists())
        self.write.assert_not_called()

    def test_changed_catalog_between_steps(self):
        self.approve()
        with self.assertRaisesRegex(ImportFailure, "变化"):
            self.run_cli()
        progress = inspect_receipt(self.path)
        self.assertEqual(progress["completed"], 1)
        self.assertFalse(progress["complete"])
        self.write.assert_called_once()

    def test_visible_child_draft_blocks_parent_append_before_any_write(self):
        self.plan["steps"][1].update(kind="schema", action="append")
        self.catalog["current"]["parent"] = {
            "status": "active", "definition": dict(name="b", kind="schema", id="parent", schema={})}
        self.catalog["drafts"]["child"] = {
            "definition": dict(name="child", kind="schema", schema={"baseSchemaRef": {"id": "parent"}})}
        with self.assertRaisesRegex(ImportFailure, "子模型"):
            self.run_cli()
        self.write.assert_not_called()

    def test_mixed_preview_and_interruption(self):
        self.args.group = self.group["id"] = "11111111-2222-4333-8444-555555555555"
        self.plan["steps"][0]["kind"] = "schema"
        self.source["a"] = dict(name="a", kind="schema", description="", parent=None,
                                fields={"title": dict(name="Title", range="string", description="")})
        preview = self.run_cli()
        self.assertEqual(preview, self.run_cli())
        field, = preview["steps"][0]["properties"]
        self.assertTrue(field["nullable"])
        self.assertEqual(field["name"], "Title")
        self.args.apply, self.args.receipt = preview["sha256"], self.path

        def interrupt(*args, enums):
            args[-1](stage="publishing", id="new", etag="draft")
            raise TimeoutError

        with patch.object(self.cli, "publish_schema", side_effect=interrupt), self.assertRaises(TimeoutError):
            self.run_cli()
        progress = inspect_receipt(self.path)
        self.assertEqual(progress["target"], preview["target"])
        self.assertEqual(progress["pending"]["kind"], "schema")
        self.assertEqual(progress["pending"]["etag"], "draft")
        self.write.assert_not_called()

    def test_failed_write_leaves_pending_and_refuses_reuse(self):
        self.approve()
        self.write.side_effect = ImportFailure("停止")
        with self.assertRaisesRegex(ImportFailure, "停止"):
            self.run_cli()
        self.assertEqual(inspect_receipt(self.path)["pending"]["name"], "a")
        with self.assertRaises(FileExistsError):
            self.run_cli()
        self.write.assert_called_once()

    def enum_model(self):
        self.args.group = self.group["id"] = "11111111-2222-4333-8444-555555555555"
        self.plan["steps"][1]["kind"] = "schema"
        self.source["b"] = dict(name="b", kind="schema", description="", parent=None, fields={
            "status": dict(name="Status", range="string", description="", enum="a")})

    def test_new_enum_preview_uses_step_then_published_id(self):
        self.enum_model()
        preview = self.run_cli()
        first, second = preview["steps"]
        self.assertIsNone(first["id"])
        self.assertNotIn("pending:", str(preview))
        self.assertEqual(second["enumBindings"], [dict(field="Status", enum="a", createStep=1)])
        self.assertNotIn("enumId", second["properties"][0])
        active = dict(status="active", etag="etag", definition=dict(
            name="a", id="actual", tenantId="t", categoryId="c", kind="enum",
            enum={"values": first["values"]}))
        self.write.return_value = active
        self.read.side_effect = [deepcopy(self.catalog), dict(self.catalog, current={"actual": active})]
        self.args.apply, self.args.receipt = preview["sha256"], self.path
        with patch.object(self.cli, "publish_schema", return_value={"definition": {"id": "model"}}) as publish:
            self.assertEqual(self.run_cli()["completed"], 2)
            self.assertEqual(publish.call_args.kwargs["enums"], {"a": active})

    def test_existing_enum_and_append_budget(self):
        self.enum_model()
        self.plan["steps"].pop(0)
        self.catalog["current"]["existing"] = dict(status="active", etag="old", definition=dict(
            name="a", id="existing", tenantId="t", categoryId="c", groupId="original", kind="enum",
            enum={"values": [{"code": "ok", "label": "有效"}]}))
        step, = self.run_cli()["steps"]
        self.assertEqual(step["enumBindings"], [dict(field="Status", enum="a", enumId="existing")])
        self.assertEqual(step["properties"][0]["enumId"], "existing")
        self.plan["steps"].insert(0, dict(name="a", kind="enum", action="append"))
        for index in range(800):
            self.source["a"]["options"][str(index)] = dict(name="字"*120, description="")
        with self.assertRaisesRegex(ImportFailure, "256"):
            self.run_cli()
        self.write.assert_not_called()

    def test_missing_enum_rejected(self):
        self.enum_model()
        self.plan["steps"].pop(0)
        with self.assertRaisesRegex(ImportFailure, "枚举"):
            self.run_cli()

    def hierarchy(self):
        self.args.group = self.group["id"] = "11111111-2222-4333-8444-555555555555"
        self.source = {}
        self.plan["steps"] = []
        for key, parent in [("base", None), ("middle", "base"), ("leaf", "middle")]:
            fields = {} if key == "leaf" else {key: dict(name=key, range="string", description="")}
            self.source[key] = dict(name=key, kind="schema", description="", parent=parent, fields=fields)
            self.plan["steps"].append(dict(name=key, kind="schema", action="create"))

    def test_three_level_preview_keeps_declarations_separate(self):
        self.hierarchy()
        preview = self.run_cli()
        self.assertEqual(preview, self.run_cli())
        self.assertNotIn("pending:", str(preview))
        root, child, leaf = preview["steps"]
        self.assertEqual(child["parentBinding"]["createStep"], 1)
        self.assertEqual(leaf["parentBinding"]["createStep"], 2)
        self.assertEqual(leaf["properties"], [])
        self.assertEqual([p["id"] for p in leaf["parentBinding"]["inheritedFields"]],
                         [root["properties"][0]["id"], child["properties"][0]["id"]])

    def test_existing_parent_reports_target_constraints_without_default_value(self):
        self.hierarchy()
        self.plan["steps"].pop(0)
        prop = dict(name="base", id="existing", dataType="string", required=True, default="private-value")
        index = dict(name="index", id="idx", unique=True, fieldIds=["existing"])
        model = dict(mode="schema_2_db", storageLayout="single", properties=[prop], indexes=[index])
        definition = dict(id="target-id", name="base", tenantId="t", categoryId="c", kind="schema", schema=model)
        self.catalog["current"]["target-id"] = dict(status="active", etag="etag", definition=definition)
        preview = self.run_cli()
        self.assertNotIn("private-value", str(preview))
        binding = preview["steps"][0]["parentBinding"]
        self.assertEqual(binding["schemaId"], "target-id")
        self.assertTrue(binding["inheritedFields"][0]["hasDefault"])
        self.assertEqual(binding["inheritedIndexes"], [index])

    def test_missing_parent_blocks_batch(self):
        self.hierarchy()
        self.plan["steps"].pop(0)
        with self.assertRaisesRegex(ImportFailure, "父模型"):
            self.run_cli()
        self.write.assert_not_called()

    def test_new_enum_survives_inherited_preview(self):
        self.enum_model()
        self.source["child"] = dict(name="child", kind="schema", description="", parent="b", fields={})
        self.plan["steps"].append(dict(name="child", kind="schema", action="create"))
        preview = self.run_cli()
        self.assertNotIn("pending:", str(preview))
        inherited, = preview["steps"][2]["parentBinding"]["inheritedFields"]
        self.assertEqual(inherited["enum"], "a")
