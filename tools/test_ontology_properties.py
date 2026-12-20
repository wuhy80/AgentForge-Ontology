from copy import deepcopy
import importlib.util
import json
import unittest
from unittest.mock import Mock, call, patch
from uuid import uuid4

from tools.knowledge_base.client import ImportFailure
from tools.ontology_export import export_graph
from tools.ontology_facts import export_facts, projection
from tools.ontology_load_facts import commit, review, sha, transaction
from tools.test_ontology_export import BASE, record
from tools.test_ontology_mapping import MappingFixture


DATA_CAPS = {"transactionLinkProperties": True}


def properties():
    return [dict(id=str(uuid4()), name=name, dataType=kind) for name, kind in
            (("成本", "decimal"), ("标记", "boolean"), ("数量", "int64"), ("备注", "string"))]


def committed(body):
    ids = {op["clientKey"]: str(uuid4()) for op in body["operations"]}
    results = [dict(clientKey=key, id=identity) for key, identity in ids.items()]
    edges = []
    for item in body["links"]:
        instance = dict(id=str(uuid4()), etag=str(uuid4()), linkId=item["linkId"],
                        sourceId=ids[item["source"]["clientKey"]], targetId=ids[item["target"]["clientKey"]])
        instance.update({key: item[key] for key in ("validFrom", "validTo") if key in item})
        edges.append(dict(clientKey=item["clientKey"], instance=instance))
    return dict(atomic=True, committed=True, status="committed", results=results[::-1], linkResults=edges[::-1])


