import unittest
from unittest.mock import Mock
from urllib.parse import parse_qs, urlsplit

from tools.ontology_target import ImportFailure, read_target


def category(key="c"):
    return {"id": key, "tenantId": "t", "name": "目标"}


def definition(key="d", kind="schema", status="active"):
    return {"definition": {**category(key), "categoryId": "c", "groupId": "g",
                           "kind": kind, kind: {}}, "etag": key, "status": status}


def page(*items, cursor=""):
    return {"data": list(items), "hasMore": bool(cursor), "nextCursor": cursor}


def client(*pages):
    return Mock(request=Mock(side_effect=pages))


class TargetTest(unittest.TestCase):
    def test_null_properties_only_normalized_for_abstract_schema(self):
        abstract, concrete = definition("a"), definition("b")
        abstract["definition"]["schema"].update(abstract=True, properties=None)
        concrete["definition"]["schema"]["properties"] = None
        api = client(page(category()), page(abstract, concrete), page())
        rows = read_target(api, "t", "c")["current"]
        self.assertEqual(rows["a"]["definition"]["schema"]["properties"], [])
        self.assertEqual(rows["a"]["etag"], "a")
        self.assertIsNone(rows["b"]["definition"]["schema"]["properties"])

    def test_all_kinds_and_views(self):
        current = [definition(str(i), kind) for i, kind in enumerate(
            ("schema", "enum", "link", "action", "function"))]
        current[1]["status"] = "disabled"
        draft = definition("1", "enum", "draft")
        api = client(page(category("a"), cursor="a"), page(category()),
                     page(*current[:2], cursor="1"), page(*current[2:]),
                     page(draft, cursor="1"), page(definition("9", status="draft")))
        result = read_target(api, "t", "c")
        self.assertEqual(result["category"], category())
        self.assertEqual(list(result["current"].values()), current)
        self.assertEqual(result["drafts"], {"1": draft, "9": definition("9", status="draft")})
        requests = api.request.call_args_list
        self.assertEqual(len(requests), 6)
        for call, view, after in zip(requests, [None, None, "current", "current", "draft", "draft"],
                                     ["", "a", "", "1", "", "1"]):
            method, path = call.args
            self.assertEqual(method, "GET")
            url = urlsplit(path)
            self.assertEqual(url.path, "/api/metadata/" + ("definitions" if view else "categories"))
            expected = {"limit": ["50"], "after": [after]}
            if view:
                expected.update(view=[view], categoryId=["c"])
            self.assertEqual(parse_qs(url.query, keep_blank_values=True), expected)

    def test_category_required_even_for_empty_target(self):
        self.assertEqual(read_target(client(page(category()), page(), page()), "t", "c"),
                         {"category": category(), "current": {}, "drafts": {}})
        for result in (page(), page(category("x")), page(category(), category()),
                       page(dict(category(), tenantId="x")), page(dict(category(), categoryId="x"))):
            with self.assertRaises(ImportFailure):
                read_target(client(result), "t", "c")

    def test_bad_pagination(self):
        for response in (None, {}, dict(page(), hasMore=1), dict(page(), nextCursor="x"),
                         page(cursor="a"), page(category(), cursor="d"),
                         page(*(category(str(i).zfill(2)) for i in range(51)))):
            with self.assertRaises(ImportFailure):
                read_target(client(response), "t", "c")
        for response in (page(), page(category()), page(category("b"))):
            with self.assertRaises(ImportFailure):
                read_target(client(page(category(), cursor="c"), response), "t", "c")

    def test_reject_incomplete_or_wrong_scope(self):
        for change in ({"tenantId": "x"}, {"categoryId": "x"}, {"id": None}, {"name": ""},
                       {"kind": "other"}, {"groupId": ""}, {"schema": None}):
            record = definition()
            record["definition"].update(change)
            with self.assertRaises(ImportFailure):
                read_target(client(page(category()), page(record)), "t", "c")
        for response in (page(None), page({}), page(definition(), definition()),
                         page(dict(definition(), etag="")), page(definition(status="draft"))):
            with self.assertRaises(ImportFailure):
                read_target(client(page(category()), response), "t", "c")
        for draft in (definition(), definition(kind="link", status="draft")):
            with self.assertRaises(ImportFailure):
                read_target(client(page(category()), page(definition()), page(draft)), "t", "c")

    def test_budget(self):
        records = [definition(f"{i:04d}") for i in range(1001)]
        pages = [page(*records[i:i + 50], cursor=f"{i + 49:04d}") for i in range(0, 1000, 50)]
        with self.assertRaisesRegex(ImportFailure, "1,000"):
            read_target(client(page(category()), *pages, page(records[-1])), "t", "c")
