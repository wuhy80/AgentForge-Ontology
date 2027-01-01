from copy import deepcopy
import unittest
from unittest.mock import Mock
from uuid import UUID

from tools.knowledge_base.client import ImportFailure
from tools.ontology_schema_write import publish_schema, schema_payload


GROUP = "11111111-2222-4333-8444-555555555555"
ORIGINAL = "21111111-2222-4333-8444-555555555555"


class SchemaWriteTests(unittest.TestCase):
    def setUp(self):
        self.item = dict(kind="schema", name="订单", description="来源", parent=None, fields={
            "编号": dict(name="编号", range="string"), "价格": dict(name="价格", range="decimal")})
        model = dict(mode="schema_2_db", storageLayout="single", tags=["交易"],
                     properties=[dict(id="p", name="编号", dataType="string", required=True, default="A")],
                     indexes=[dict(id="ix", name="编号索引", fieldIds=["p"], unique=False)])
        self.existing = dict(id="key", name="订单", description="来源", tenantId="t", categoryId="c",
                             groupId=ORIGINAL, kind="schema", schema=model)
        self.current = dict(definition=self.existing, etag="before", status="active")
        self.choice = dict(id="target", name="Status", tenantId="t", categoryId="c",
                           kind="enum", enum=dict(values=[dict(code="A", label="有效")]))
        self.enums = {"status": dict(definition=self.choice, etag="v2", status="active")}

    def payload(self, current):
        return schema_payload("t", "c", GROUP, self.item, current)

    def test_create_multiple_generations_preserves_declaration_and_index(self):
        prop = self.existing["schema"]["properties"][0]
        prop.update(enumId="target", enumEtag="v2", enumValues=self.choice["enum"]["values"],
                    backfillFromFieldId="old")
        snapshot = deepcopy(self.current)
        item = dict(self.item, name="子订单", parent="订单", fields={"价格": self.item["fields"]["价格"]})
        child = schema_payload("t", "c", GROUP, item, None, self.enums, self.current)
        self.assertEqual(self.current, snapshot)
        model = child["schema"]
        self.assertEqual(model["baseSchemaRef"], {"id": "key"})
        self.assertEqual(model["ancestorIds"], ["key"])
        self.assertNotIn("tags", model)
        inherited, local = model["properties"]
        self.assertEqual(inherited, dict(name="编号", id="p", dataType="string", required=True, default="A",
                                         inheritedFrom="key", enumId="target"))
        self.assertNotIn("inheritedFrom", local)
        self.assertEqual(model["indexes"], [dict(self.existing["schema"]["indexes"][0], inheritedFrom="key")])
        current = dict(definition=dict(child, id="child", tenantId="t"), etag="new", status="active")
        leaf = dict(item, name="明细", parent="子订单", fields={})
        result = schema_payload("t", "c", GROUP, leaf, None, self.enums, current)["schema"]
        self.assertEqual(result["ancestorIds"], ["key", "child"])
        self.assertEqual(result["properties"], [inherited, dict(local, inheritedFrom="child")])
        self.assertEqual(result["indexes"], model["indexes"])

    def test_append_leaf_preserves_target_declarations_and_group(self):
        item = dict(self.item, name="明细", parent="订单", fields={"价格": self.item["fields"]["价格"]})
        model = schema_payload("t", "c", ORIGINAL, item, None, parent=self.current)
        child = dict(self.current, definition=dict(model, id="child", tenantId="t"))
        before = deepcopy(child)
        updated = dict(item, fields=dict(item["fields"], 数量=dict(name="数量", range="long")))
        result = schema_payload("t", "c", GROUP, updated, child, parent=self.current)
        self.assertEqual(child, before)
        added = result["schema"]["properties"].pop()
        self.assertEqual(result, before["definition"])
        self.assertTrue(added["nullable"])
        self.assertEqual(added["name"], "数量")
        self.assertEqual(added["dataType"], "int64")
        self.assertNotIn("inheritedFrom", added)

    def test_leaf_rejects_inheritance_drift_and_noop(self):
        item = dict(self.item, name="明细", parent="订单", fields={})
        model = schema_payload("t", "c", ORIGINAL, item, None, parent=self.current)
        child = dict(self.current, definition=dict(model, id="child", tenantId="t"))
        with self.assertRaises(ImportFailure):
            schema_payload("t", "c", GROUP, item, child, parent=self.current)
        added = dict(item, fields={"价格": self.item["fields"]["价格"]})
        for patch in ({"baseSchemaRef": {"id": "other"}}, {"ancestorIds": []}, {"indexes": []},
                      {"properties": [dict(model["schema"]["properties"][0], required=False)]}):
            changed = deepcopy(child)
            changed["definition"]["schema"].update(patch)
            with self.assertRaises(ImportFailure):
                schema_payload("t", "c", GROUP, added, changed, parent=self.current)
        with self.assertRaises(ImportFailure):
            schema_payload("t", "c", GROUP, dict(added, parent=None), child)

    def test_reject_unsafe_parent_and_overrides(self):
        item = dict(self.item, name="子订单", parent="订单", fields={})
        for changes in [dict(name="其他"), dict(categoryId="other"), dict(tenantId="other"), dict(kind="enum")]:
            with self.assertRaises(ImportFailure):
                schema_payload("t", "c", GROUP, item, None, parent=dict(
                    self.current, definition=dict(self.existing, **changes)))
        for changes in [dict(storageBinding={"table": "T"}), dict(droppedFieldIds=["gone"]),
                        dict(ancestorIds=["x"]), dict(baseSchemaRef={"id": "x"}, ancestorIds=["x"] * 8)]:
            parent = deepcopy(self.current)
            parent["definition"]["schema"].update(changes)
            with self.assertRaises(ImportFailure):
                schema_payload("t", "c", GROUP, item, None, parent=parent)
        for parent in (None, dict(self.current, status="disabled")):
            with self.assertRaises(ImportFailure):
                schema_payload("t", "c", GROUP, item, None, parent=parent)
        with self.assertRaises(ImportFailure):
            schema_payload("t", "c", GROUP, item, self.current, parent=self.current)
        with self.assertRaises(ImportFailure):
            schema_payload("t", "c", GROUP, dict(item, fields=self.item["fields"]), None, parent=self.current)

    def test_reject_draft_with_changed_inherited_field_before_publication(self):
        item = dict(self.item, name="子订单", parent="订单", fields={})
        child = schema_payload("t", "c", GROUP, item, None, parent=self.current)
        child["schema"]["properties"][0]["id"] = "different"
        client = Mock()
        client.request.return_value = dict(definition=dict(child, id="child", tenantId="t"),
                                           status="draft", etag="new")
        with self.assertRaisesRegex(ImportFailure, "草稿"):
            publish_schema(client, "t", "c", GROUP, item, None, Mock(), parent=self.current)
        client.request.assert_called_once()

    def test_create_supported_types_and_repeatable_ids(self):
        for field in ("long", "boolean", "dateTime"):
            self.item["fields"][field.lower()] = dict(name=field, range=field)
        result = self.payload(None)
        self.item["fields"] = dict(reversed(self.item["fields"].items()))
        self.assertEqual(result, self.payload(None))
        props = result["schema"]["properties"]
        self.assertEqual({p["dataType"] for p in props}, {"int64", "boolean", "timestamp", "string", "decimal"})
        self.assertEqual(len({UUID(p["id"]) for p in props}), 5)
        self.assertTrue(all(p["nullable"] and "default" not in p for p in props))
        self.assertEqual(result["groupId"], GROUP)

    def test_appends_without_changing_original_fields(self):
        before = deepcopy(self.existing)
        result = self.payload(self.current)
        self.assertEqual(before, self.existing)
        price = result["schema"]["properties"].pop()
        self.assertEqual(result, before)
        self.assertEqual(price, dict(id=price["id"], name="价格", dataType="decimal",
                                     precision=38, scale=10, nullable=True))
        self.existing["schema"]["droppedFieldIds"] = [price["id"]]
        with self.assertRaises(ImportFailure):
            self.payload(self.current)

    def test_rejects_unsafe_model_and_binding(self):
        for changes in (dict(mode="db_2_schema"), dict(storageBinding={"table": "T"}), dict(abstract=True),
                        dict(baseSchemaRef={"id": "b"}), dict(storageLayout="split")):
            current = deepcopy(self.current)
            current["definition"]["schema"].update(changes)
            with self.assertRaises(ImportFailure):
                self.payload(current)
        for changes in (dict(calculation={"mode": "virtual"}), dict(enumId="e"), dict(deprecated=True),
                        dict(name="其他"), dict(dataType="int64")):
            current = deepcopy(self.current)
            current["definition"]["schema"]["properties"][0].update(changes)
            with self.assertRaises(ImportFailure):
                self.payload(current)
        for changes in ({"enum": "状态"}, {"description": "额外信息"}, {"range": "unmapped"}):
            self.item["fields"]["价格"] = dict(name="价格", range="decimal") | changes
            with self.assertRaises(ImportFailure):
                self.payload(None)

    def test_resolves_and_preserves_enum_ids_without_derived_values(self):
        self.item["fields"]["编号"]["enum"] = "Status"
        self.item["fields"]["审批"] = dict(name="审批", range="string", enum="Status")
        self.existing["schema"]["properties"][0].update(enumId="target", enumEtag="v1",
                                                      enumValues=[dict(code="A", label="有效")])
        before = deepcopy(self.existing)
        for current in (None, self.current):
            body = schema_payload("t", "c", GROUP, self.item, current, self.enums)
            props = body["schema"]["properties"]
            self.assertEqual({p["name"]: p.get("enumId") for p in props},
                             {"编号": "target", "价格": None, "审批": "target"})
            self.assertTrue(all("enumEtag" not in p and "enumValues" not in p for p in props))
        self.assertEqual(self.existing, before)

    def test_rejects_rebinding_wrong_scope_and_non_string(self):
        self.item["fields"]["编号"]["enum"] = "Status"
        for changes in (dict(id="other"), dict(tenantId="x"), dict(categoryId="y"), dict(kind="other"),
                        dict(name="Other")):
            self.existing["schema"]["properties"][0]["enumId"] = "target"
            row = dict(self.enums["status"], definition=dict(self.choice, **changes))
            with self.assertRaises(ImportFailure):
                schema_payload("t", "c", GROUP, self.item, self.current, {"status": row})
        self.item["fields"]["价格"]["enum"] = "Status"
        with self.assertRaises(ImportFailure):
            schema_payload("t", "c", GROUP, self.item, None, self.enums)

    def test_repeated_enum_budget_counts_every_field(self):
        self.choice["enum"]["values"] = [dict(code=str(i), label="值"*100) for i in range(450)]
        self.item["fields"]["编号"]["enum"] = "Status"
        schema_payload("t", "c", GROUP, self.item, None, self.enums)
        self.item["fields"]["审批"] = dict(name="审批", range="string", enum="Status")
        with self.assertRaisesRegex(ImportFailure, "256 KiB"):
            schema_payload("t", "c", GROUP, self.item, None, self.enums)

    def test_distinct_enum_budget(self):
        for i in range(33):
            key = str(i)
            self.enums[key] = dict(self.enums["status"], definition=dict(self.choice, id=key, name=key))
            self.item["fields"][key] = dict(name=key, range="string", enum=key)
        with self.assertRaisesRegex(ImportFailure, "32"):
            schema_payload("t", "c", GROUP, self.item, None, self.enums)
        del self.item["fields"]["32"]
        schema_payload("t", "c", GROUP, self.item, None, self.enums)

    def test_active_requires_exact_enum_metadata_and_returns_stored_shape(self):
        self.item["fields"]["编号"]["enum"] = "Status"
        stored = dict(schema_payload("t", "c", GROUP, self.item, None, self.enums), tenantId="t", id="key")
        for changes in [None, {}, dict(enumEtag="old"), dict(enumValues=[])]:
            resolved = deepcopy(stored)
            prop = next(p for p in resolved["schema"]["properties"] if p.get("enumId"))
            if changes is not None:
                prop.update(enumValues=self.choice["enum"]["values"], enumEtag="v2")
                prop.update(changes)
            client = Mock()
            client.request.side_effect = [
                dict(definition=stored, status="draft", etag="after"),
                dict(status="preview", statements=["CREATE TABLE t (p VARCHAR(20))"]),
                dict(status="succeeded", tenantId="t", definitionId="key"),
                dict(definition=resolved, status="active", etag="after")]
            args = (client, "t", "c", GROUP, self.item, None, Mock(), self.enums)
            if changes == {}:
                self.assertEqual(publish_schema(*args)["definition"], stored)
            else:
                with self.assertRaises(ImportFailure):
                    publish_schema(*args)

    def test_checks_storage_preview_before_publication(self):
        for current, statements, allowed in [
                (None, ["CREATE TABLE t (a INT)"], True),
                (None, ["CREATE TABLE t (a INT); DROP TABLE x"], False),
                (self.current, ["ALTER TABLE t ADD COLUMN a INT NULL", "UPDATE t SET etag=UUID()"], True),
                (self.current, ["ALTER TABLE t DROP COLUMN a", "UPDATE t SET etag=UUID()"], False),
                (self.current, [], False)]:
            with self.subTest(statements=statements):
                client = Mock()
                definition = dict(self.payload(current), tenantId="t", id="key")
                draft = dict(definition=definition, status="draft", etag="after")
                active = dict(draft, status="active")
                client.request.side_effect = [draft, dict(status="preview", statements=statements),
                                              dict(status="succeeded", tenantId="t", definitionId="key"), active]
                args = (client, "t", "c", GROUP, self.item, current, Mock())
                if allowed:
                    self.assertEqual(publish_schema(*args), active)
                else:
                    with self.assertRaises(ImportFailure):
                        publish_schema(*args)
                    self.assertEqual(client.request.call_count, 2)
