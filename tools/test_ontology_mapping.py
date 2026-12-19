from copy import deepcopy
import importlib.util
import io
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import Mock, patch
from uuid import uuid4

from tools.knowledge_base.client import ImportFailure
from tools.ontology_export import export_graph
from tools.ontology_facts import export_facts, projection
from tools.ontology_load_facts import main, sha
from tools.test_ontology_export import BASE, record


class MappingFixture(unittest.TestCase):
    def prepare(self, temporal=False, properties=None):
        from tools.ontology_check import read_graph
        from tools.ontology_import import plan_import, publish

        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        root = Path(folder.name)
        self.graph, self.receipt, self.facts = root / "source.nt", root / "receipt.jsonl", root / "facts.nt"
        field = dict(id="f", name="名称", dataType="string")
        source = {
            "a": record("a", "schema", dict(properties=[field])),
            "b": record("b", "schema", dict(baseSchemaRef={"id": "a"}, properties=[
                dict(field, inheritedFrom="a"), dict(id="x/y", name="数额", dataType="decimal")])),
            "c": record("c", "schema", dict(properties=[field])),
            "l": record("l", "link", dict(sourceSchemaId="b", targetSchemaId="c", forwardName="归档到",
                                          reverseName="来源", storageBinding={"mode": "managed"})),
        }
        if temporal:
            source["l"]["definition"]["link"].update(temporal=True, cardinality="N:1")
        if properties:
            source["l"]["definition"]["link"].update(properties=properties, cardinality="1:N", onDelete="restrict")
        self.graph.write_bytes(export_graph(source, BASE))
        selections = [["b", "f", "x/y"], ["c", "f"]]
        b = dict(id=str(uuid4()), schemaId="b", values={"f": "甲", "x/y": "9007199254740993.123"})
        c = dict(id=str(uuid4()), schemaId="c", values={"f": "乙"})
        client = Mock()
        pages = [dict(data=[row], hasMore=False) for row in (b, c, c)]
        if temporal:
            edge = dict(id=str(uuid4()), linkId="l", sourceId=b["id"], targetId=c["id"], etag="current",
                        validFrom="2050-01-01T00:00:00.123456Z")
            pages[-1] = dict(data=[edge], readableFields=[], hasMore=False)
        if properties:
            edge = dict(id=str(uuid4()), linkId="l", sourceId=b["id"], targetId=c["id"], etag="current",
                        values={properties[0]["id"]: "9007199254740993.123456789012"})
            pages[-1] = dict(data=[edge], readableFields=[p["id"] for p in properties], hasMore=False)
        client.request.side_effect = pages
        self.facts.write_bytes(export_facts(client, BASE, *projection(source, selections, ["l"])))
        self.url = "https://target.test"
        self.plan = plan_import(read_graph(self.graph), self.url, "target", "publisher", "新分类", "分组", ["l"])
        self.current = {}

        def api(method, path, body=None, etag=None):
            if path.endswith(("/groups", "/categories")):
                return dict(body, id=str(uuid4()), tenantId="target")
            if path.endswith("/definitions"):
                key = str(uuid4())
                definition = dict(deepcopy(body), id=key, tenantId="target")
                if "baseSchemaRef" in definition.get("schema", {}):
                    schema = definition["schema"]
                    parent = schema["baseSchemaRef"]["id"]
                    schema["properties"].append(dict(self.current[parent]["definition"]["schema"]["properties"][0],
                                                     inheritedFrom=parent))
                    schema["properties"].reverse()
                self.current[key] = dict(definition=definition, status="active", etag=sha(definition))
                return dict(self.current[key], status="draft")
            if path.endswith("/publish"):
                return dict(status="succeeded", tenantId="target", definitionId=path.split("/")[-2])
            if method == "GET":
                return self.current[path.split("/")[-1]]

        client.request.side_effect = api
        with self.receipt.open("w", encoding="utf8") as stream:
            result = publish(client, self.plan, stream)
        self.events = [json.loads(line) for line in self.receipt.read_text(encoding="utf8").splitlines()]
        self.batch, self.user = str(uuid4()), str(uuid4())
        self.args = ["load", str(self.facts), "--definitions", str(self.graph), "--definition-receipt",
                     str(self.receipt), "--url", self.url, "--tenant", "target", "--username", "writer",
                     "--user-id", self.user, "--category", result["categoryId"], "--iri-base", BASE,
                     "--batch", self.batch, "--select", "b", "f", "x/y", "--select", "c", "f", "--link", "l"]
        self.client = Mock(base_url=self.url, csrf="")
        self.client.login.return_value = dict(user=dict(id=self.user, username="writer", tenantId="target"))
        self.catalog = self.enterContext(patch("tools.ontology_load_facts.catalog", return_value=self.current))
        def connect(url):
            self.client.base_url = url.rstrip("/")
            return self.client

        self.enterContext(patch("tools.ontology_load_facts.Client", side_effect=connect))
        self.enterContext(patch("getpass.getpass", return_value=""))

    def invoke(self, *extra, fail=False):
        with patch("sys.argv", self.args + list(extra)), patch("sys.stdout", new_callable=io.StringIO) as out, \
                patch("sys.stderr", new_callable=io.StringIO) as err:
            self.assertEqual(main(), int(fail), err.getvalue())
        if fail:
            self.assertFalse(out.getvalue())
            return err.getvalue()
        return json.loads(out.getvalue())


