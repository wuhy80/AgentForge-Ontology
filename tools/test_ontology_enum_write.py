from copy import deepcopy
import unittest
from unittest.mock import Mock, call

from tools.knowledge_base.client import ApiFailure, ImportFailure
from tools.ontology_enum_write import ROOT, publish_enum


class EnumWriteTests(unittest.TestCase):
    def setUp(self):
        self.item = dict(kind="enum", name="状态", description="选项", options={
            "z": {"name": "待办"}, "b": {"name": "完成"}, "a": {"name": "进行中"}})
        self.existing = [{"code": "z", "label": "待办"},
                         {"code": "old", "label": "历史", "deprecated": True}]
        self.added = [{"code": "a", "label": "进行中"}, {"code": "b", "label": "完成"}]
        self.definition = dict(id="key", categoryId="category", groupId="original", tenantId="tenant",
                               kind="enum", name="状态", description="选项", enum={"values": self.existing})
        self.current = dict(status="active", definition=self.definition, etag="before")
        self.client = Mock()
        self.events = []

    def responses(self, definition):
        draft = dict(status="draft", etag="after", definition=definition)
        return [draft, {"status": "preview"}, dict(status="succeeded", tenantId="tenant", definitionId="key"),
                dict(deepcopy(draft), status="active")]

    def publish(self, current):
        return publish_enum(self.client, "tenant", "category", "new", self.item, current,
                            lambda **event: self.events.append(event))

    def test_create_in_requested_group_and_sort_codes(self):
        result = dict(self.definition, groupId="new", enum={"values": self.added + self.existing[:1]})
        self.client.request.side_effect = self.responses(result)
        self.assertEqual(self.publish(None)["definition"], result)
        request = {k: v for k, v in result.items() if k not in ("tenantId", "id")}
        self.assertEqual(self.client.request.call_args_list[0], call("POST", ROOT, request))
        self.assertEqual([e["stage"] for e in self.events], ["creating", "draft", "publishing", "active"])

    def test_append_preserves_identity_order_group_and_retired_values(self):
        original = deepcopy(self.current)
        result = dict(self.definition, enum={"values": self.existing + self.added})
        self.client.request.side_effect = self.responses(result)
        self.assertEqual(self.publish(self.current)["definition"], result)
        self.assertEqual(self.current, original)
        self.assertEqual(self.client.request.call_args_list, [
            call("PUT", ROOT + "/key/draft", result, etag="before"),
            call("POST", ROOT + "/key/preview"),
            call("POST", ROOT + "/key/publish", etag="after"),
            call("GET", ROOT + "/key")])
        self.assertEqual([e["stage"] for e in self.events], ["updating", "draft", "publishing", "active"])

    def test_reject_changes_before_writes(self):
        for options in ({"z": {"name": "待办"}}, {"b": {"name": "完成"}},
                        {**self.item["options"], "z": {"name": "改名"}},
                        {**self.item["options"], "old": {"name": "复用"}},
                        {**self.item["options"], "x": {"name": "标签", "description": "说明"}}):
            self.item["options"] = options
            with self.assertRaises(ImportFailure):
                self.publish(self.current)
        self.client.request.assert_not_called()
        self.assertFalse(self.events)

    def test_conflict_never_retries_or_publishes(self):
        self.client.request.side_effect = ApiFailure(412, "conflict", "conflict")
        with self.assertRaises(ApiFailure):
            self.publish(self.current)
        self.assertEqual(self.client.request.call_count, 1)
        self.assertEqual(self.events[-1]["stage"], "updating")

    def test_stop_immediately_on_inconsistent_response(self):
        for index, changes in [(0, {"etag": "before"}), (0, {"etag": 1}), (0, {"definition": self.definition}),
                               (1, {"statements": ["unexpected"]}), (2, {"definitionId": "other"}),
                               (3, {"etag": "unexpected"}), (3, {"definition": self.definition})]:
            responses = self.responses(dict(self.definition, enum={"values": self.existing + self.added}))
            responses[index].update(changes)
            self.client.request.reset_mock()
            self.client.request.side_effect = responses
            with self.assertRaises(ImportFailure):
                self.publish(self.current)
            self.assertEqual(self.client.request.call_count, index + 1)
            self.assertNotEqual(self.events[-1]["stage"], "active")
