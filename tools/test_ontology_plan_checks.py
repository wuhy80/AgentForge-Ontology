import importlib.util
import unittest


def schema(name, *fields, parent=None):
    return {"kind": "schema", "name": name, "parent": parent,
            "fields": {field.casefold(): {"name": field} for field in fields}}


def options(*codes):
    return {"kind": "enum", "name": "状态", "options": {code: {"name": "可用"} for code in codes}}


@unittest.skipUnless(importlib.util.find_spec("rdflib"), "install tools/ontology-requirements.txt")
class AdditionChecks(unittest.TestCase):
    def check(self, source, target=None):
        from tools.ontology_plan_checks import check_additions
        return check_additions(source, target or {})

    def test_enum_code_identity_byte_limit_and_label(self):
        self.assertEqual(self.check({"状态": options("A", "a", "读" * 42 + "ab")}), {})
        for code in ("", " A", "A ", "读" * 43):
            with self.subTest(code=code):
                self.assertIn("编码", self.check({"状态": options("A", code)}, {"状态": options("A")})["状态"][0])
        invalid = options("A")
        invalid["options"]["A"]["name"] = " "
        self.assertIn("标签", self.check({"状态": invalid})["状态"][0])

    def test_enum_count_includes_preserved_options(self):
        full = options(*map(str, range(1024)))
        self.assertFalse(self.check({"状态": full}))
        self.assertIn("1024", self.check({"状态": options("new")}, {"状态": full})["状态"][0])
        self.assertIn("状态", self.check({"状态": options()}))

    def test_new_field_collides_with_target_only_grandchild(self):
        target = {"根": schema("根", "标题"), "中": schema("中", parent="根"),
                  "叶": schema("叶", "Tag", parent="中")}
        source = {"根": schema("根", "标题", "TAG")}
        errors = self.check(source, target)
        self.assertEqual(set(errors), {"根"})
        self.assertIn("叶", errors["根"][0])
        self.assertIn("重名", errors["根"][0])

    def test_effective_count_includes_inherited_and_retained_fields(self):
        fields = list(map(str, range(127)))
        target = {"根": schema("根", *fields), "子": schema("子", "尾", parent="根")}
        source = {"根": schema("根", *fields, "新")}
        self.assertIn("子", self.check(source, target)["根"][0])
        self.assertFalse(self.check(source, {"根": target["根"]}))
        self.assertIn("空", self.check({"空": schema("空")}))
        self.assertFalse(self.check({"子": schema("子", parent="根")}, target={"根": target["根"]}))

    def test_new_children_respect_family_size_and_ancestor_limits(self):
        target = {"根": schema("根", "状态")}
        target.update({str(i): schema(str(i), parent="根") for i in range(30)})
        source = {"新": schema("新", parent="根")}
        self.assertFalse(self.check(source, target))
        target["旧"] = schema("旧", parent="根")
        self.assertIn("32", self.check(source, target)["新"][0])
        chain = {"0": schema("0", "状态")}
        chain.update({str(i): schema(str(i), parent=str(i - 1)) for i in range(1, 9)})
        self.assertFalse(self.check(chain))
        chain["9"] = schema("9", parent="8")
        self.assertIn("8 层", self.check(chain)["9"][0])

    def test_unrelated_retained_definitions_are_not_changed(self):
        self.assertEqual(self.check({"新": schema("新", "名称")}, {"旧": schema("旧"), "状态": options()}), {})
        relation = {"kind": "link", "name": "关联", "forwardLabel": "正向", "reverseLabel": "反" * 129}
        self.assertIn("正反向", self.check({"关联": relation})["关联"][0])
