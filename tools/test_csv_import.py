import tempfile
import json
import unittest
from pathlib import Path
from unittest.mock import Mock, patch
from urllib.parse import parse_qs, urlsplit

from tools.csv_import import apply, main, prepare, prepare_xlsx
from tools.knowledge_base.client import Client, ImportFailure


class CSVImportTests(unittest.TestCase):
    def test_manifest_submits_distinct_models_in_file_order(self):
        task = "12345678-1234-1234-1234-123456789abc"
        client = Mock()
        client.login.return_value = {"user": {"id": "owner", "tenantId": "tenant"}}
        def respond(method, path, *args, **kwargs):
            if method == "POST":
                return {"status": "queued"}
            schema = path.split("/")[-1]
            return {**self.record, "etag": schema + "-etag", "definition": {**self.record["definition"], "id": schema, "tenantId": "tenant"}}
        client.request.side_effect = respond
        with tempfile.TemporaryDirectory() as folder:
            root = Path(folder)
            (root / "rows.csv").write_bytes(b"amount,count\n9007199254740993.01,2\n")
            manifest = root / "sources.json"
            manifest.write_text(json.dumps([{"schemaId": model, "csv": "rows.csv", "mapping": self.mapping} for model in ["a","b"]]),encoding="utf-8")
            args = ["csv_import","--url","https://example.test","--tenant","tenant","--username","owner","--manifest",str(manifest),"--submit",task]
            with patch("sys.argv",args), patch("tools.csv_import.Client",return_value=client), patch("tools.csv_import.getpass.getpass"), patch("builtins.print"):
                self.assertEqual(main(),0)
        body = client.request.call_args.args[2]
        self.assertTrue(body["multiSource"])
        self.assertEqual(body["schemaId"], "a")
        self.assertEqual([(chunk[0]["schemaId"],chunk[0]["schemaEtag"]) for chunk in body["chunks"]],[("a","a-etag"),("b","b-etag")])
        self.assertEqual(body["chunks"][1][0]["values"]["amount"],"9007199254740993.01")

    def test_pause_and_resume_use_server_control_revision(self):
        task = "12345678-1234-1234-1234-123456789abc"
        path = "/api/data/csv-imports/" + task
        for mode in ("--pause", "--resume"):
            args = ["csv_import", "--url", "https://example.test", "--tenant", "tenant", "--username", "owner", mode, task]
            with patch("sys.argv", args), patch("tools.csv_import.Client") as create_client, \
                    patch("tools.csv_import.getpass.getpass", return_value="password"), patch("builtins.print"):
                client = create_client.return_value
                client.request.side_effect = [{"controlRevision": 2}, {"controlRevision": 3}]
                self.assertEqual(main(), 0)
                client.request.assert_called_with("PUT", path + "/pause", {"paused": mode == "--pause", "controlRevision": 2})
                client.logout.assert_called_once()

    def test_skip_requires_the_reviewed_revision_and_explicit_keys(self):
        task = "12345678-1234-1234-1234-123456789abc"
        args = ["csv_import", "--url", "https://example.test", "--tenant", "tenant",
                "--username", "owner", "--skip-rows", task, "--row-key", "2"]
        with patch("tools.csv_import.Client") as make_client, patch("builtins.print"), patch("tools.csv_import.getpass.getpass", return_value="password"):
            with patch("sys.argv", args):
                self.assertEqual(main(), 1)
            make_client.assert_not_called()
            client = make_client.return_value
            client.request.return_value = {"status": "queued", "skippedRows": 2}
            with patch("sys.argv", args + ["--revision", "0", "--row-key", "4"]):
                self.assertEqual(main(), 0)
            client.request.assert_called_once_with("PUT", f"/api/data/csv-imports/{task}/failed-chunk",
                                                   {"revision": 0, "skipClientKeys": ["2", "4"]})
            client.logout.assert_called_once()

    def setUp(self):
        self.record = {"status": "active", "etag": "schema-etag", "definition": {"id": "schema", "schema": {
            "mode": "schema_2_db", "storageLayout": "single", "properties": [
                {"id": "amount", "dataType": "decimal", "precision": 18, "scale": 2, "required": True},
                {"id": "count", "dataType": "int64", "nullable": True},
            ]}}}
        self.mapping = {"amount": "amount", "count": "count"}

    def test_preflight_preserves_precision_and_reports_invalid_record(self):
        operations = prepare(b"amount,count\n9007199254740993.01,9223372036854775807\n1.00,\n", self.mapping, self.record, 1)
        self.assertEqual(operations[0][0]["values"], {"amount": "9007199254740993.01", "count": "9223372036854775807"})
        self.assertIsNone(operations[1][0]["values"]["count"])
        with self.assertRaisesRegex(ImportFailure, "记录 2 字段 amount"):
            prepare(b"amount,count\n1.00,1\n1.001,2\n", self.mapping, self.record, 1)

    def xlsx_preview(self):
        return {"schemaId": "schema", "schemaEtag": "schema-etag", "sheetName": "销售 + 收入",
                "headers": ["amount", "count"], "fields": [{"id": "amount"}, {"id": "count"}],
                "rows": [{"rowNumber": 2, "cells": ["9007199254740993.01", "9223372036854775807"]},
                         {"rowNumber": 4, "cells": ["1.00", ""]}], "issues": []}

    def test_xlsx_submit_reuses_server_preview_and_original_row_keys(self):
        task = "12345678-1234-1234-1234-123456789abc"
        self.record["definition"]["tenantId"] = "tenant"
        client = Mock()
        client.login.return_value = {"user": {"id": "owner", "tenantId": "tenant"}}
        client.request.side_effect = [self.record, self.xlsx_preview(), {"status": "queued"}]
        with tempfile.TemporaryDirectory() as directory:
            workbook = Path(directory) / "import.xlsx"
            workbook.write_bytes(b"workbook fixture")
            mapping = Path(directory) / "mapping.json"
            mapping.write_text(json.dumps(self.mapping), encoding="utf-8")
            args = ["csv_import", "--url", "https://example.test", "--tenant", "tenant",
                    "--username", "owner", "--schema", "schema", "--xlsx", str(workbook),
                    "--sheet", "销售 + 收入", "--mapping", str(mapping), "--submit", task]
            with patch("sys.argv", args), patch("tools.csv_import.Client", return_value=client), \
                    patch("tools.csv_import.getpass.getpass"), patch("builtins.print"):
                self.assertEqual(main(), 0)
        preview = client.request.call_args_list[1]
        method, endpoint = preview.args
        self.assertEqual(method, "POST")
        self.assertEqual(urlsplit(endpoint).path, "/api/data/schemas/schema/import-preview")
        self.assertEqual(parse_qs(urlsplit(endpoint).query), {"format": ["xlsx"], "sheet": ["销售 + 收入"]})
        self.assertEqual(preview.kwargs, {"etag": "schema-etag", "binary": b"workbook fixture"})
        submit = client.request.call_args
        self.assertEqual(submit.args[:2], ("POST", "/api/data/csv-imports"))
        self.assertEqual(submit.kwargs, {"idempotency_key": task})
        self.assertEqual([(row["clientKey"], row["values"]) for row in submit.args[2]["chunks"][0]],
                         [("2", {"amount": "9007199254740993.01", "count": "9223372036854775807"}),
                          ("4", {"amount": "1.00"})])
        client.logout.assert_not_called()

    def test_xlsx_correction_preserves_remaining_original_worksheet_keys(self):
        task = "12345678-1234-1234-1234-123456789abc"
        self.record["definition"]["tenantId"] = "tenant"
        client = Mock()
        client.login.return_value = {"user": {"id": "owner", "tenantId": "tenant"}}
        failed = {"status": "failed", "totalChunks": 1, "completedChunks": 0,
                  "revision": 3, "skipped": [{"chunk": 1, "clientKey": "2"}]}
        client.request.side_effect = [self.record, self.xlsx_preview(), failed, {"status": "queued"}]
        with tempfile.TemporaryDirectory() as directory:
            workbook = Path(directory) / "correct.xlsx"
            workbook.write_bytes(b"workbook fixture")
            mapping = Path(directory) / "mapping.json"
            mapping.write_text(json.dumps(self.mapping), encoding="utf-8")
            args = ["csv_import", "--url", "https://example.test", "--tenant", "tenant",
                    "--username", "owner", "--schema", "schema", "--xlsx", str(workbook),
                    "--mapping", str(mapping), "--correct", task]
            with patch("sys.argv", args), patch("tools.csv_import.Client", return_value=client), \
                    patch("tools.csv_import.getpass.getpass"), patch("builtins.print"):
                self.assertEqual(main(), 0)
        method, path, correction = client.request.call_args.args
        self.assertEqual((method, path), ("PUT", f"/api/data/csv-imports/{task}/failed-chunk"))
        self.assertEqual(correction["revision"], 3)
        self.assertEqual([item["clientKey"] for item in correction["chunk"]], ["4"])
        client.logout.assert_called_once()

    def test_xlsx_preflight_rejects_formula_stale_preview_and_hidden_field(self):
        for update, message in (
            ({"issues": [{"rowNumber": 4, "column": 2, "code": "formula"}]}, "第 4 行、第 2 列.*formula"),
            ({"schemaEtag": "stale"}, "修订"),
            ({"fields": [{"id": "amount"}]}, "字段不可作为导入目标：count"),
            ({"rows": [{"rowNumber": 4, "cells": ["", ""]}]}, "第 4 行、第 1 列缺少必填值"),
            ({"rows": [{"rowNumber": 4, "cells": ["1.000", ""]}]}, "第 4 行、第 1 列类型校验失败"),
        ):
            with self.subTest(update=update):
                client = Mock()
                client.request.return_value = {**self.xlsx_preview(), **update}
                with self.assertRaisesRegex(ImportFailure, message):
                    prepare_xlsx(client, b"workbook", None, self.mapping, self.record, 25)
                client.request.assert_called_once()

    def test_client_sends_binary_with_original_origin_csrf_and_strong_etag(self):
        client = Client("https://example.test")
        client.csrf = "fixture-csrf"
        client.opener = Mock()
        client.opener.open.return_value.__enter__ = Mock(return_value=Mock(read=Mock(return_value=b'{"rows":[]}')))
        client.opener.open.return_value.__exit__ = Mock(return_value=False)
        result = client.request("POST", "/api/data/schemas/schema/import-preview?format=xlsx",
                                etag="schema-etag", binary=b"workbook")
        request = client.opener.open.call_args.args[0]
        self.assertEqual(request.data, b"workbook")
        self.assertEqual(request.get_header("Content-type"), "application/octet-stream")
        self.assertEqual(request.get_header("Origin"), "https://example.test")
        self.assertEqual(request.get_header("X-csrf-token"), "fixture-csrf")
        self.assertEqual(request.get_header("If-match"), '"schema-etag"')
        self.assertEqual(result, {"rows": []})

    def test_lost_response_reuses_exact_transaction_and_refuses_other_identity(self):
        chunks = prepare(b"amount,count\n1.00,1\n2.00,2\n", self.mapping, self.record, 1)

        class Client:
            attempts = []
            commits = {}

            def request(self, method, path, body):
                key = body["idempotencyKey"]
                self.attempts.append(key)
                if key in self.commits:
                    assert self.commits[key] == body
                else:
                    self.commits[key] = body
                    if len(self.commits) == 2:
                        raise ImportFailure("lost response")
                return {"committed": True, "status": "committed"}

        with tempfile.TemporaryDirectory() as directory:
            state = Path(directory) / "checkpoint.json"
            client = Client()
            with self.assertRaisesRegex(ImportFailure, "lost response"):
                apply(client, state, {"subject": "owner"}, chunks, lambda _: None)
            with self.assertRaisesRegex(ImportFailure, "状态文件"):
                apply(client, state, {"subject": "other"}, chunks)
            apply(client, state, {"subject": "owner"}, chunks, lambda _: None)
            self.assertEqual(len(client.attempts), 3)
            self.assertEqual(client.attempts[1], client.attempts[2])
            self.assertEqual(len(client.commits), 2)

    def test_submit_keeps_the_original_session_available_to_worker(self):
        task = "12345678-1234-1234-1234-123456789abc"
        self.record["definition"]["tenantId"] = "tenant"
        client = Mock()
        client.login.return_value = {"user": {"id": "owner", "tenantId": "tenant"}}
        client.request.side_effect = [self.record, {"id": task, "status": "queued"}]
        with tempfile.TemporaryDirectory() as directory:
            csv_file = Path(directory) / "import.csv"
            csv_file.write_text("amount,count\n1.00,1\n", encoding="utf-8")
            mapping = Path(directory) / "mapping.json"
            mapping.write_text('{"amount":"amount","count":"count"}', encoding="utf-8")
            args = ["csv_import", "--url", "https://example.test", "--tenant", "tenant",
                    "--username", "owner", "--schema", "schema", "--csv", str(csv_file),
                    "--mapping", str(mapping), "--submit", task]
            with patch("sys.argv", args), patch("tools.csv_import.Client", return_value=client), \
                    patch("tools.csv_import.getpass.getpass", return_value="password"), patch("builtins.print"):
                self.assertEqual(main(), 0)
        client.request.assert_called_with(
            "POST", "/api/data/csv-imports",
            {"schemaId": "schema", "schemaEtag": "schema-etag",
             "chunks": prepare(b"amount,count\n1.00,1\n", self.mapping, self.record, 25)},
            idempotency_key=task,
        )
        client.logout.assert_not_called()

    def test_mapped_import_uses_server_job_for_both_schema_modes(self):
        schema = self.record["definition"]["schema"]
        self.record["definition"]["tenantId"] = "tenant"
        schema["storageBinding"] = {"dataSourceId": "source", "table": "mapped", "idColumn": "id"}
        content = b"amount,count\n9007199254740993.01,1\n"
        for mode in ("schema_2_db", "db_2_schema"):
            schema["mode"] = mode
            chunks = prepare(content, self.mapping, self.record, 1)
            self.assertEqual(chunks[0][0]["values"]["amount"], "9007199254740993.01")
        client = Mock()
        client.login.return_value = {"user": {"id": "owner", "tenantId": "tenant"}}
        client.request.return_value = self.record
        with tempfile.TemporaryDirectory() as directory:
            csv_file = Path(directory) / "import.csv"
            csv_file.write_bytes(content)
            mapping = Path(directory) / "mapping.json"
            mapping.write_text('{"amount":"amount","count":"count"}', encoding="utf-8")
            args = ["csv_import", "--url", "https://example.test", "--tenant", "tenant", "--username", "owner",
                    "--schema", "schema", "--csv", str(csv_file), "--mapping", str(mapping),
                    "--apply", "--state", str(Path(directory) / "checkpoint.json")]
            with patch("sys.argv", args), patch("tools.csv_import.Client", return_value=client), \
                    patch("tools.csv_import.getpass.getpass", return_value="password"), patch("builtins.print"):
                self.assertEqual(main(), 1)
        client.request.assert_called_once_with("GET", "/api/metadata/definitions/schema")
        del schema["storageBinding"]
        with self.assertRaises(ImportFailure):
            prepare(content, self.mapping, self.record, 1)

    def test_correction_preserves_original_chunk_and_omits_previously_skipped_rows(self):
        task = "12345678-1234-1234-1234-123456789abc"
        self.record["definition"]["tenantId"] = "tenant"
        client = Mock()
        client.login.return_value = {"user": {"id": "owner", "tenantId": "tenant"}}
        client.request.side_effect = [self.record, {
            "status": "failed", "totalChunks": 2, "completedChunks": 1, "revision": 2,
            "skipped": [{"chunk": 1, "clientKey": "2"}, {"chunk": 2, "clientKey": "3"}],
        }, {"status": "queued"}]
        content = b"amount,count\n1.00,1\n2.00,2\n3.00,3\n4.00,4\n"
        with tempfile.TemporaryDirectory() as directory:
            csv_file = Path(directory) / "import.csv"
            csv_file.write_bytes(content)
            mapping = Path(directory) / "mapping.json"
            mapping.write_text('{"amount":"amount","count":"count"}', encoding="utf-8")
            args = ["csv_import", "--url", "https://example.test", "--tenant", "tenant",
                    "--username", "owner", "--schema", "schema", "--csv", str(csv_file),
                    "--mapping", str(mapping), "--correct", task, "--chunk-size", "2"]
            with patch("sys.argv", args), patch("tools.csv_import.Client", return_value=client), \
                    patch("tools.csv_import.getpass.getpass", return_value="password"), patch("builtins.print"):
                self.assertEqual(main(), 0)
        client.request.assert_called_with("PUT", f"/api/data/csv-imports/{task}/failed-chunk",
                                          {"revision": 2, "chunk": [prepare(content, self.mapping, self.record, 2)[1][1]]})
