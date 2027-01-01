import importlib.util
import io
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import Mock, patch

from tools.knowledge_base.client import ApiFailure
from tools.test_ontology_export import BASE, export_graph, record


@unittest.skipUnless(importlib.util.find_spec("rdflib"), "requires RDFLib")
class PreflightTests(unittest.TestCase):
    def setUp(self):
        from tools import ontology_preflight
        self.cli = ontology_preflight
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.path = Path(folder.name) / "source.nt"
        self.model = record("Book", "schema", {"properties": [
            {"id": "title", "name": "Title", "dataType": "string"}]})
        self.path.write_bytes(export_graph({"Book": self.model}, BASE))
        self.catalog = {"category": {"id": "category"}, "current": {}, "drafts": {}}
        self.client = Mock(base_url="https://example.test")
        self.user = {"tenantId": "tenant", "id": "reader"}
        self.client.login.return_value = {"user": self.user}
        self.read = Mock(return_value=self.catalog)

    def invoke(self, *options, fail=False):
        out, err = io.StringIO(), io.StringIO()
        with patch.object(self.cli, "Client", return_value=self.client), \
                patch.object(self.cli, "read_target", self.read), \
                patch("getpass.getpass", return_value="secret"), \
                patch("sys.stdout", out), patch("sys.stderr", err):
            code = self.cli.main([str(self.path), "--url", self.client.base_url, "--tenant", "tenant",
                                  "--category", "category", "--username", "reader", *options])
        self.assertNotIn("secret", out.getvalue() + err.getvalue())
        self.assertEqual(code, int(fail), err.getvalue())
        if fail:
            self.assertEqual(out.getvalue(), "")
            return err.getvalue()
        return json.loads(out.getvalue())

    def test_confirm_binds_user_source_and_nonprojected_etag(self):
        hidden = record("Run", "action", {"source": "secret"})
        self.catalog["current"]["Run"] = hidden
        initial = self.invoke()
        self.assertFalse(initial["confirmed"])
        self.assertEqual(self.read.call_count, 2)
        args = ("--confirm", initial["sha256"])
        self.assertTrue(self.invoke(*args)["confirmed"])
        hidden["etag"] = "changed"
        self.invoke(*args, fail=True)
        hidden["etag"] = "Run-current"
        self.user["id"] = "other"
        self.invoke(*args, fail=True)
        self.user["id"] = "reader"
        self.path.write_bytes(self.path.read_bytes() + b"\n")
        self.invoke(*args, fail=True)
        self.assertEqual(self.client.logout.call_count, 5)
        self.client.request.assert_not_called()

    def test_occupied_names_and_renamed_draft(self):
        for row in [record("Book", "function", {"source": "secret"}),
                    record("Book", "schema", {}, "disabled"),
                    record("Book", "schema", {"properties": [], "baseSchemaRef": {"id": "missing"}}),
                    record("Book", "schema", {"properties": [{"deprecated": True}]})]:
            self.catalog["current"]["Book"] = row
            report = self.invoke()
            self.assertTrue(report["plan"]["blocked"])
            self.invoke("--confirm", report["sha256"], fail=True)
        self.catalog["current"]["Book"] = self.model
        self.catalog["drafts"]["Book"] = record("Book", "schema", {}, "draft", name="Other")
        self.assertTrue(self.invoke()["plan"]["blocked"])

    def test_retired_code_blocks_dependents(self):
        options = [{"code": "ok", "label": "OK"}, {"code": "old", "label": "Old"}]
        enum = record("State", "enum", {"values": options})
        self.model["definition"]["schema"]["properties"][0]["enumId"] = "State"
        self.path.write_bytes(export_graph({"Book": self.model, "State": enum}, BASE))
        options[1]["deprecated"] = True
        self.catalog["current"]["State"] = enum
        steps = self.invoke()["plan"]["steps"]
        self.assertEqual([(s["name"], s["action"]) for s in steps],
                         [("State", "blocked"), ("Book", "blocked")])
        self.assertIn("退役", steps[0]["reasons"][0])

    def test_invalid_confirmation_or_wrong_tenant_stops_before_catalog(self):
        self.invoke("--confirm", "bad", fail=True)
        self.client.login.assert_not_called()
        self.user["tenantId"] = "other"
        self.invoke(fail=True)
        self.read.assert_not_called()

    def test_drift_and_api_error(self):
        self.read.side_effect = [self.catalog, dict(self.catalog, category={"id": "different"})]
        self.assertIn("变化", self.invoke(fail=True))
        self.read.side_effect = ApiFailure(403, "secret", "secret")
        self.assertIn("403", self.invoke(fail=True))
        self.assertEqual(self.client.logout.call_count, 2)
