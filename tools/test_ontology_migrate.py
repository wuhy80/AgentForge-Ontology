from copy import deepcopy
import importlib.util
from io import StringIO
from pathlib import Path
from tempfile import TemporaryDirectory
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

from tools.knowledge_base.client import ImportFailure
from tools.ontology_receipt import inspect_receipt
from tools.ontology_target import read_group
from tools.test_ontology_target import category, client, page


class GroupTests(unittest.TestCase):
    def test_group_scope(self):
        group = dict(category("g"), categoryId="c")
        self.assertEqual(read_group(client(page(group)), "t", "c", "g"), group)
        for response in (page(), page(dict(group, categoryId="other")), page(dict(group, tenantId="x"))):
            with self.assertRaises(ImportFailure):
                read_group(client(response), "t", "c", "g")


@unittest.skipUnless(importlib.util.find_spec("rdflib"), "requires RDFLib")
class MigrationTests(unittest.TestCase):
    def setUp(self):
        from tools import ontology_migrate as cli
        self.cli = cli
        folder = TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.path = Path(folder.name) / "receipt.jsonl"
        self.args = SimpleNamespace(tenant="t", category="c", group="g", receipt=None, apply=None, managed_link=[])
        self.catalog = {"category": category(), "current": {}, "drafts": {}}
        self.group = dict(category("g"), categoryId="c")
        self.source = {key: dict(name=key, kind="enum", description="",
                                 options={"ok": {"name": "有效", "description": ""}}) for key in "ab"}
        self.plan = dict(blocked=False, steps=[dict(name=key, action="create", kind="enum") for key in "ab"])
        self.report = dict(plan=self.plan, target=dict(url="https://example.test", tenant="t", category="c"),
                           sha256="1"*64, sourceSha256="2"*64)
        self.read = Mock(return_value=deepcopy(self.catalog))
        self.write = Mock(return_value={"definition": {"id": "created"}})

    def run_cli(self):
        with patch.multiple(self.cli, inspect_target=Mock(return_value=(self.report, self.source, self.catalog)),
                            read_group=Mock(return_value=self.group), read_target=self.read, publish_enum=self.write):
            return self.cli.migrate(self.args, Mock())

    def approve(self):
        result = self.run_cli()
        self.assertTrue(result["previewOnly"])
        self.write.assert_not_called()
        self.args.apply, self.args.receipt = result["sha256"], self.path

    def test_orphan_failure_reports_recovery_without_server_details(self):
        self.check_recovery(422, "composition_orphans", "回执和草稿")

    def test_family_activation_pending_requires_original_plan(self):
        self.check_recovery(503, "schema_family_activation_pending", "按原发布计划恢复")
        for code in ("schema_family_not_completed", "schema_family_commit_pending"):
            self.check_recovery(503, code, "ontology_recover")

    def check_recovery(self, http_status, code, message):
        failure = self.cli.ApiFailure(http_status, code, "内部详情")
        with patch.object(self.cli, "Client") as client_factory, patch.object(
                self.cli, "migrate", side_effect=failure), patch("sys.stderr", new_callable=StringIO) as errors:
            status = self.cli.main(["source.nt", "--url", "https://example.test", "--tenant", "t",
                                    "--username", "user", "--category", "c", "--group", "g"])
        self.assertEqual(status, 1)
        client_factory.return_value.logout.assert_called_once_with()
        self.assertIn(message, errors.getvalue())
        self.assertNotIn("内部详情", errors.getvalue())

    def test_group_and_operation_bound_to_digest(self):
        self.approve()
        self.group["name"] = "changed"
        with self.assertRaisesRegex(ImportFailure, "摘要"):
            self.run_cli()
        self.args.apply = self.report["sha256"]
        with self.assertRaisesRegex(ImportFailure, "摘要"):
            self.run_cli()
        self.assertFalse(self.path.exists())
        self.write.assert_not_called()

    def test_entire_batch_validated_before_receipt(self):
        self.approve()
        self.plan["steps"][1]["kind"] = "link"
        with self.assertRaisesRegex(ImportFailure, "整批"):
            self.run_cli()
        self.plan["steps"][1]["kind"] = "enum"
        self.source["b"]["options"]["ok"]["description"] = "unsupported"
        with self.assertRaisesRegex(ImportFailure, "说明"):
            self.run_cli()
        self.assertFalse(self.path.exists())
        self.write.assert_not_called()

    def test_changed_catalog_between_steps(self):
        self.approve()
        with self.assertRaisesRegex(ImportFailure, "变化"):
            self.run_cli()
        progress = inspect_receipt(self.path)
        self.assertEqual(progress["completed"], 1)
        self.assertFalse(progress["complete"])
        self.write.assert_called_once()

    def test_visible_child_draft_blocks_parent_append_before_any_write(self):
        self.plan["steps"][1].update(kind="schema", action="append")
        self.catalog["current"]["parent"] = {
            "status": "active", "definition": dict(name="b", kind="schema", id="parent", schema={})}
        self.catalog["drafts"]["child"] = {
            "definition": dict(name="child", kind="schema", schema={"baseSchemaRef": {"id": "parent"}})}
        with self.assertRaisesRegex(ImportFailure, "子模型"):
            self.run_cli()
        self.write.assert_not_called()

    def family(self):
        from tools.ontology_schema_write import schema_payload
        group = self.args.group = self.group["id"] = "11111111-2222-4333-8444-555555555555"
        parent = None
        self.source = {}
        for key in ("root", "child", "leaf"):
            item = dict(name=key, kind="schema", description="", parent=parent and parent["definition"]["name"],
                        fields={key: dict(name=key, range="string")})
            definition = schema_payload("t", "c", group, item, None, parent=parent)
            parent = dict(status="active", etag=key, definition=dict(definition, tenantId="t", id=key))
            self.catalog["current"][key] = parent
            self.source[key] = item
        self.source["root"]["fields"]["new"] = dict(name="new", range="string")
        self.plan["steps"] = [dict(kind="schema", name="root", action="append")]

    def test_standalone_abstract_append_keeps_local_binding(self):
        self.family()
        for key in ("child", "leaf"):
            del self.catalog["current"][key]
            del self.source[key]
        self.catalog["current"]["root"]["definition"]["schema"]["abstract"] = True
        self.source["root"]["abstract"] = True
        step, = self.run_cli()["steps"]
        self.assertTrue(step["abstract"])
        self.assertEqual(step["id"], "root")
        self.assertNotIn("familyMembers", step)
        self.assertIn("仍禁止直接创建实例", step["storageEffect"])
        self.assertEqual([p["name"] for p in step["properties"]], ["new"])
        del self.source["root"]["abstract"]
        with self.assertRaisesRegex(ImportFailure, "抽象性质"):
            self.run_cli()

    def test_family_preview_binds_target_only_descendants(self):
        self.family()
        del self.source["leaf"]
        preview = self.run_cli()
        step, = preview["steps"]
        self.assertEqual([m["id"] for m in step["familyMembers"]], ["root", "child", "leaf"])
        self.assertEqual([p["name"] for p in step["properties"]], ["new"])
        self.catalog["current"]["leaf"]["etag"] = "changed"
        self.assertNotEqual(preview["sha256"], self.run_cli()["sha256"])

    def middle_family(self):
        self.family()
        self.source["child"]["fields"]["new"] = self.source["root"]["fields"].pop("new")
        self.plan["steps"][0]["name"] = "child"

    def test_middle_family_separates_ancestors_and_new_enum(self):
        self.middle_family()
        self.source["child"]["fields"]["new"]["enum"] = "state"
        self.source["state"] = dict(kind="enum", name="state", description="",
                                    options={"ok": dict(name="有效", description="")})
        self.plan["steps"].insert(0, dict(kind="enum", name="state", action="create"))
        preview = self.run_cli()
        step = preview["steps"][1]
        self.assertEqual(step["familyAncestors"], [dict(id="root", name="root", etag="root", abstract=False)])
        self.assertEqual([m["id"] for m in step["familyMembers"]], ["child", "leaf"])
        self.assertEqual(step["enumBindings"], [dict(field="new", enum="state", createStep=1)])
        self.assertNotIn("pending:", str(preview))
        self.catalog["current"]["root"]["etag"] = "updated"
        self.assertNotEqual(preview["sha256"], self.run_cli()["sha256"])

    def test_middle_family_rejects_unresolved_context(self):
        self.middle_family()
        self.catalog["drafts"]["root"] = self.catalog["current"]["root"]
        with self.assertRaisesRegex(ImportFailure, "祖先"):
            self.run_cli()
        self.catalog["drafts"].clear()
        self.catalog["current"]["leaf"]["definition"]["schema"]["properties"][-1]["enumId"] = "missing"
        with self.assertRaisesRegex(ImportFailure, "枚举"):
            self.run_cli()

    def test_family_preserves_abstract_members_and_binds_flags(self):
        self.family()
        preview = self.run_cli()
        for key in ("root", "child"):
            self.catalog["current"][key]["definition"]["schema"]["abstract"] = True
            self.source[key]["abstract"] = True
        updated = self.run_cli()
        self.assertNotEqual(preview["sha256"], updated["sha256"])
        self.assertEqual([m["abstract"] for m in updated["steps"][0]["familyMembers"]], [True, True, False])
        self.middle_family()
        for key in ("root", "child"):
            self.catalog["current"][key]["definition"]["schema"]["abstract"] = True
            self.source[key]["abstract"] = True
        step, = self.run_cli()["steps"]
        self.assertTrue(step["familyAncestors"][0]["abstract"])
        self.assertEqual([m["abstract"] for m in step["familyMembers"]], [True, False])

    def test_family_blocks_conflict_draft_disabled_or_mixed_change(self):
        for case in ("conflict", "draft", "disabled", "mixed", "invalid_abstract"):
            self.family()
            leaf = self.catalog["current"]["leaf"]
            if case == "conflict":
                leaf["definition"]["schema"]["properties"][-1]["name"] = "new"
            elif case == "disabled":
                leaf["status"] = "disabled"
            elif case == "mixed":
                self.plan["steps"].append(dict(kind="schema", name="child", action="append"))
            elif case == "invalid_abstract":
                leaf["definition"]["schema"]["abstract"] = "false"
            else:
                self.catalog["drafts"]["leaf"] = leaf
            with self.subTest(case=case), self.assertRaises(ImportFailure):
                self.run_cli()
            self.catalog["drafts"].clear()

    def test_mixed_preview_and_interruption(self):
        self.args.group = self.group["id"] = "11111111-2222-4333-8444-555555555555"
        self.plan["steps"][0]["kind"] = "schema"
        self.source["a"] = dict(name="a", kind="schema", description="", parent=None,
                                fields={"title": dict(name="Title", range="string", description="")})
        preview = self.run_cli()
        self.assertEqual(preview, self.run_cli())
        field, = preview["steps"][0]["properties"]
        self.assertTrue(field["nullable"])
        self.assertEqual(field["name"], "Title")
        self.args.apply, self.args.receipt = preview["sha256"], self.path

        def interrupt(*args, enums):
            args[-1](stage="publishing", id="new", etag="draft")
            raise TimeoutError

        with patch.object(self.cli, "publish_schema", side_effect=interrupt), self.assertRaises(TimeoutError):
            self.run_cli()
        progress = inspect_receipt(self.path)
        self.assertEqual(progress["target"], preview["target"])
        self.assertEqual(progress["pending"]["kind"], "schema")
        self.assertEqual(progress["pending"]["etag"], "draft")
        self.write.assert_not_called()

    def test_failed_write_leaves_pending_and_refuses_reuse(self):
        self.approve()
        self.write.side_effect = ImportFailure("停止")
        with self.assertRaisesRegex(ImportFailure, "停止"):
            self.run_cli()
        self.assertEqual(inspect_receipt(self.path)["pending"]["name"], "a")
        with self.assertRaises(FileExistsError):
            self.run_cli()
        self.write.assert_called_once()

    def enum_model(self):
        self.args.group = self.group["id"] = "11111111-2222-4333-8444-555555555555"
        self.plan["steps"][1]["kind"] = "schema"
        self.source["b"] = dict(name="b", kind="schema", description="", parent=None, fields={
            "status": dict(name="Status", range="string", description="", enum="a")})

    def test_new_enum_preview_uses_step_then_published_id(self):
        self.enum_model()
        preview = self.run_cli()
        first, second = preview["steps"]
        self.assertIsNone(first["id"])
        self.assertNotIn("pending:", str(preview))
        self.assertEqual(second["enumBindings"], [dict(field="Status", enum="a", createStep=1)])
        self.assertNotIn("enumId", second["properties"][0])
        active = dict(status="active", etag="etag", definition=dict(
            name="a", id="actual", tenantId="t", categoryId="c", kind="enum",
            enum={"values": first["values"]}))
        self.write.return_value = active
        self.read.side_effect = [deepcopy(self.catalog), dict(self.catalog, current={"actual": active})]
        self.args.apply, self.args.receipt = preview["sha256"], self.path
        with patch.object(self.cli, "publish_schema", return_value={"definition": {"id": "model"}}) as publish:
            self.assertEqual(self.run_cli()["completed"], 2)
            self.assertEqual(publish.call_args.kwargs["enums"], {"a": active})

    def test_existing_enum_and_append_budget(self):
        self.enum_model()
        self.plan["steps"].pop(0)
        self.catalog["current"]["existing"] = dict(status="active", etag="old", definition=dict(
            name="a", id="existing", tenantId="t", categoryId="c", groupId="original", kind="enum",
            enum={"values": [{"code": "ok", "label": "有效"}]}))
        step, = self.run_cli()["steps"]
        self.assertEqual(step["enumBindings"], [dict(field="Status", enum="a", enumId="existing")])
        self.assertEqual(step["properties"][0]["enumId"], "existing")
        self.plan["steps"].insert(0, dict(name="a", kind="enum", action="append"))
        for index in range(800):
            self.source["a"]["options"][str(index)] = dict(name="字"*120, description="")
        with self.assertRaisesRegex(ImportFailure, "256"):
            self.run_cli()
        self.write.assert_not_called()

    def test_missing_enum_rejected(self):
        self.enum_model()
        self.plan["steps"].pop(0)
        with self.assertRaisesRegex(ImportFailure, "枚举"):
            self.run_cli()

    def hierarchy(self):
        self.args.group = self.group["id"] = "11111111-2222-4333-8444-555555555555"
        self.source = {}
        self.plan["steps"] = []
        for key, parent in [("base", None), ("middle", "base"), ("leaf", "middle")]:
            fields = {} if key == "leaf" else {key: dict(name=key, range="string", description="")}
            self.source[key] = dict(name=key, kind="schema", description="", parent=parent, fields=fields)
            self.plan["steps"].append(dict(name=key, kind="schema", action="create"))

    def test_abstract_creation_binds_review_and_does_not_propagate(self):
        self.hierarchy()
        concrete = self.run_cli()
        self.source["base"]["abstract"] = True
        plan = self.run_cli()
        self.assertNotEqual(concrete["sha256"], plan["sha256"])
        root, child, leaf = plan["steps"]
        self.assertTrue(root["abstract"])
        self.assertIn("禁止直接创建实例", root["storageEffect"])
        self.assertNotIn("abstract", child)
        self.assertNotIn("abstract", leaf)

    def test_empty_abstract_chain_requires_fields_only_on_concrete_leaf(self):
        from tools.ontology_plan import preview
        self.hierarchy()
        for key in ("base", "middle"):
            self.source[key].update(abstract=True, fields={})
        self.assertTrue(preview(self.source, {})["blocked"])
        self.source["leaf"]["fields"]["title"] = dict(name="title", range="string")
        self.assertFalse(preview(self.source, {})["blocked"])
        root, middle, leaf = self.run_cli()["steps"]
        self.assertEqual(root["properties"], [])
        self.assertEqual(middle["properties"], [])
        self.assertEqual(leaf["properties"][0]["name"], "title")

    def test_abstract_drift_blocks_append_and_dependents(self):
        from tools.ontology_plan import preview
        self.hierarchy()
        old = deepcopy(self.source["base"])
        self.source["base"]["abstract"] = True
        for source, target in ((self.source, {"base": old}), ({"base": old}, self.source)):
            report = preview(source, target)
            self.assertTrue(report["blocked"])
            self.assertIn("抽象", report["steps"][0]["reasons"][0])

    def test_three_level_preview_keeps_declarations_separate(self):
        self.hierarchy()
        preview = self.run_cli()
        self.assertEqual(preview, self.run_cli())
        self.assertNotIn("pending:", str(preview))
        root, child, leaf = preview["steps"]
        self.assertEqual(child["parentBinding"]["createStep"], 1)
        self.assertEqual(leaf["parentBinding"]["createStep"], 2)
        self.assertEqual(leaf["properties"], [])
        self.assertEqual([p["id"] for p in leaf["parentBinding"]["inheritedFields"]],
                         [root["properties"][0]["id"], child["properties"][0]["id"]])

    def test_existing_parent_reports_target_constraints_without_default_value(self):
        self.hierarchy()
        self.plan["steps"].pop(0)
        prop = dict(name="base", id="existing", dataType="string", required=True, default="private-value")
        index = dict(name="index", id="idx", unique=True, fieldIds=["existing"])
        model = dict(mode="schema_2_db", storageLayout="single", properties=[prop], indexes=[index])
        definition = dict(id="target-id", name="base", tenantId="t", categoryId="c", kind="schema", schema=model)
        self.catalog["current"]["target-id"] = dict(status="active", etag="etag", definition=definition)
        preview = self.run_cli()
        self.assertNotIn("private-value", str(preview))
        binding = preview["steps"][0]["parentBinding"]
        self.assertEqual(binding["schemaId"], "target-id")
        self.assertTrue(binding["inheritedFields"][0]["hasDefault"])
        self.assertEqual(binding["inheritedIndexes"], [index])

    def test_missing_parent_blocks_batch(self):
        self.hierarchy()
        self.plan["steps"].pop(0)
        with self.assertRaisesRegex(ImportFailure, "父模型"):
            self.run_cli()
        self.write.assert_not_called()

    def test_new_enum_survives_inherited_preview(self):
        self.enum_model()
        self.source["child"] = dict(name="child", kind="schema", description="", parent="b", fields={})
        self.plan["steps"].append(dict(name="child", kind="schema", action="create"))
        preview = self.run_cli()
        self.assertNotIn("pending:", str(preview))
        inherited, = preview["steps"][2]["parentBinding"]["inheritedFields"]
        self.assertEqual(inherited["enum"], "a")

    def ordinary_link(self):
        self.hierarchy()
        self.plan["steps"] = self.plan["steps"][:1]
        self.source = {"base": self.source["base"]}
        self.source["edge"] = dict(name="Edge", kind="link", description="", source="base",
                                   target="existing", properties={}, forwardLabel="拥有",
                                   reverseLabel="属于", cardinality="1:N")
        self.plan["steps"].append(dict(name="Edge", kind="link", action="create"))
        model = dict(mode="schema_2_db", storageLayout="single", properties=[])
        existing = dict(id="target", name="existing", kind="schema", tenantId="t",
                        categoryId="c", groupId="original", schema=model)
        self.catalog["current"]["target"] = dict(status="active", etag="etag", definition=existing)
        self.args.managed_link = ["Edge"]

    def test_link_requires_explicit_unique_selection_before_any_writes(self):
        self.ordinary_link()
        for selection in ([], ["Edge", "edge"], ["missing"], ["base"]):
            self.args.managed_link = selection
            with self.assertRaisesRegex(ImportFailure, "managed-link"):
                self.run_cli()
        self.assertFalse(self.path.exists())
        self.write.assert_not_called()

    def test_link_endpoint_plan_and_execution(self):
        self.ordinary_link()
        preview = self.run_cli()
        link = preview["steps"][1]["link"]
        self.assertEqual(link["source"], dict(name="base", createStep=1))
        self.assertEqual(link["target"], dict(name="existing", schemaId="target"))
        self.assertEqual(link["cardinality"], "1:N")
        self.assertNotIn("pending:", str(preview))
        self.args.apply, self.args.receipt = preview["sha256"], self.path
        current = self.catalog["current"]
        active = deepcopy(current["target"])
        active["definition"].update(name="base", id="published")
        self.read.side_effect = [deepcopy(self.catalog), dict(self.catalog, current=dict(current, published=active))]
        with patch.object(self.cli, "publish_schema", return_value=active), \
                patch.object(self.cli, "publish_link", return_value={"definition": {"id": "link"}}) as publish:
            self.assertEqual(self.run_cli()["completed"], 2)
        self.assertEqual(publish.call_args.args[5], {"base": active, "existing": current["target"]})
        self.assertTrue(inspect_receipt(self.path)["complete"])

    def test_scoped_dag_binds_published_context_and_existing_node(self):
        self.ordinary_link()
        edge = self.source["edge"]
        edge.update(source="existing", topology="dag", topologyCardinality="N:M", context="base")
        del edge["cardinality"]
        preview = self.run_cli()
        link = preview["steps"][1]["link"]
        self.assertEqual(link["source"], link["target"])
        self.assertEqual(link["context"], dict(name="base", createStep=1))
        self.assertNotIn("pending:", str(preview))
        self.args.apply, self.args.receipt = preview["sha256"], self.path
        current = self.catalog["current"]
        active = deepcopy(current["target"])
        active["definition"].update(name="base", id="project")
        self.read.side_effect = [deepcopy(self.catalog), dict(self.catalog, current=dict(current, project=active))]
        with patch.object(self.cli, "publish_schema", return_value=active), \
                patch.object(self.cli, "publish_link", return_value={"definition": {"id": "link"}}) as publish:
            self.assertEqual(self.run_cli()["completed"], 2)
        self.assertEqual(publish.call_args.args[5], {"base": active, "existing": current["target"]})

    def test_existing_context_is_part_of_confirmation(self):
        self.ordinary_link()
        edge = self.source["edge"]
        edge.update(target="base", topology="tree", topologyCardinality="1:N", context="existing")
        del edge["cardinality"]
        preview = self.run_cli()
        link = preview["steps"][1]["link"]
        self.assertEqual(link["context"], dict(name="existing", schemaId="target"))
        self.assertEqual(link["source"], dict(name="base", createStep=1))
        self.args.apply, self.args.receipt = preview["sha256"], self.path
        del edge["context"]
        with self.assertRaisesRegex(ImportFailure, "摘要"):
            self.run_cli()
        self.assertFalse(self.path.exists())

    def test_repreview_keeps_matching_managed_link_only(self):
        self.ordinary_link()
        self.plan["steps"].pop()
        relation = dict(storageBinding={"mode": "managed"})
        self.catalog["current"]["edge"] = dict(status="active", etag="etag", definition=dict(
            name="Edge", kind="link", link=relation))
        self.assertEqual(len(self.run_cli()["steps"]), 1)
        relation.clear()
        with self.assertRaisesRegex(ImportFailure, "转换"):
            self.run_cli()

    def test_property_link_preview_binds_order_and_rejects_stale_approval(self):
        self.ordinary_link()
        edge = self.source["edge"]
        edge["propertyCardinality"] = edge.pop("cardinality")
        edge["properties"] = {"a": dict(name="A", range="decimal", index=1, description=""),
                              "z": dict(name="Z", range="long", index=0, description="")}
        preview = self.run_cli()
        self.assertEqual(preview, self.run_cli())
        link = preview["steps"][1]["link"]
        self.assertEqual(link["cardinality"], "1:N")
        self.assertEqual([(p["name"], p["dataType"]) for p in link["properties"]],
                         [("Z", "int64"), ("A", "decimal")])
        self.args.apply, self.args.receipt = preview["sha256"], self.path
        edge["properties"]["a"]["index"], edge["properties"]["z"]["index"] = 0, 1
        with self.assertRaisesRegex(ImportFailure, "摘要"):
            self.run_cli()
        self.assertFalse(self.path.exists())

    def test_feature_switch_invalidates_approval_before_endpoint_creation(self):
        self.ordinary_link()
        edge = self.source["edge"]
        edge["temporalCardinality"] = edge.pop("cardinality")
        edge["temporal"] = "true"
        preview = self.run_cli()
        step = preview["steps"][1]
        self.assertIs(step["link"]["temporal"], True)
        self.assertIn("时间", step["storageEffect"])
        edge["orderedCardinality"] = edge.pop("temporalCardinality")
        edge["ordered"] = edge.pop("temporal")
        changed = self.run_cli()["steps"][1]
        self.assertIs(changed["link"]["ordered"], True)
        self.assertNotIn("temporal", changed["link"])
        self.assertIn("有序", changed["storageEffect"])
        self.args.apply, self.args.receipt = preview["sha256"], self.path
        with self.assertRaisesRegex(ImportFailure, "摘要"):
            self.run_cli()
        self.assertFalse(self.path.exists())

    def test_property_link_rejects_incomplete_or_unsupported_features_before_writing(self):
        self.ordinary_link()
        edge = self.source["edge"]
        edge["propertyCardinality"] = edge.pop("cardinality")
        edge["properties"] = {"a": dict(name="A", range="string", index=0, description="")}
        for key in ("ordered", "temporal", "composition", "topology", "context"):
            edge[key] = "true"
            with self.assertRaises(ImportFailure):
                self.run_cli()
            del edge[key]
        self.assertFalse(self.path.exists())

    def test_composition_warnings_and_approval_cover_both_switches(self):
        self.ordinary_link()
        edge = self.source["edge"]
        edge.update(composition="true", compositionCardinality=edge.pop("cardinality"),
                    requiredOwner="true", cascadeDeleteParts="true")
        preview = self.run_cli()
        self.assertEqual([w["option"] for w in preview["warnings"]], ["requiredOwner", "cascadeDeleteParts"])
        self.assertIn("existing", preview["warnings"][0]["message"])
        self.assertIn("组合归属", preview["steps"][1]["storageEffect"])
        self.args.apply, self.args.receipt = preview["sha256"], self.path
        for key in ("requiredOwner", "cascadeDeleteParts"):
            edge[key] = "false"
            with self.assertRaisesRegex(ImportFailure, "摘要"):
                self.run_cli()
            edge[key] = "true"
        self.assertFalse(self.path.exists())
        self.args.apply = self.args.receipt = None
        edge.update(requiredOwner="false", cascadeDeleteParts="false")
        disabled = self.run_cli()
        self.assertNotIn("warnings", disabled)
        self.assertIs(disabled["steps"][1]["link"]["requiredOwner"], False)
        self.assertIs(disabled["steps"][1]["link"]["cascadeDeleteParts"], False)
