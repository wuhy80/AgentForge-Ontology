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
        self.report = dict(plan=self.plan, target={}, sha256="1"*64, sourceSha256="2"*64)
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
        self.plan["steps"][1]["kind"] = "schema"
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

    def test_failed_write_leaves_pending_and_refuses_reuse(self):
        self.approve()
        self.write.side_effect = ImportFailure("停止")
        with self.assertRaisesRegex(ImportFailure, "停止"):
            self.run_cli()
        self.assertEqual(inspect_receipt(self.path)["pending"]["name"], "a")
        with self.assertRaises(FileExistsError):
            self.run_cli()
        self.write.assert_called_once()