@unittest.skipUnless(importlib.util.find_spec("rdflib"), "install tools/ontology-requirements.txt")
class MappingTests(MappingFixture):
    def setUp(self):
        self.prepare()

    def test_offline_plan_inherited_owner_exact_literals_and_replay(self):
        report = self.invoke()
        self.client.login.assert_not_called()
        self.catalog.assert_not_called()
        self.client.request.assert_not_called()
        mapping = report["mapping"]
        self.assertNotIn("9007199254740993", json.dumps(report))
        self.assertNotEqual(mapping[BASE+"field/a/f"], mapping[BASE+"field/c/f"])
        self.client.request.return_value = dict(atomic=True, status="committed", committed=True, replayed=True,
                                                results=[dict(clientKey="object-1"), dict(clientKey="object-0")],
                                                linkResults=[dict(clientKey="edge-0")])
        self.assertTrue(self.invoke("--apply", report["plan"])["replayed"])
        self.client.request.assert_called_once()
        method, path, body = self.client.request.call_args.args
        self.assertEqual((method, path, body["idempotencyKey"]), ("POST", "/api/data/transactions", "rdf-facts:"+self.batch))
        b, c = body["operations"]
        self.assertEqual(b["schemaId"], mapping[BASE+"schema/b"])
        self.assertEqual(b["values"], {mapping[BASE+"field/a/f"]: "甲", mapping[BASE+"field/b/x%2Fy"]: "9007199254740993.123"})
        self.assertEqual(c["values"], {mapping[BASE+"field/c/f"]: "乙"})
        self.assertEqual(body["links"], [dict(clientKey="edge-0", linkId=mapping[BASE+"link/l"],
                                              source=dict(clientKey=b["clientKey"]), target=dict(clientKey=c["clientKey"]))])

    def test_partial_duplicate_and_conflicting_receipts(self):
        for case in ("partial", "duplicate", "mismatch", "missing", "collision", "wrongField", "swapped", "group"):
            with self.subTest(case=case):
                events = deepcopy(self.events)
                if case == "partial":
                    events.pop()
                elif case == "duplicate":
                    events.insert(4, events[4])
                elif case == "mismatch":
                    events[5]["id"] = str(uuid4())
                elif case == "missing":
                    events[5]["fields"].clear()
                elif case == "collision":
                    events[7]["id"] = events[8]["id"] = events[5]["id"]
                elif case == "wrongField":
                    events[5]["fields"][BASE+"field/a/f"] = str(uuid4())
                elif case == "group":
                    events[2]["id"] = events[1]["id"]
                else:
                    events[5]["fields"], events[8]["fields"] = events[8]["fields"], events[5]["fields"]
                if case != "partial":
                    events[-1]["sha256"] = sha(events[:-1])
                self.receipt.write_text("".join(json.dumps(row)+"\n" for row in events), encoding="utf8")
                self.invoke(fail=True)
        self.receipt.write_text('{"stage":"start","stage":"start"}\n', encoding="utf8")
        self.assertIn("重复键", self.invoke(fail=True))
        self.client.login.assert_not_called()

    def test_changed_inputs_stop_before_login(self):
        digest = self.invoke()["plan"]
        for option in ("--username", "--user-id", "--batch", "--category", "--tenant", "--url", "--iri-base"):
            value = "https://other.test/" if option in ("--url", "--iri-base") else str(uuid4())
            self.invoke(option, value, "--apply", digest, fail=True)
        self.invoke("--select", "b", "f", fail=True)
        self.invoke("--link", "missing", fail=True)
        raw = self.facts.read_bytes()
        for changed in (raw.replace(b".123", b".124"), raw.replace(b"/field/a/", b"/field/b/"),
                        raw.replace(b"/link/l>", b"/link/z>"), raw + raw):
            self.facts.write_bytes(changed)
            self.invoke("--apply", digest, fail=True)
        self.facts.write_bytes(raw)
        self.graph.write_bytes(self.graph.read_bytes().replace(b'"a"', b'"renamed"'))
        self.invoke(fail=True)
        self.client.login.assert_not_called()

    def test_current_authorization_revision_and_topology_required(self):
        report = self.invoke()
        digest, mapping = report["plan"], report["mapping"]
        self.client.login.return_value["user"]["id"] = "other"
        self.invoke("--apply", digest, fail=True)
        self.catalog.assert_not_called()
        self.client.login.return_value["user"]["id"] = self.user
        for case in ("hidden", "revision", "disabled", "ordered", "endpoint", "readonly", "external", "owner"):
            records = deepcopy(self.current)
            self.catalog.return_value = records
            link = records[mapping[BASE+"link/l"]]
            fields = records[mapping[BASE+"schema/b"]]["definition"]["schema"]["properties"]
            if case == "hidden":
                del records[mapping[BASE+"schema/a"]]
            elif case == "revision":
                link["etag"] = "changed"
            elif case == "disabled":
                link["status"] = "disabled"
            elif case == "ordered":
                link["definition"]["link"]["ordered"] = True
            elif case == "endpoint":
                link["definition"]["link"]["targetSchemaId"] = mapping[BASE+"schema/b"]
            elif case == "readonly":
                fields[0]["readOnly"] = True
            elif case == "external":
                link["definition"]["link"]["storageBinding"]["mode"] = "junction"
            else:
                fields[0].pop("inheritedFrom")
            self.invoke("--apply", digest, fail=True)
        self.client.request.assert_not_called()

    def test_explicit_managed_links_only(self):
        from tools.ontology_check import read_graph
        from tools.ontology_import import plan_import
        args = (read_graph(self.graph), self.url, "target", "publisher", "新分类", "分组")
        self.assertNotIn("storageBinding", plan_import(*args)["definitions"][-1]["link"])
        for links in (["missing"], ["l", "l"]):
            with self.assertRaises(ImportFailure):
                plan_import(*args, links)

    def test_ambiguous_inherited_field_cannot_be_selected_by_label_or_id(self):
        from tools.ontology_mapping import select_mapping
        records = {"new": record("new", "schema", dict(properties=[
            dict(id="inherited", name="上级", inheritedFrom="parent"),
            dict(id="local", name="本级")]))}
        ids = {BASE+"schema/b": "new"}
        iris = {"inherited": BASE+"field/a/f", "local": BASE+"field/b/f"}
        for key in ("f", "本级"):
            with self.assertRaisesRegex(ImportFailure, "歧义"):
                select_mapping(records, ids, iris, BASE, [["b", key]], [])

    def test_object_only_and_no_name_fallback(self):
        self.args = self.args[:self.args.index("--link")]
        self.facts.write_bytes(b"\n".join(line for line in self.facts.read_bytes().splitlines()
                                           if b"/link/" not in line))
        self.assertEqual(self.invoke()["links"], 0)
        self.args[self.args.index("x/y")] = "数额"
        self.assertIn("缺少明确映射", self.invoke(fail=True))
        self.client.login.assert_not_called()


