import io
import json
from pathlib import Path
from tempfile import TemporaryDirectory
import unittest
from unittest.mock import patch

from tools.knowledge_base.client import ApiFailure
from tools.ontology_receipt import Receipt, inspect_receipt
from tools.ontology_recover import classify, main
from tools.test_ontology_target import category, client, definition, page


class RecoverTests(unittest.TestCase):
    def setUp(self):
        folder = TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.path = Path(folder.name) / "migration.jsonl"
        self.target = dict(url="https://example.test", tenant="t", category="c", groupId="g", groupName="目标")
        self.item = definition()
        self.item["definition"]["description"] = "secret"
        self.group = dict(category("g"), categoryId="c")
        self.pages = [page(self.group), page(category()), page(self.item), page()]
        self.api = client(*(self.pages * 2))
        self.api.base_url = self.target["url"]
        self.api.login.return_value = {"user": {"tenantId": "t"}}

    def receipt(self, target, pending=True):
        with Receipt(self.path, "a" * 64, 1, target=target) as record:
            if pending:
                record(stage="step", index=1, action="create", kind="schema", name="目标")
                record(stage="draft", id="d", etag="d")
                record(stage="publishing", id="d", etag="d")

    def test_family_requires_all_published_members(self):
        tags = {"d": "d" * 64, "c": "c" * 64}
        with Receipt(self.path, "a" * 64, 1, target=self.target) as record:
            record(stage="step", index=1, action="append", kind="schema", name=self.item["definition"]["name"])
            record(stage="publishing", id="d", etag=tags["d"], familyETags=tags, planETag="b" * 64)
        pending = inspect_receipt(self.path)["pending"]
        catalog = {"current": {"d": dict(self.item, etag=tags["d"])}, "drafts": {}}
        self.assertEqual(classify(pending, catalog, "g"), "unknown")
        catalog["current"]["c"] = definition("c")
        self.assertEqual(classify(pending, catalog, "g"), "changed")
        catalog["current"]["c"]["etag"] = tags["c"]
        self.assertEqual(classify(pending, catalog, "g"), "active_match")
        catalog["drafts"]["c"] = definition("c")
        self.assertEqual(classify(pending, catalog, "g"), "changed")

    def invoke(self, fail=False):
        before = self.path.read_bytes()
        with patch("tools.ontology_recover.Client", return_value=self.api), \
                patch("getpass.getpass", return_value="secret"), \
                patch("sys.stdout", io.StringIO()) as out, patch("sys.stderr", io.StringIO()) as err:
            code = main([str(self.path), "--url", self.api.base_url, "--tenant", "t",
                         "--username", "reader", "--category", "c"])
        self.assertEqual(code, int(fail), err.getvalue())
        self.assertEqual(before, self.path.read_bytes())
        self.assertNotIn("secret", out.getvalue() + err.getvalue())
        self.api.logout.assert_called_once()
        self.assertTrue(all(call.args[0] == "GET" for call in self.api.request.call_args_list))
        if fail:
            self.assertEqual(out.getvalue(), "")
            return err.getvalue()
        return json.loads(out.getvalue())

    def test_active_match_read_only(self):
        self.receipt(self.target)
        self.assertEqual(self.invoke()["state"], "active_match")
        self.assertEqual(self.api.request.call_count, 8)

    def test_mismatches_unknown_and_draft(self):
        pending = dict(stage="publishing", action="create", id="d", etag="d", name="目标", kind="schema")
        catalog = dict(current={"d": self.item}, drafts={})
        for updates, state in [({"stage": "updating"}, "unknown"), ({"id": "missing"}, "unknown"),
                               ({"etag": "other"}, "changed"), ({"kind": "enum"}, "changed")]:
            self.assertEqual(classify(dict(pending, **updates), catalog, "g"), state)
        self.assertEqual(classify(pending, catalog, "other"), "changed")
        self.assertEqual(classify(dict(pending, action="append"), catalog, "other"), "active_match")
        catalog["drafts"]["d"] = definition(status="draft")
        catalog["current"].clear()
        self.assertEqual(classify(pending, catalog, "g"), "draft_match")
        catalog["current"]["d"] = definition(status="disabled")
        self.assertEqual(classify(pending, catalog, "g"), "changed")

    def test_binding_required_before_login(self):
        for i, target in enumerate([None, dict(self.target, url="https://other.example"),
                                    dict(self.target, tenant="other"), dict(self.target, category="other"),
                                    self.target]):
            self.path = self.path.with_name(str(i))
            self.api.reset_mock()
            self.receipt(target, pending=target != self.target)
            self.invoke(fail=True)
            self.api.login.assert_not_called()
            self.api.request.assert_not_called()

    def test_pending_link_matches_active(self):
        self.item["definition"]["kind"] = "link"
        self.item["definition"]["link"] = self.item["definition"].pop("schema")
        with Receipt(self.path, "a" * 64, 1, target=self.target) as record:
            record(stage="step", index=1, action="create", kind="link", name="目标")
            record(stage="publishing", id="d", etag="d")
        self.assertEqual(self.invoke()["state"], "active_match")

    def test_tenant_and_group(self):
        self.receipt(self.target)
        self.api.login.return_value["user"]["tenantId"] = "other"
        self.invoke(fail=True)
        self.api.request.assert_not_called()
        self.api.reset_mock()
        self.api.login.return_value["user"]["tenantId"] = "t"
        self.group["name"] = "other"
        self.assertIn("分组", self.invoke(fail=True))

    def test_drift_or_api_error(self):
        self.receipt(self.target)
        self.api.request.side_effect = self.pages + self.pages[:2] + [page(), page()]
        self.assertIn("变化", self.invoke(fail=True))
        self.api.reset_mock()
        self.api.request.side_effect = ApiFailure(403, "secret", "secret")
        self.assertIn("403", self.invoke(fail=True))
