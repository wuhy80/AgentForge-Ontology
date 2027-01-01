import io
import json
from pathlib import Path
from tempfile import TemporaryDirectory
import unittest
from unittest.mock import patch

from tools.knowledge_base.client import ImportFailure
from tools.ontology_receipt import Receipt, inspect_receipt, main


PLAN = "a" * 64


class ReceiptTests(unittest.TestCase):
    def setUp(self):
        directory = TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.path = Path(directory.name) / "receipt.jsonl"

    def test_progress_durable_and_exclusive(self):
        with patch("tools.ontology_receipt.os.fsync") as sync:
            with Receipt(self.path, PLAN, 2) as record:
                for index, action in enumerate(("create", "append"), 1):
                    record(stage="step", index=index, name="状态", action=action)
                    record(stage="done", index=index, id=str(index))
                    self.assertEqual(inspect_receipt(self.path)["completed"], index)
                self.assertFalse(inspect_receipt(self.path)["complete"])
                record(stage="complete")
            self.assertEqual(sync.call_count, 6)
        before = self.path.read_bytes()
        with self.assertRaises(FileExistsError), Receipt(self.path, PLAN, 2):
            self.fail()
        self.assertEqual(self.path.read_bytes(), before)
        with patch("sys.stdout", io.StringIO()) as out:
            self.assertEqual(main([str(self.path)]), 0)
        report = json.loads(out.getvalue())
        self.assertTrue(report["complete"])
        self.assertEqual(report["sha256"], PLAN)
        self.assertIsNone(report["pending"])

    def test_error_leaves_unconfirmed_step(self):
        with self.assertRaises(TimeoutError), Receipt(self.path, PLAN, 1) as record:
            record(stage="step", index=1, name="颜色", action="append")
            record(stage="draft", id="e1", etag="old")
            record(stage="publishing")
            raise TimeoutError("secret")
        report = inspect_receipt(self.path)
        self.assertFalse(report["complete"])
        self.assertEqual(report["completed"], 0)
        self.assertEqual(report["pending"], {"stage": "publishing", "id": "e1", "name": "颜色",
                                             "index": 1, "action": "append", "etag": "old"})
        self.assertIsNone(report["target"])
        self.assertNotIn(b"secret", self.path.read_bytes())

    def test_family_publication_binds_prior_plan_and_operation(self):
        operation = "4d85b68e-0200-44c3-882f-273f21773abc"
        tags = {"root": "b" * 64, "child": "c" * 64}
        with Receipt(self.path, PLAN, 1) as record:
            record(stage="step", index=1, name="资料", kind="schema", action="append")
            with self.assertRaises(ImportFailure):
                record(stage="family_publication", publicationId=operation)
            record(stage="publishing", id="root", etag=tags["root"], planETag=PLAN, familyETags=tags)
            for invalid in (None, "", "bad/path", operation.upper()):
                with self.assertRaises(ImportFailure):
                    record(stage="family_publication", publicationId=invalid)
            record(stage="family_publication", publicationId=operation)
            with self.assertRaises(ImportFailure):
                record(stage="family_publication", publicationId=operation)
        self.assertEqual(inspect_receipt(self.path)["pending"],
                         dict(stage="family_publication", index=1, name="资料", kind="schema", action="append",
                              publicationId=operation, id="root", etag=tags["root"], planETag=PLAN, familyETags=tags))

    def test_rejects_invalid_transitions(self):
        with Receipt(self.path, PLAN, 1) as record:
            for event in [dict(stage="done", index=1, id="premature"), dict(stage="complete"),
                          dict(stage="step", index=2, name="bad", action="create")]:
                with self.assertRaises(ImportFailure):
                    record(**event)
        self.assertEqual(inspect_receipt(self.path)["completed"], 0)

    def test_rejects_corruption_and_does_not_echo_input(self):
        with Receipt(self.path, PLAN, 0) as record:
            record(stage="complete")
        original = self.path.read_bytes()
        for raw in [b"", b"secret", original[:-1], original.replace(b"complete", b"secret"),
                    original + original, original.splitlines(keepends=True)[1]]:
            self.path.write_bytes(raw)
            with patch("sys.stderr", io.StringIO()) as err, patch("sys.stdout", io.StringIO()) as out:
                self.assertEqual(main([str(self.path)]), 1)
                self.assertNotIn("secret", err.getvalue())
                self.assertEqual(out.getvalue(), "")
