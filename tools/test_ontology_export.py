import io
import importlib.util
import json
from pathlib import Path
import tempfile
import threading
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import parse_qs, urlsplit
from unittest.mock import patch

from tools.knowledge_base.client import ImportFailure
from tools.ontology_export import OWL, RDFS, catalog, export_graph, main, namespace


BASE = "https://example.test/ontology/"


def record(identity, kind, body, status="active", **extra):
    return {"definition": {"id": identity, "tenantId": "tenant", "categoryId": "category",
                           "kind": kind, "name": identity, kind: body, **extra},
            "etag": identity + "-current", "status": status}


class ExportTests(unittest.TestCase):
    def test_null_properties_export_only_for_abstract_schema(self):
        item = record("root", "schema", dict(abstract=True, properties=None))
        graph = export_graph({"root": item}, BASE)
        self.assertIn(b'vocab/abstract> "true"', graph)
        self.assertIsNone(item["definition"]["schema"]["properties"])
        item["definition"]["schema"]["abstract"] = False
        with self.assertRaises(ImportFailure):
            export_graph({"root": item}, BASE)

    @unittest.skipUnless(importlib.util.find_spec("rdflib"), "optional RDFLib interoperability check")
    def test_graph_parses_as_rdf_and_keeps_literal_value(self):
        from rdflib import Graph, Literal, URIRef

        title = '线一 "引号"\n线二 \t\\ 😀'
        entry = record("item", "schema", {"properties": []}, name=title)
        graph = Graph().parse(data=export_graph({"item": entry}, BASE).decode(), format="nt")
        self.assertIn((URIRef(BASE + "schema/item"), URIRef(RDFS + "label"), Literal(title)), graph)

    def test_graph_preserves_stable_identity_and_visible_references(self):
        field = {"id": "stable", "name": '说明 "行"\n第二行', "dataType": "string", "enumId": "states"}
        properties = [field, {"id": "deleted-field", "deprecated": True},
                      {"id": "secret-file", "fileKind": "document"}]
        parent = record("parent", "schema", {"properties": properties, "storageBinding": {"table": "private-table"}})
        child = record("child", "schema", {"properties": [{**field, "inheritedFrom": "parent"}],
                                           "baseSchemaRef": {"id": "parent"}})
        enum = record("states", "enum", {"values": [{"code": "a/b", "label": "现用"},
                                                   {"code": "hidden-old", "label": "废弃", "deprecated": True}]})
        relation = {"sourceSchemaId": "parent", "targetSchemaId": "child", "forwardName": "正向", "reverseName": "反向"}
        rows = {
            "parent": parent, "child": child, "states": enum, "reference": record("reference", "link", relation),
            "hidden-link": record("hidden-link", "link", {**relation, "targetSchemaId": "hidden-schema"}),
            "hidden-context": record("hidden-context", "link", {**relation, "contextSchemaId": "hidden-schema"}),
            "disabled": record("disabled", "schema", {"properties": []}, "disabled"),
        }
        text = export_graph(rows, BASE).decode()
        self.assertIn(f"<{BASE}schema/child> <{RDFS}subClassOf> <{BASE}schema/parent>", text)
        self.assertIn(f"<{BASE}field/parent/stable> <{RDFS}label> \"说明 \\\"行\\\"\\n第二行\"", text)
        self.assertIn(f"<{BASE}link/reference> <{RDFS}range> <{BASE}schema/child>", text)
        self.assertIn(f"<{BASE}enum/states/value/a%2Fb>", text)
        for secret in ("hidden-link", "hidden-context", "hidden-schema", "disabled", "private-table", "hidden-old", "deleted-field", "secret-file"):
            self.assertNotIn(secret, text)
        parent["definition"]["name"] = "改名"
        self.assertIn(f"<{BASE}schema/parent> <{RDFS}label> \"改名\"", export_graph(rows, BASE).decode())

    def test_export_rejects_repeated_cursor_and_wrong_tenant(self):
        first = record("schema", "schema", {"properties": []})

        class RepeatingClient:
            def request(self, method, path):
                return {"data": [first], "nextCursor": "schema", "hasMore": True}

        with self.assertRaisesRegex(ImportFailure, "重复"):
            catalog(RepeatingClient(), "tenant", "category")
        with self.assertRaisesRegex(ImportFailure, "超出范围"):
            catalog(RepeatingClient(), "other", "category")
        for value in ("http://example.test/", "https://example.test/../", "https://user@example.test/", "https://example.test/a>"):
            with self.assertRaises(ImportFailure):
                namespace(value)

    def test_cli_uses_session_current_pages_and_rechecks_before_writing(self):
        def scenario(changed, destination=None):
            calls = []

            class Handler(BaseHTTPRequestHandler):
                def log_message(self, *_):
                    pass

                def respond(self, data, cookie=None):
                    self.send_response(200)
                    if cookie:
                        self.send_header("Set-Cookie", cookie)
                    self.end_headers()
                    self.wfile.write(json.dumps(data).encode())

                def do_POST(self):
                    if self.path.endswith("/login"):
                        self.rfile.read(int(self.headers["Content-Length"]))
                        self.respond({"user": {"tenantId": "tenant"}, "csrfToken": "csrf"}, "session=fixture; Path=/")
                    else:
                        calls.append(("logout", self.headers.get("X-CSRF-Token")))
                        self.respond({})

                def do_GET(self):
                    filters = parse_qs(urlsplit(self.path).query)
                    calls.append((filters, self.headers.get("Cookie")))
                    rows = [record("schema", "schema", {"properties": []})] if filters["kind"] == ["schema"] else []
                    if rows and changed and len(calls) > 3:
                        rows[0]["etag"] = "changed"
                    self.respond({"data": rows, "hasMore": False, "nextCursor": ""})

            with ThreadingHTTPServer(("127.0.0.1", 0), Handler) as server:
                thread = threading.Thread(target=server.serve_forever, daemon=True)
                thread.start()
                output = io.BytesIO()
                args = ["ontology_export", "--url", f"http://127.0.0.1:{server.server_port}", "--tenant", "tenant",
                        "--username", "reader", "--category", "category", "--iri-base", BASE]
                if destination is not None:
                    args += ["--output", str(destination)]
                try:
                    with patch("sys.argv", args), patch("tools.ontology_export.getpass.getpass", return_value="fixture"), \
                            patch("sys.stdout", io.TextIOWrapper(output)), patch("sys.stderr", io.StringIO()):
                        status = main()
                        text = output.getvalue().decode()
                finally:
                    server.shutdown()
                    thread.join()
            self.assertEqual(len(calls), 7)
            for filters, cookie in calls[:-1]:
                self.assertEqual(filters["view"], ["current"])
                self.assertEqual(filters["categoryId"], ["category"])
                self.assertEqual(cookie, "session=fixture")
            self.assertEqual(calls[-1], ("logout", "csrf"))
            return status, text

        status, text = scenario(False)
        self.assertEqual(status, 0)
        self.assertIn(f"<{OWL}Class>", text)
        self.assertEqual(scenario(True), (1, ""))
        with tempfile.TemporaryDirectory() as temp:
            destination = Path(temp) / "ontology.nt"
            self.assertEqual(scenario(True, destination), (1, ""))
            self.assertFalse(destination.exists())
            self.assertEqual(scenario(False, destination), (0, ""))
            self.assertEqual(destination.read_text(encoding="utf-8"), text)
            self.assertEqual(scenario(False, destination), (1, ""))
            self.assertEqual(destination.read_text(encoding="utf-8"), text)
