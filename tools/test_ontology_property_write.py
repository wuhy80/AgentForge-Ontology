from copy import deepcopy
import unittest
from uuid import UUID

from tools.knowledge_base.client import ImportFailure
from tools.ontology_property_write import link_properties


GROUP = "11111111-2222-4333-8444-555555555555"


def projection(count=4):
    ranges = ("long", "string", "boolean", "decimal")
    return dict(name="供货", kind="link", propertyCardinality="1:N", properties={
        f"p{i}": dict(name=f"P{i}", index=i, range=ranges[i % 4], description="")
        for i in reversed(range(count))})


class LinkPropertyWriteTests(unittest.TestCase):
    def test_order_types_identity_and_input_unchanged(self):
        item = projection()
        original = deepcopy(item)
        result = link_properties(item, GROUP)
        self.assertEqual([p["name"] for p in result], ["P0", "P1", "P2", "P3"])
        self.assertEqual([p["dataType"] for p in result], ["int64", "string", "boolean", "decimal"])
        self.assertEqual(len({p["id"] for p in result}), 4)
        self.assertTrue(all(UUID(p["id"]).version == 5 for p in result))
        self.assertEqual(item, original)
        self.assertEqual(link_properties(item, GROUP), result)
        self.assertNotEqual(link_properties(item, "22222222-2222-4333-8444-555555555555"), result)
        self.assertNotEqual(link_properties(dict(item, name="采购"), GROUP), result)
        item["properties"]["p0"]["index"] = 1
        item["properties"]["p1"]["index"] = 0
        self.assertEqual(link_properties(item, GROUP), [result[1], result[0], *result[2:]])

    def test_budget_group_and_cardinality(self):
        self.assertEqual(len(link_properties(projection(16), GROUP)), 16)
        for item in (projection(0), projection(17), dict(projection(), propertyCardinality="1:M")):
            with self.assertRaises(ImportFailure):
                link_properties(item, GROUP)
        with self.assertRaises(ImportFailure):
            link_properties(projection(), "invalid")

    def test_rejects_unrepresentable_or_ambiguous_properties(self):
        for change in (dict(index=True), dict(index=-1), dict(index=1), dict(index=4),
                       dict(range="dateTime"), dict(range="int64"), dict(name="P1"),
                       dict(description="无法保留"), dict(enum="状态"), dict(id="source")):
            item = projection()
            item["properties"]["p0"].update(change)
            with self.subTest(change=change), self.assertRaises(ImportFailure):
                link_properties(item, GROUP)
        for title in (" a", "a\n", "a"*129, "e\u0301"):
            item = projection(1)
            item["properties"] = {title: dict(name=title, index=0, range="long")}
            with self.assertRaises(ImportFailure):
                link_properties(item, GROUP)