class PropertyTests(unittest.TestCase):
    def setUp(self):
        self.props = properties()
        self.fields = [p["id"] for p in self.props]
        self.link = dict(sourceSchemaId="a", targetSchemaId="b", cardinality="1:N", onDelete="restrict",
                         forwardName="包含", reverseName="归属", storageBinding={"mode": "managed"}, properties=self.props)
        model = dict(mode="schema_2_db", storageLayout="single",
                     properties=[dict(id="f", name="字段", dataType="string")])
        self.records = {"a": record("a", "schema", model), "b": record("b", "schema", model),
                        "l": record("l", "link", self.link)}
        self.selected = [["a", "f"], ["b", "f"]]
        self.batch = str(uuid4())
        self.client = Mock(base_url="https://example.test")
        a, b, c = [str(uuid4()) for _ in range(3)]
        self.objects = [dict(hasMore=False, data=[dict(schemaId=key, id=i, values={"f": "x"}) for i in ids])
                        for key, ids in (("a", [a]), ("b", [b, c]))]
        self.values = dict(zip(self.fields, ["9007199254740993.123456789012", False, "-9223372036854775808", ""]))
        self.edge = dict(id=str(uuid4()), sourceId=a, targetId=b, linkId="l", etag="e", values=self.values)
        self.empty = dict(id=str(uuid4()), sourceId=a, targetId=c, linkId="l", etag="e")
        self.first = dict(readableFields=self.fields, data=[self.edge], hasMore=True, nextCursor="next")
        self.last = dict(readableFields=self.fields, data=[self.empty], hasMore=False)
        self.caps = dict(linkId="l", temporal=False, ordered=False, canQuery=True, readableFields=self.fields,
                         canCreate=True, writableFields=self.fields)

    def export(self):
        self.client.request.side_effect = self.objects + [self.first, self.last]
        return export_facts(self.client, BASE, *projection(self.records, self.selected, ["l"]))

    def plan(self, data):
        return transaction(data, BASE, self.records, self.selected, ["l"], self.batch)

    def test_roundtrip_preview_exact_values_optional_absence_and_empty_edge(self):
        data = self.export()
        self.assertNotIn("allIntervals", self.client.request.call_args.args[1])
        self.assertIn("cursor=next", self.client.request.call_args.args[1])
        self.assertEqual(data.count(b"/vocab/unset/"), 4)
        body = self.plan(data)
        populated, empty = sorted(body["links"], key=lambda item: "values" not in item)
        self.assertEqual(populated["values"], self.values)
        self.assertIs(populated["values"][self.fields[1]], False)
        self.assertEqual(populated["linkEtag"], self.records["l"]["etag"])
        self.assertNotIn("values", empty)
        self.assertEqual(empty["linkEtag"], self.records["l"]["etag"])
        self.assertNotIn("propertyPreview", json.dumps(body))
        self.assertEqual(body, self.plan(b"\n".join(reversed(data.splitlines()))))
        for invalid in (None, "", " ", 42):
            with patch.dict(self.records["l"], etag=invalid), self.assertRaisesRegex(ImportFailure, "ETag"):
                self.plan(data)

    @patch("tools.ontology_load_facts.catalog")
    def test_same_model_preview_and_replay_check_current_caps(self, catalog):
        data = self.export()
        catalog.return_value = self.records
        self.client.reset_mock(side_effect=True)
        self.client.request.return_value = self.caps
        args = self.client, "tenant", "user", "category", BASE, self.selected, ["l"], self.batch, data
        report = review(*args, None)
        self.assertTrue(report["canApply"])
        self.assertEqual((report["propertyEdges"], report["propertyValues"]), (2, 4))
        self.assertNotIn("9007199254740993", json.dumps(report))
        for change in (dict(canQuery=False), dict(canCreate=False), dict(readableFields=self.fields[:-1]),
                       dict(writableFields=self.fields[:-1]), dict(writableFields=self.fields*2),
                       dict(writableFields=self.fields+["unknown"]), dict(writableFields=None),
                       dict(temporal=True), dict(ordered=True), dict(linkId="other")):
            with patch.dict(self.caps, change), self.assertRaises(ImportFailure):
                review(*args, report["plan"])
        self.assertTrue(all(call.args[0] == "GET" for call in self.client.request.call_args_list))
        body = self.plan(data)
        response = committed(body)
        for replay in (False, True):
            self.client.request.side_effect = [self.caps, DATA_CAPS, dict(response, replayed=replay)]
            result = review(*args, report["plan"])
            self.assertTrue(result["committed"])
            self.assertIs(result["replayed"], replay)
            self.assertEqual(self.client.request.call_args_list[-2], call("GET", "/api/data/capabilities"))
            self.client.request.assert_called_with("POST", "/api/data/transactions", body)
        self.client.request.side_effect = [self.caps, {"transactionLinkProperties": False}]
        with self.assertRaisesRegex(ImportFailure, "transactionLinkProperties"):
            review(*args, report["plan"])
        self.client.request.assert_called_with("GET", "/api/data/capabilities")
        self.client.request.side_effect = [dict(self.caps, canCreate=False)]
        with self.assertRaisesRegex(ImportFailure, "无权"):
            review(*args, report["plan"])

    @patch("tools.ontology_load_facts.catalog")
    def test_only_assigned_fields_need_write_access_and_all_unset_needs_create(self, catalog):
        catalog.return_value = self.records
        for assigned in ({self.fields[1]: False}, {}):
            self.edge["values"] = assigned
            data = self.export()
            body = self.plan(data)
            self.client.reset_mock(side_effect=True)
            args = self.client, "tenant", "user", "category", BASE, self.selected, ["l"], self.batch, data
            caps = dict(self.caps, writableFields=list(assigned))
            self.client.request.side_effect = [caps, dict(caps, canCreate=False), caps, DATA_CAPS, committed(body)]
            report = review(*args, None)
            self.assertEqual((report["propertyEdges"], report["propertyValues"]), (2, len(assigned)))
            self.assertEqual([item["linkEtag"] for item in body["links"]], [self.records["l"]["etag"]]*2)
            self.assertEqual(sum("values" in item for item in body["links"]), len(assigned))
            with patch.dict(self.records["l"], etag=""), self.assertRaisesRegex(ImportFailure, "ETag"):
                self.plan(data)
            with self.assertRaisesRegex(ImportFailure, "无权"):
                review(*args, report["plan"])
            self.assertTrue(review(*args, report["plan"])["committed"])
            self.client.request.assert_called_with("POST", "/api/data/transactions", body)

    @patch("tools.ontology_load_facts.catalog")
    def test_service_must_explicitly_support_transaction_properties_before_post(self, catalog):
        catalog.return_value = self.records
        data = self.export()
        self.client.reset_mock(side_effect=True)
        self.client.request.return_value = self.caps
        args = self.client, "tenant", "user", "category", BASE, self.selected, ["l"], self.batch, data
        report = review(*args, None)
        self.client.request.assert_called_once_with("GET", "/api/data/links/l/write-capabilities")
        for caps in ({}, None, [], {"transactionLinkProperties": False}, {"transactionLinkProperties": None},
                     {"transactionLinkProperties": 1}, {"transactionLinkProperties": "true"}):
            with self.subTest(caps=caps):
                self.client.request.reset_mock()
                self.client.request.side_effect = [self.caps, caps]
                with self.assertRaisesRegex(ImportFailure, "transactionLinkProperties"):
                    review(*args, report["plan"])
                self.assertEqual(self.client.request.call_args_list, [
                    call("GET", "/api/data/links/l/write-capabilities"), call("GET", "/api/data/capabilities")])

    @patch("tools.ontology_load_facts.catalog")
    def test_fingerprint_binds_exact_values_declarations_and_target_revision(self, catalog):
        catalog.return_value = self.records
        data = self.export()
        self.client.reset_mock(side_effect=True)
        self.client.request.return_value = self.caps
        args = self.client, "tenant", "user", "category", BASE, self.selected, ["l"], self.batch
        digest = review(*args, data, None)["plan"]
        self.client.request.reset_mock()
        for changed in (data.replace(b".123456789012", b".123456789013"), data.replace(b'"false"', b'"true"')):
            with self.assertRaisesRegex(ImportFailure, "预览"):
                review(*args, changed, digest)
        for obj, change in ((self.records["l"], dict(etag="updated")), (self.props[0], dict(name="新名"))):
            with patch.dict(obj, change), self.assertRaisesRegex(ImportFailure, "预览"):
                review(*args, data, digest)
        self.client.request.assert_not_called()

    def test_mixed_graph_checks_metadata_only_on_first_commit_and_replay(self):
        base = dict(sourceSchemaId="a", targetSchemaId="b", storageBinding={"mode": "managed"}, cardinality="N:M")
        self.records["plain"] = record("plain", "link", base)
        self.records["time"] = record("time", "link", dict(base, temporal=True))
        interval = dict(self.empty, linkId="time", id=str(uuid4()), validFrom="2030-01-01T00:00:00.000001Z")
        links = ["l", "plain", "time"]
        self.client.request.side_effect = self.objects + [self.first, self.last, self.objects[1],
            dict(readableFields=[], data=[interval], hasMore=False)]
        data = export_facts(self.client, BASE, *projection(self.records, self.selected, links))
        body = transaction(data, BASE, self.records, self.selected, links, self.batch)
        self.assertEqual(len(body["links"]), 5)
        self.assertEqual(sum("values" in item for item in body["links"]), 1)
        self.assertEqual([item["linkId"] for item in body["links"] if "linkEtag" in item], ["l", "l"])
        report = dict(propertyEdges=2, intervals=1)
        response = committed(body)
        self.client.reset_mock(side_effect=True)
        self.client.request.return_value = {}
        with self.assertRaisesRegex(ImportFailure, "transactionLinkProperties"):
            commit(self.client, body, report)
        self.client.request.assert_called_once_with("GET", "/api/data/capabilities")
        self.client.request.reset_mock()
        self.client.request.side_effect = lambda method, path, payload=None: DATA_CAPS if method == "GET" else response
        self.assertTrue(commit(self.client, body, report)["committed"])
        self.assertEqual(self.client.request.call_args_list, [
            call("GET", "/api/data/capabilities"), call("POST", "/api/data/transactions", body)])
        instances = [r["instance"] for r in response["linkResults"]]
        left, right = [edge for edge in instances if edge["linkId"] == "l"]
        timed = next(edge for edge in instances if edge["linkId"] == "time")
        for replay in (False, True):
            response["replayed"] = replay
            with patch.dict(left, {}), self.assertRaisesRegex(ImportFailure, "回执"):
                del left["etag"]
                commit(self.client, body, report)
            for obj, change in ((left, dict(linkId="other")), (left, dict(id=right["id"])),
                                (left, dict(sourceId=left["targetId"])), (left, dict(values=self.values)),
                                (left, dict(validTo="")), (left, dict(etag="invalid")), (timed, dict(validFrom="wrong")),
                                (response, dict(replayed="true")), (response, dict(atomic=False)),
                                (response, dict(linkResults=response["linkResults"][:-1]))):
                with patch.dict(obj, change), self.assertRaisesRegex(ImportFailure, "回执"):
                    commit(self.client, body, report)

    def test_hidden_or_ambiguous_fields_even_on_empty_pages(self):
        self.last["data"] = []
        for fields in (None, [], self.fields[:2], self.fields[:-1]+self.fields[:1], self.fields+["extra"]):
            self.last["readableFields"] = fields
            with self.assertRaisesRegex(ImportFailure, "不可完整读取"):
                self.export()
            client = Mock()
            client.request.return_value = dict(self.caps, readableFields=fields)
            with self.assertRaisesRegex(ImportFailure, "不可完整读取"):
                export_graph(self.records, BASE, client)

    def test_bad_types_ranges_and_noncanonical_strings(self):
        for i, invalid in enumerate(([1.2, "01.2", "1e9", "9"*27, "0."+"1"*13], ["true", 0],
                                     ["-0", "01", "9223372036854775808", 2], [False, "字"*256])):
            for bad in [*invalid, None]:
                with patch.dict(self.values, {self.fields[i]: bad}), self.assertRaises(ImportFailure):
                    self.export()
        with patch.dict(self.values, {"undeclared": "x"}), self.assertRaises(ImportFailure):
            self.export()

    def test_missing_duplicate_wrong_type_scope_or_endpoints(self):
        data = self.export()
        line = next(line for line in data.splitlines(keepends=True) if b"/vocab/unset/" in line)
        for bad in (data + line, data.replace(line, b""), data.replace(b"/linkProperty/l/", b"/linkProperty/x/", 1),
                    data.replace(b"#decimal>", b"#string>"), data.replace(b"1:N", b"N:M"),
                    data.replace(b"/unset/int64", b"/unset/string"), data.replace(b"9007199254740993.", b"01.")):
            with self.assertRaises(ImportFailure):
                self.plan(bad)
        self.empty["targetId"] = self.edge["targetId"]
        with self.assertRaisesRegex(ImportFailure, "基数"):
            self.export()

    def test_invalid_definitions_and_complex_combinations(self):
        for change in (dict(properties=self.props*5), dict(properties=self.props*2),
                       dict(properties=[self.props[0], dict(self.props[1], name="成本")]),
                       dict(properties=[dict(self.props[0], dataType="timestamp")]),
                       dict(temporal=True, ordered=True), dict(topology="dag"), dict(ordered=True, composition=True),
                       dict(composition=True, temporal=True), dict(contextSchemaId="a"), dict(storageBinding={"mode": "junction"})):
            with patch.dict(self.link, change):
                with self.assertRaises(ImportFailure):
                    self.export()
                with self.assertRaises(ImportFailure):
                    export_graph(self.records, BASE)

    @unittest.skipUnless(importlib.util.find_spec("rdflib"), "RDFLib")
    def test_graph_requires_ownership_index_and_cardinality(self):
        from rdflib import Graph
        from tools.ontology_check import check_graph
        from tools.ontology_import import plan_import

        data = export_graph(self.records, BASE)
        graph = Graph().parse(data=data, format="nt")
        self.assertEqual(check_graph(graph)["linkProperties"], 4)
        with self.assertRaisesRegex(ImportFailure, "managed-link"):
            plan_import(graph, self.client.base_url, "tenant", "user", "目标", "分组")
        for bad in (data.replace(b"linkProperty/l/", b"linkProperty/b/"),
                    data.replace(b'propertyIndex> "1"', b'propertyIndex> "0"'),
                    data.replace(b'propertyCount> "4"', b'propertyCount> "2"'),
                    data.replace(b"#decimal>", b"#dateTime>"),
                    b"\n".join(line for line in data.splitlines() if b"propertyCardinality" not in line)):
            with self.assertRaises(ImportFailure):
                check_graph(Graph().parse(data=bad, format="nt"))


