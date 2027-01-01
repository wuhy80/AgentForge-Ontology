import unittest
from copy import deepcopy
from unittest.mock import Mock, call

from tools.knowledge_base.client import ImportFailure
from tools.ontology_enum_write import ROOT
from tools.ontology_family_publish import publish_family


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
        preview = dict(rootId="root", etag="d" * 64, members=members)
        published = dict(id="operation", rootId="root", tenantId="t", status="succeeded", planETag="d" * 64,
                         members=[dict(m, status="succeeded", statements=[]) for m in reversed(members)])
        return deepcopy([draft, preview, published, *rows])

    def run_publish(self, responses):
        self.client.request.side_effect = responses
        return publish_family(self.client, "t", self.current, self.expected, self.record)

    def test_binds_plan_to_root_draft_and_reads_entire_family(self):
        for pg in (False, True):
            replies = self.responses(pg)
            self.assertEqual(self.run_publish(replies), dict(root=replies[3], leaf=replies[4]))
            path = ROOT + "/root"
            self.assertEqual(self.client.request.call_args_list, [
                call("PUT", path + "/draft", self.expected["root"], etag="c" * 64),
                call("POST", path + "/family-preview", etag="a" * 64),
                call("POST", path + "/family-publish", {"planETag": "d" * 64}, etag="a" * 64),
                call("GET", path), call("GET", ROOT + "/leaf")])
            self.assertEqual([c.kwargs["stage"] for c in self.record.call_args_list],
                             ["updating", "draft", "publishing", "active"])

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
        for change in (lambda r: r[2].update(planETag="f" * 64), lambda r: r[2].update(status="committed"),
                       lambda r: r[2]["members"][0].update(etag="f" * 64),
                       lambda r: r[4].update(etag="f" * 64), lambda r: r[4]["definition"].update(name="other")):
            replies = self.responses()
            change(replies)
            with self.assertRaises(ImportFailure):
                self.run_publish(replies)
            self.assertEqual(self.record.call_args.kwargs["stage"], "publishing")