@unittest.skipUnless(importlib.util.find_spec("rdflib"), "install tools/ontology-requirements.txt")
class TemporalMappingTests(MappingFixture):
    def setUp(self):
        self.prepare(temporal=True)

    def test_mapped_interval_requires_explicit_storage_and_binds_exact_time(self):
        from tools.ontology_check import read_graph
        from tools.ontology_import import plan_import

        with self.assertRaisesRegex(ImportFailure, "managed-link"):
            plan_import(read_graph(self.graph), self.url, "target", "publisher", "新分类", "分组")
        report = self.invoke()
        link = report["mapping"][BASE+"link/l"]
        definition = self.current[link]["definition"]["link"]
        self.assertTrue(definition["temporal"])
        self.assertEqual(definition["cardinality"], "N:1")
        data = self.facts.read_bytes()
        self.facts.write_bytes(data.replace(b".123456Z", b".123457Z"))
        self.invoke("--apply", report["plan"], fail=True)
        self.client.login.assert_not_called()
        self.facts.write_bytes(data)
        self.assertEqual((report["intervals"], report["unbounded"]), (1, 1))
        left, right = str(uuid4()), str(uuid4())
        instance = dict(id=str(uuid4()), linkId=link, sourceId=left, targetId=right,
                        validFrom="2050-01-01T00:00:00.123456Z")
        self.client.request.return_value = dict(atomic=True, status="committed", committed=True,
                                                results=[dict(clientKey="object-1", id=right), dict(clientKey="object-0", id=left)],
                                                linkResults=[dict(clientKey="edge-0", instance=instance)])
        for change in (dict(validTo=""), dict(targetId=left), dict(validFrom="2050-01-01T00:00:00.123457Z")):
            with patch.dict(instance, change):
                self.assertIn("回执", self.invoke("--apply", report["plan"], fail=True))
        self.assertTrue(self.invoke("--apply", report["plan"])["committed"])
        body = self.client.request.call_args.args[2]
        self.assertEqual(body["links"], [dict(linkId=link, clientKey="edge-0", source=dict(clientKey="object-0"),
                                              target=dict(clientKey="object-1"), validFrom="2050-01-01T00:00:00.123456Z")])
        self.client.request.reset_mock()
        definition["temporal"] = False
        self.invoke("--apply", report["plan"], fail=True)
        self.client.request.assert_not_called()