@unittest.skipUnless(importlib.util.find_spec("rdflib"), "RDFLib")
class PropertyMappingTests(MappingFixture):
    def setUp(self):
        self.props = properties()
        self.prepare(properties=self.props)

    def test_complete_mapping_exact_target_values_and_metadata_replay(self):
        report = self.invoke()
        mapping = report["mapping"]
        target = mapping[BASE+"link/l"]
        link = self.current[target]["definition"]["link"]
        self.assertEqual(link["cardinality"], "1:N")
        for original, new in zip(self.props, link["properties"], strict=True):
            key = mapping[BASE+"linkProperty/l/"+original["id"]]
            self.assertNotEqual(key, original["id"])
            self.assertEqual(new, dict(original, id=key))
        self.assertEqual(report["propertyValues"], 1)
        self.assertTrue(report["canApply"])
        self.client.login.assert_not_called()
        self.client.request.assert_not_called()
        fields = [p["id"] for p in link["properties"]]
        caps = dict(linkId=target, canQuery=True, canCreate=True, temporal=False, ordered=False,
                    readableFields=fields, writableFields=fields[:1])
        requests = []

        def api(method, path, body=None):
            if (method, path) == ("GET", "/api/data/capabilities"):
                return DATA_CAPS
            if method == "GET":
                self.assertEqual(path, "/api/data/links/"+target+"/write-capabilities")
                return caps
            self.assertEqual((method, path), ("POST", "/api/data/transactions"))
            requests.append(deepcopy(body))
            if len(requests) == 1:
                self.response = committed(body)
            return dict(self.response, replayed=len(requests) > 1)

        self.client.request.side_effect = api
        for change in (dict(writableFields=[self.props[0]["id"]]), dict(writableFields=fields[1:]),
                       dict(readableFields=fields[:-1]), dict(canCreate=False)):
            with patch.dict(caps, change):
                self.invoke("--apply", report["plan"], fail=True)
        self.assertFalse(requests)
        for replay in (False, True):
            result = self.invoke("--apply", report["plan"])
            self.assertTrue(result["committed"])
            self.assertIs(result["replayed"], replay)
            self.assertNotIn("9007199254740993", json.dumps(result))
        self.assertEqual(len(requests), 2)
        self.assertEqual(requests[0], requests[1])
        self.assertEqual(requests[0]["idempotencyKey"], "rdf-facts:"+self.batch)
        self.assertEqual(requests[0]["links"], [
            dict(clientKey="edge-0", linkId=target, linkEtag=self.current[target]["etag"],
                 values={fields[0]: "9007199254740993.123456789012"},
                 source=dict(clientKey="object-0"), target=dict(clientKey="object-1"))])

    def test_all_unset_mapped_edge_still_binds_target_link_revision(self):
        data = self.facts.read_bytes()
        value = b'"9007199254740993.123456789012"^^<http://www.w3.org/2001/XMLSchema#decimal>'
        self.facts.write_bytes(data.replace(value, f"<{BASE}vocab/unset/decimal>".encode()))
        report = self.invoke()
        self.assertEqual((report["propertyEdges"], report["propertyValues"]), (1, 0))
        target = report["mapping"][BASE+"link/l"]
        fields = [report["mapping"][BASE+"linkProperty/l/"+p["id"]] for p in self.props]
        caps = dict(linkId=target, canQuery=True, canCreate=True, temporal=False, ordered=False,
                    readableFields=fields, writableFields=[])
        self.client.request.side_effect = [caps, {"transactionLinkProperties": False}]
        self.assertIn("transactionLinkProperties", self.invoke("--apply", report["plan"], fail=True))
        self.assertEqual(self.client.request.call_args_list, [
            call("GET", "/api/data/links/"+target+"/write-capabilities"), call("GET", "/api/data/capabilities")])

        def api(method, path, body=None):
            if method == "GET":
                return DATA_CAPS if path == "/api/data/capabilities" else caps
            return committed(body)

        self.client.request.side_effect = api
        self.assertTrue(self.invoke("--apply", report["plan"])["committed"])
        method, path, body = self.client.request.call_args.args
        self.assertEqual((method, path), ("POST", "/api/data/transactions"))
        edge, = body["links"]
        self.assertEqual((edge["linkId"], edge["linkEtag"]), (target, self.current[target]["etag"]))
        self.assertNotIn("values", edge)

    def test_stale_definition_or_rebound_property_fails_before_write(self):
        report = self.invoke()
        target = report["mapping"][BASE+"link/l"]
        record = self.current[target]
        props = record["definition"]["link"]["properties"]
        for obj, change in ((record, dict(etag="new")), (props[0], dict(id=props[1]["id"])),
                            (props[0], dict(dataType="string"))):
            with patch.dict(obj, change):
                self.invoke("--apply", report["plan"], fail=True)
        self.client.request.assert_not_called()
        self.client.login.reset_mock()
        data = self.facts.read_bytes()
        self.facts.write_bytes(data.replace(b"123456789012", b"123456789013"))
        self.invoke("--apply", report["plan"], fail=True)
        self.facts.write_bytes(data)
        active = next(e for e in self.events if e["stage"] == "active" and e["id"] == target)
        active["fields"][BASE+"linkProperty/l/"+self.props[0]["id"]] = props[1]["id"]
        self.events[-1]["sha256"] = sha(self.events[:-1])
        self.receipt.write_text("".join(json.dumps(row)+"\n" for row in self.events), encoding="utf8")
        self.invoke(fail=True)
        self.client.login.assert_not_called()
        self.client.request.assert_not_called()
