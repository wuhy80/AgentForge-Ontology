import unittest
from unittest.mock import Mock, call

from tools.knowledge_base.client import ImportFailure
from tools.ontology_enum_write import ROOT
from tools.ontology_link_write import link_payload, publish_link
from tools.test_ontology_property_write import GROUP, projection


def model(title):
    schema = dict(mode="schema_2_db", storageLayout="single", properties=[])
    definition = dict(id=title + "-id", tenantId="t", categoryId="c", name=title, kind="schema", schema=schema)
    return dict(status="active", etag="existing", definition=definition)


class LinkWriteTests(unittest.TestCase):
    def setUp(self):
        self.models = {"book": model("Book"), "shelf": model("Shelf")}
        self.item = dict(name="存放关系", kind="link", source="Shelf", target="Book",
                         forwardLabel="存放", reverseLabel="所在书架", description="说明",
                         cardinality="1:N", properties={})
        self.client = Mock()
        self.record = Mock()
        self.table = "af_l_" + "a"*32
        self.foreign_keys = ",".join(["FOREIGN KEY (...) REFERENCES ... ON DELETE RESTRICT ON UPDATE RESTRICT"] * 2)
        self.my = [f"CREATE TABLE `{self.table}` ({self.foreign_keys}) ENGINE=InnoDB ROW_FORMAT=DYNAMIC"]
        self.pg = [f'CREATE TABLE public."{self.table}" ({self.foreign_keys})',
                   f'CREATE UNIQUE INDEX "pair" ON public."{self.table}" ("tenant_id","source_id","target_id")',
                   f'CREATE INDEX "reverse" ON public."{self.table}" ("tenant_id","target_id","source_id")',
                   f'CREATE UNIQUE INDEX "target" ON public."{self.table}" ("tenant_id","target_id")']

    def payload(self):
        return link_payload("t", "c", GROUP, self.item, self.models)

    def publish(self):
        return publish_link(self.client, "t", "c", GROUP, self.item, self.models, self.record)

    def test_plain_link(self):
        for card in ("1:1", "1:N", "N:1", "N:M"):
            self.item["cardinality"] = card
            self.assertEqual(self.payload(), dict(name="存放关系", kind="link", description="说明",
                categoryId="c", groupId=GROUP, link=dict(sourceSchemaId="Shelf-id", targetSchemaId="Book-id",
                forwardName="存放", reverseName="所在书架", cardinality=card, onDelete="restrict",
                storageBinding={"mode": "managed"})))

    def test_rejects_unrepresented_constraints_before_creation(self):
        for changes in [dict(cardinality=None), dict(cardinality="other"), dict(ordered="true"),
                        dict(topology="dag"), dict(properties={"role": {}}), dict(context="scope"),
                        dict(temporal="true"), dict(composition="true"), dict(forwardLabel=""),
                        dict(reverseLabel="反\n向"), dict(source="Missing")]:
            with self.subTest(changes=changes), self.assertRaises(ImportFailure):
                publish_link(self.client, "t", "c", "g", self.item | changes, self.models, self.record)
        self.client.request.assert_not_called()

    def test_unavailable_endpoints_and_placeholders(self):
        for changes in [dict(tenantId="other"), dict(categoryId="other"), dict(kind="enum"), dict(name="Renamed")]:
            self.models["book"] = model("Book")
            self.models["book"]["definition"].update(changes)
            with self.assertRaises(ImportFailure):
                self.publish()
        for changes in [dict(abstract=True), dict(storageBinding={}), dict(mode="db_2_schema"),
                        dict(storageLayout="split")]:
            self.models["book"] = model("Book")
            self.models["book"]["definition"]["schema"].update(changes)
            with self.assertRaises(ImportFailure):
                self.publish()
        self.models["book"] = dict(model("Book"), status="disabled")
        with self.assertRaises(ImportFailure):
            self.publish()
        self.models["book"] = model("Book")
        self.models["book"]["definition"]["id"] = "pending:2"
        self.assertEqual(self.payload()["link"]["targetSchemaId"], "pending:2")
        with self.assertRaises(ImportFailure):
            self.publish()
        self.client.request.assert_not_called()

    def responses(self, statements):
        draft = dict(status="draft", definition=dict(self.payload(), id="edge", tenantId="t"), etag="draft")
        return [draft, dict(status="preview", statements=statements),
                dict(status="succeeded", definitionId="edge", tenantId="t"), dict(draft, status="active")]

    def test_publication(self):
        for statements in (self.my, self.pg):
            self.client.reset_mock()
            responses = self.responses(statements)
            self.client.request.side_effect = responses
            self.assertEqual(self.publish(), responses[-1])
            self.assertEqual(self.client.request.call_args_list, [
                call("POST", ROOT, self.payload()), call("POST", ROOT + "/edge/preview"),
                call("POST", ROOT + "/edge/publish", etag="draft"), call("GET", ROOT + "/edge")])

    def test_stops_on_unexpected_storage_or_readback(self):
        for statements in ([], self.my * 2, ["CREATE TABLE other (x int)"], [self.my[0]+";"],
                           self.pg + ["ALTER TABLE x"], [*self.pg[:2], self.pg[2].replace(self.table, "other")]):
            self.client.reset_mock()
            self.client.request.side_effect = self.responses(statements)
            with self.assertRaises(ImportFailure):
                self.publish()
            self.assertEqual(self.client.request.call_count, 2)
        responses = self.responses(self.my)
        responses[-1]["definition"] = dict(responses[-1]["definition"], link={})
        self.client.request.side_effect = responses
        with self.assertRaises(ImportFailure):
            self.publish()

    def test_property_storage_and_order(self):
        self.item.update(projection())
        with self.assertRaisesRegex(ImportFailure, "基数"):
            self.payload()
        del self.item["cardinality"]
        my = [self.my[0].replace(" (", " (id int,`edge_values` json NULL,", 1)]
        pg = [self.pg[0].replace(" (", ' (id int,"edge_values" jsonb,', 1), *self.pg[1:]]
        for statements in (my, pg):
            self.client.request.side_effect = self.responses(statements)
            active = self.publish()
            fields = active["definition"]["link"]["properties"]
            self.assertEqual([p["name"] for p in fields], ["P0", "P1", "P2", "P3"])
        for statements in (self.my, self.pg, [my[0].replace("json NULL", "text NULL")]):
            self.client.reset_mock()
            self.client.request.side_effect = self.responses(statements)
            with self.assertRaisesRegex(ImportFailure, "预览"):
                self.publish()
            self.assertEqual(self.client.request.call_count, 2)

    def test_property_draft_must_match_plan(self):
        self.item.update(projection())
        del self.item["cardinality"]
        responses = self.responses(self.my)
        responses[0]["definition"]["link"]["properties"].reverse()
        self.client.request.side_effect = responses
        with self.assertRaisesRegex(ImportFailure, "草稿"):
            self.publish()
        self.assertEqual(self.client.request.call_count, 1)

    def test_feature_cardinalities_with_and_without_properties(self):
        del self.item["cardinality"]
        for feature in ("temporal", "ordered"):
            for card in ("1:1", "1:N", "N:1", "N:M"):
                for props in (False, True):
                    item = self.item | {feature: "true", feature + "Cardinality": card}
                    if props:
                        item.update(projection(), propertyCardinality=card)
                    link = link_payload("t", "c", GROUP, item, self.models)["link"]
                    self.assertIs(link[feature], True)
                    self.assertEqual(link["cardinality"], card)
                    self.assertEqual("properties" in link, props)

    def test_reject_incomplete_or_conflicting_annotations(self):
        del self.item["cardinality"]
        for changes in (dict(temporal="true"), dict(temporalCardinality="1:N"),
                        dict(ordered="false", orderedCardinality="1:N"),
                        dict(ordered="true", orderedCardinality="1:N", cardinality="1:N"),
                        dict(ordered="true", orderedCardinality="1:N", temporal="true", temporalCardinality="1:N"),
                        dict(projection(), temporal="true", temporalCardinality="N:M"),
                        dict(projection(), ordered="true", orderedCardinality="1:1")):
            with self.subTest(changes=changes), self.assertRaises(ImportFailure):
                publish_link(self.client, "t", "c", GROUP, self.item | changes, self.models, self.record)
        self.client.request.assert_not_called()

    def topology_item(self, topology, cardinality):
        item = dict(self.item, source="Book", topology=topology, topologyCardinality=cardinality)
        del item["cardinality"]
        return item

    def test_topology_cardinality_and_optional_context(self):
        for topology, cards in (("tree", ("1:N", "1:1")), ("dag", ("1:N", "1:1", "N:1", "N:M"))):
            for card in cards:
                item = self.topology_item(topology, card)
                bare = link_payload("t", "c", GROUP, item, self.models)["link"]
                self.assertNotIn("contextSchemaId", bare)
                self.assertEqual(bare["topology"], topology)
                self.assertEqual(bare["sourceSchemaId"], bare["targetSchemaId"])
                item.update(projection(), propertyCardinality=card, context="Shelf")
                scoped = link_payload("t", "c", GROUP, item, self.models)["link"]
                self.assertEqual(scoped["contextSchemaId"], "Shelf-id")
                self.assertEqual(scoped["cardinality"], card)
                self.assertEqual(len(scoped["properties"]), 4)

    def test_invalid_topology_never_writes(self):
        tree = self.topology_item("tree", "1:N")
        for changes in (dict(topology="other"), dict(topologyCardinality="N:1"),
                        dict(topologyCardinality="N:M"), dict(source="Shelf"),
                        dict(context="Missing"), dict(context=""), dict(ordered="true", orderedCardinality="1:N"),
                        dict(temporal="true", temporalCardinality="1:N"), dict(projection(), propertyCardinality="1:1")):
            with self.subTest(changes=changes), self.assertRaises(ImportFailure):
                publish_link(self.client, "t", "c", GROUP, tree | changes, self.models, self.record)
        self.models["shelf"]["definition"]["id"] = "pending:3"
        with self.assertRaisesRegex(ImportFailure, "预览标识"):
            publish_link(self.client, "t", "c", GROUP, dict(tree, context="Shelf"), self.models, self.record)
        self.client.request.assert_not_called()

    def test_composition_switches_and_attributes(self):
        del self.item["cardinality"]
        for card in ("1:1", "1:N"):
            for owner in ("true", "false"):
                for cascade in ("true", "false"):
                    item = dict(self.item, composition="true", compositionCardinality=card,
                                requiredOwner=owner, cascadeDeleteParts=cascade)
                    for props in (False, True):
                        if props:
                            item.update(projection(), propertyCardinality=card)
                        link = link_payload("t", "c", GROUP, item, self.models)["link"]
                        self.assertIs(link["composition"], True)
                        self.assertEqual(link["cardinality"], card)
                        self.assertEqual(link["onDelete"], "restrict")
                        self.assertEqual("properties" in link, props)
                        for key in ("requiredOwner", "cascadeDeleteParts"):
                            if item[key] == "true":
                                self.assertIs(link[key], True)
                            else:
                                self.assertNotIn(key, link)

    def test_composition_rejects_missing_or_incompatible_switches(self):
        item = dict(self.item, composition="true", compositionCardinality="1:N",
                    requiredOwner="true", cascadeDeleteParts="false")
        del item["cardinality"]
        invalid = [{k: v for k, v in item.items() if k != missing}
                   for missing in ("composition", "compositionCardinality", "requiredOwner", "cascadeDeleteParts")]
        invalid.extend([dict(self.item, requiredOwner="false"), dict(self.item, cascadeDeleteParts="true"),
                        dict(item, requiredOwner=True), dict(item, cascadeDeleteParts="yes"),
                        dict(item, compositionCardinality="N:M"), dict(item, compositionCardinality="N:1"),
                        dict(item, context="Shelf"), dict(item, topology="tree", topologyCardinality="1:N"),
                        dict(item, ordered="true", orderedCardinality="1:N"),
                        dict(item, temporal="true", temporalCardinality="1:N")])
        for bad in invalid:
            with self.subTest(bad=bad), self.assertRaises(ImportFailure):
                publish_link(self.client, "t", "c", GROUP, bad, self.models, self.record)
        self.client.request.assert_not_called()
