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

    def family_receipt(self, with_id=True):
        self.operation = "11111111-2222-4333-8444-555555555555"
        self.plan = "b" * 64
        self.root = "d" if with_id else "22222222-2222-4333-8444-555555555555"
        self.tags = {self.root: "d" * 64, "c": "c" * 64}
        with Receipt(self.path, "a" * 64, 1, target=self.target) as record:
            record(stage="step", index=1, action="append", kind="schema", name="目标")
            record(stage="publishing", id=self.root, etag=self.tags[self.root], familyETags=self.tags, planETag=self.plan)
            if with_id:
                record(stage="family_publication", publicationId=self.operation)

    def family_pages(self, status):
        before = status in ("preparing", "prepare_failed", "rejected")
        members = [dict(definitionId=k, etag=self.tags[k], previousETag=k, name="目标", status=status)
                   for k in sorted(self.tags)]
        current = [dict(definition(k), etag=k if before else self.tags[k]) for k in sorted(self.tags)]
        draft = page(dict(definition(self.root, status="draft"), etag=self.tags[self.root])) if before else page()
        publication = dict(id=self.operation, rootId=self.root, tenantId="t", planETag=self.plan,
                           members=members, status=status)
        return [page(self.group), page(category()), page(*current), draft, publication]

    def test_missing_id_requires_unique_stable_publication(self):
        self.family_receipt(with_id=False)
        for status in (403, 404, 409):
            self.api.reset_mock()
            pages = self.family_pages("activation_pending")
            pages[-1] = ApiFailure(status, "secret", "secret")
            self.api.request.side_effect = pages
            self.assertIn(str(status), self.invoke(fail=True, resume=self.plan))
        for key, value in (("id", "../other"), ("rootId", "other"), ("tenantId", "foreign"),
                           ("planETag", "0" * 64)):
            self.api.reset_mock()
            pages = self.family_pages("activation_pending")
            pages[-1][key] = value
            self.api.request.side_effect = pages * 2
            self.invoke(fail=True, resume=self.plan)
        self.api.reset_mock()
        pages = self.family_pages("activation_pending")
        other = self.family_pages("activation_pending")
        other[-1]["id"] = self.root
        self.api.request.side_effect = pages + other
        self.invoke(fail=True, resume=self.plan)

    def test_missing_id_recovers_only_resolved_operation(self):
        self.family_receipt(with_id=False)
        after = self.family_pages("succeeded")
        self.api.request.side_effect = self.family_pages("activation_pending") * 2 + [after[-1]] + after * 2
        result = self.invoke(resume=self.plan, writes=1)
        self.assertEqual(result["publicationId"], self.operation)
        self.assertEqual(self.api.request.call_args_list[4].args,
                         ("GET", f"/api/metadata/definitions/{self.root}/family-publication?planETag={self.plan}"))
        self.assertEqual(self.api.request.call_args_list[10].args,
                         ("POST", f"/api/metadata/schema-family-publications/{self.operation}/resume"))

    def test_family_read_only_reports_activation_separately(self):
        self.family_receipt()
        for status, expected in (("committed", "activation_pending"), ("activation_pending", "activation_pending"),
                                 ("prepare_failed", "prepare_pending"), ("rejected", "rejected"),
                                 ("succeeded", "active_match")):
            self.api.reset_mock()
            self.api.request.side_effect = self.family_pages(status) * 2
            result = self.invoke()
            self.assertEqual((result["state"], result["publicationStatus"]), (expected, status))

    def test_resume_rechecks_before_and_after_post(self):
        self.family_receipt()
        after = self.family_pages("succeeded")
        self.api.request.side_effect = self.family_pages("prepare_failed") * 2 + [after[-1]] + after * 2
        result = self.invoke(resume=self.plan, writes=1)
        self.assertEqual(result["state"], "active_match")
        post = self.api.request.call_args_list[10]
        self.assertEqual(post.args, ("POST", "/api/metadata/schema-family-publications/" + self.operation + "/resume"))
        self.assertEqual(post.kwargs, dict(etag=self.plan))
        self.api.reset_mock()
        self.api.request.side_effect = after * 2
        self.assertEqual(self.invoke(resume=self.plan)["state"], "active_match")

    def test_resume_rejects_plan_or_member_drift(self):
        self.family_receipt()
        self.invoke(fail=True, resume="0" * 64)
        self.api.login.assert_not_called()
        for change in ("plan", "member", "catalog", "rejected", "status"):
            self.api.reset_mock()
            pages = self.family_pages("rejected" if change == "rejected" else "activation_pending")
            if change == "plan":
                pages[-1]["planETag"] = "0" * 64
            elif change == "member":
                pages[-1]["members"].pop()
            elif change == "catalog":
                pages[2]["data"][0]["etag"] = "changed"
            self.api.request.side_effect = pages + (self.family_pages("succeeded") if change == "status" else pages)
            self.invoke(fail=True, resume=self.plan)

    def invoke(self, fail=False, resume=None, writes=0):
        before = self.path.read_bytes()
        with patch("tools.ontology_recover.Client", return_value=self.api), \
                patch("getpass.getpass", return_value="secret"), \
                patch("sys.stdout", io.StringIO()) as out, patch("sys.stderr", io.StringIO()) as err:
            code = main([str(self.path), "--url", self.api.base_url, "--tenant", "t",
                         "--username", "reader", "--category", "c"] +
                        (["--resume-family", resume] if resume else []))
        self.assertEqual(code, int(fail), err.getvalue())
        self.assertEqual(before, self.path.read_bytes())
        self.assertNotIn("secret", out.getvalue() + err.getvalue())
        self.api.logout.assert_called_once()
        self.assertEqual([call.args[0] for call in self.api.request.call_args_list if call.args[0] != "GET"],
                         ["POST"] * writes)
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
