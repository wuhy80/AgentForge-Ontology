import io
import json
import unittest
from urllib.error import HTTPError
from copy import deepcopy
from unittest.mock import Mock, call

from tools.knowledge_base.client import ApiFailure, Client, ImportFailure
from tools.ontology_enum_write import ROOT
from tools.ontology_family_publish import publish_family


PLAN = "c68cc44610ce64c3b8953be2cb10cdf262adbb37aa5f2e2be7574f9a716547d0"
OPERATION = "4d85b68e-0200-44c3-882f-273f21773abc"
MIDDLE_PLAN = "ae87d3ed9ceff1be96220292f277248b70c09436f363d12cfa9e9e4a9ea13506"


class FamilyPublishTests(unittest.TestCase):
    def responses(self, pg=False):
        self.client, self.record = Mock(), Mock()
        self.current, self.expected = {}, {}
        members, rows = [], []
        for key, physical, tag in (("root", "956e6e33fe8b21fbf3e7e43d41c30486", "a" * 64),
                                   ("leaf", "8673a2e7a7228b6571bba26c3e7bf81d", "b" * 64)):
            base = dict(id=key, name=key, tenantId="t", schema=dict(properties=[dict(id="old")]))
            self.current[key] = dict(definition=base, status="active", etag="c" * 64)
            definition = self.expected[key] = deepcopy(base)
            prop = dict(id="field", dataType="int64", nullable=True)
            if key == "leaf":
                prop.update(inheritedFrom="root")
            definition["schema"]["properties"].append(prop)
            rows.append(dict(definition=definition, etag=tag, status="active"))
            field = "f_d99df5e0eaa52c6ebe468f5360ec0417"
            if pg:
                table = f'public."af_s_{physical}"'
                statements = [f'ALTER TABLE {table} ADD COLUMN "{field}" bigint',
                              f'UPDATE {table} SET "{field}"=$1,"etag"=gen_random_uuid()::text WHERE "tenant_id"=$2']
            else:
                table = f"`af_s_{physical}`"
                statements = [f"ALTER TABLE {table} ADD COLUMN `{field}` bigint NULL",
                              f"UPDATE {table} SET `{field}`=?,`etag`=UUID() WHERE `tenant_id`=?"]
            members.append(dict(definitionId=key, name=key, etag=tag, previousETag="c" * 64,
                                status="preview", statements=statements))
        draft = dict(rows[0], status="draft")
        preview = dict(rootId="root", etag=PLAN, members=members)
        published = dict(id=OPERATION, rootId="root", tenantId="t", status="succeeded", planETag=PLAN,
                         members=[dict(m, status="succeeded", statements=[]) for m in reversed(members)])
        return deepcopy([draft, preview, published, *rows])

    def run_publish(self, responses, **options):
        self.client.request.side_effect = responses
        return publish_family(self.client, "t", self.current, self.expected, self.record, **options)

    def test_binds_plan_to_root_draft_and_reads_entire_family(self):
        for pg in (False, True):
            replies = self.responses(pg)
            self.assertEqual(self.run_publish(replies), dict(root=replies[3], leaf=replies[4]))
            path = ROOT + "/root"
            self.assertEqual(self.client.request.call_args_list, [
                call("PUT", path + "/draft", self.expected["root"], etag="c" * 64),
                call("POST", path + "/family-preview", etag="a" * 64),
                call("POST", path + "/family-publish", {"planETag": PLAN}, etag="a" * 64),
                call("GET", path), call("GET", ROOT + "/leaf")])
            self.assertEqual([c.kwargs["stage"] for c in self.record.call_args_list],
                             ["updating", "draft", "publishing", "family_publication", "active"])
            self.assertEqual(self.record.call_args_list[-2], call(stage="family_publication", publicationId=OPERATION))

    def test_api_failure_records_only_matching_operation_id(self):
        for changes in ({}, {"id": "bad/path"}, {"planETag": "0" * 64}, {"rootId": "other"}, {"tenantId": "x"}):
            replies = self.responses()
            publication = dict(replies[2], error="private details", **changes)
            response = dict(error=dict(code="schema_family_activation_pending", message="pending"),
                            publication=publication)
            client = Client("https://example.test")
            client.opener = Mock()
            client.opener.open.side_effect = HTTPError("https://example.test", 503, "pending", {},
                                                       io.BytesIO(json.dumps(response).encode()))
            with self.assertRaises(ApiFailure) as captured:
                client.request("POST", ROOT + "/root/family-publish")
            failure = captured.exception
            self.assertEqual(set(failure.publication), {"id", "tenantId", "rootId", "planETag"})
            with self.assertRaises(ApiFailure):
                self.run_publish([*replies[:2], failure])
            self.assertNotIn("private details", str(self.record.call_args_list))
            if changes:
                self.assertEqual(self.record.call_args.kwargs["stage"], "publishing")
            else:
                self.record.assert_called_with(stage="family_publication", publicationId=OPERATION)

    def test_abstract_parent_requires_physical_addition_and_preserves_flag(self):
        for pg in (False, True):
            for omit in (False, True):
                replies = self.responses(pg)
                for definition in (self.current["root"]["definition"], self.expected["root"],
                                   replies[0]["definition"], replies[3]["definition"]):
                    definition["schema"]["abstract"] = True
                if omit:
                    replies[1]["members"][0]["statements"] = []
                    with self.assertRaisesRegex(ImportFailure, "表变更"):
                        self.run_publish(replies)
                    self.assertEqual(self.client.request.call_count, 2)
                else:
                    rows = self.run_publish(replies)
                    self.assertTrue(rows["root"]["definition"]["schema"]["abstract"])

    def test_rejects_abstract_conversion_before_saving_draft(self):
        for key in ("root", "leaf"):
            for previous in (False, True):
                replies = self.responses()
                self.current[key]["definition"]["schema"]["abstract"] = previous
                self.expected[key]["schema"]["abstract"] = not previous
                with self.assertRaisesRegex(ImportFailure, "抽象性质"):
                    self.run_publish(replies)
                self.client.request.assert_not_called()
                self.record.assert_not_called()

    def test_middle_addition_binds_ancestor_revision_without_writing_ancestor(self):
        for revision in ("e", "f"):
            replies = self.responses()
            ancestor = dict(definition=dict(id="top"), status="active", etag=revision * 64)
            self.expected["root"]["schema"]["ancestorIds"] = ["top"]
            replies[0]["definition"]["schema"]["ancestorIds"] = ["top"]
            replies[1]["etag"] = replies[2]["planETag"] = MIDDLE_PLAN
            if revision == "e":
                rows = self.run_publish(replies, ancestors=[ancestor])
                self.assertEqual(set(rows), {"root", "leaf"})
                self.assertEqual(self.client.request.call_count, 5)
            else:
                with self.assertRaisesRegex(ImportFailure, "预览摘要"):
                    self.run_publish(replies, ancestors=[ancestor])
                self.assertEqual(self.client.request.call_count, 2)

    def test_enum_readback_requires_expansion_and_returns_stored_definitions(self):
        values = [dict(code="A", label="有效")]
        choice = dict(id="target", tenantId="t", categoryId="c", kind="enum", enum=dict(values=values))
        enums = {"status": dict(definition=choice, status="active", etag="version")}
        for stale in (False, True):
            replies = self.responses()
            for definition in self.expected.values():
                definition["categoryId"] = "c"
                definition["schema"]["properties"][-1].update(dataType="string", enumId="target")
            replies[0]["definition"] = self.expected["root"]
            for member in replies[1]["members"]:
                sql = member["statements"]
                sql[0] = sql[0].replace("bigint", "varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin")
            for row in replies[3:]:
                row["definition"] = deepcopy(self.expected[row["definition"]["id"]])
                row["definition"]["schema"]["properties"][-1].update(enumValues=values, enumEtag="version")
            if stale:
                replies[4]["definition"]["schema"]["properties"][-1]["enumEtag"] = "stale"
                with self.assertRaisesRegex(ImportFailure, "发布后成员"):
                    self.run_publish(replies, enums=enums)
            else:
                rows = self.run_publish(replies, enums=enums)
                self.assertEqual({key: row["definition"] for key, row in rows.items()}, self.expected)

    def test_preview_drift_stops_before_publish(self):
        for change in (lambda p: p.update(changeKind="metadata-v1"), lambda p: p.update(etag=""),
                       lambda p: p["members"].pop(), lambda p: p["members"][0].update(etag="f" * 64),
                       lambda p: p["members"][1].update(previousETag="f" * 64),
                       lambda p: p["members"][1].update(p["members"][0]),
                       lambda p: p["members"][1].update(statements=p["members"][0]["statements"])):
            replies = self.responses()
            change(replies[1])
            with self.assertRaises(ImportFailure):
                self.run_publish(replies)
            self.assertEqual(self.client.request.call_count, 2)
            self.assertEqual(self.record.call_args.kwargs["stage"], "draft")

    def test_unconfirmed_family_never_records_active(self):
        for change in (lambda r: r[2].update(planETag="f" * 64), lambda r: r[2].update(id="../invalid"),
                       lambda r: r[2].update(status="committed"),
                       lambda r: r[2]["members"][0].update(etag="f" * 64),
                       lambda r: r[4].update(etag="f" * 64), lambda r: r[4]["definition"].update(name="other")):
            replies = self.responses()
            change(replies)
            with self.assertRaises(ImportFailure):
                self.run_publish(replies)
            matched = replies[2]["planETag"] == PLAN and replies[2]["id"] == OPERATION
            self.assertEqual(self.record.call_args.kwargs["stage"], "family_publication" if matched else "publishing")
