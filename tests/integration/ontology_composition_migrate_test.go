package integration_test

import (
	"encoding/json"
	"net/http/httptest"
	"strconv"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

const migrationCompositionName = "订单明细归属"

func compositionMigrationFixture(admin *publicSecurityHTTP, data *httptest.Server) migrationFixture {
	return func(source, sourceGroup, target, originalGroup string,
		publish func(c.Definition) c.CurrentDefinition) (c.CurrentDefinition, migrationCheck) {
		model := func(category, group, name string) c.CurrentDefinition {
			return publish(c.Definition{CategoryID: category, GroupID: group, Kind: c.KindSchema, Name: name,
				Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single",
					Properties: []c.Property{{ID: c.NewID(), Name: "名称", DataType: "string", Nullable: true}}}})
		}
		owner, part := model(source, sourceGroup, "订单"), model(source, sourceGroup, "明细")
		original := publish(c.Definition{CategoryID: source, GroupID: sourceGroup, Kind: c.KindLink, Name: migrationCompositionName,
			Link: &c.Link{SourceSchemaID: owner.Definition.ID, TargetSchemaID: part.Definition.ID, ForwardName: "包含明细", ReverseName: "所属订单",
				Cardinality: "1:N", OnDelete: "restrict", StorageBinding: &c.LinkStorageBinding{Mode: "managed"},
				Composition: true, RequiredOwner: true, CascadeDeleteParts: true, Properties: ontologyEdgeProperties()}})
		existing := model(target, originalGroup, "订单")
		return existing, func(t *testing.T, current map[string]c.CurrentDefinition, newGroup string) {
			root, child, relation := current["订单"].Definition, current["明细"].Definition, current[migrationCompositionName].Definition
			link := relation.Link
			if root.ID != existing.Definition.ID || current["订单"].ETag != existing.ETag ||
				child.ID == part.Definition.ID || child.GroupID != newGroup || relation.ID == original.Definition.ID ||
				relation.GroupID != newGroup || link == nil || link.SourceSchemaID != root.ID || link.TargetSchemaID != child.ID ||
				!link.Composition || !link.RequiredOwner || !link.CascadeDeleteParts || link.Cardinality != "1:N" ||
				link.OnDelete != "restrict" || link.StorageBinding == nil || link.StorageBinding.Mode != "managed" ||
				len(link.Properties) != len(original.Definition.Link.Properties) {
				t.Fatal("composition migration changed ownership, cascade settings or endpoint bindings")
			}
			objects := func(d c.Definition) string { return data.URL + "/data/schemas/" + d.ID + "/instances" }
			values := func(d c.Definition) map[string]json.RawMessage {
				return map[string]json.RawMessage{d.Schema.Properties[0].ID: raw(d.Name)}
			}
			var failure c.Error
			admin.request("POST", objects(child), c.WriteRequest{IdempotencyKey: c.NewID(), Values: values(child)}, nil, 409, &failure)
			if failure.Code != "composition_required" {
				t.Fatal("standalone creation must be rejected by the migrated required-owner constraint")
			}
			var result c.WriteTransactionResult
			admin.request("POST", data.URL+"/data/transactions", c.WriteTransactionRequest{
				IdempotencyKey: c.NewID(),
				Operations: []c.TransactionOperation{
					{ClientKey: "owner", Operation: "create", SchemaID: root.ID, Values: values(root)},
					{ClientKey: "part", Operation: "create", SchemaID: child.ID, Values: values(child)},
				},
				Links: []c.TransactionLinkCreate{{ClientKey: "owns", LinkID: relation.ID, LinkETag: current[migrationCompositionName].ETag,
					Source: c.TransactionEndpoint{ClientKey: "owner"}, Target: c.TransactionEndpoint{ClientKey: "part"},
					Values: ontologyEdgeValues(link.Properties)}},
			}, nil, 200, &result)
			if !result.Committed || !result.Atomic || len(result.LinkResults) != 1 {
				if result.Error != nil {
					t.Fatalf("composition transaction failed with code=%s", result.Error.Code)
				}
				t.Fatal("atomic owner, part and composition creation failed")
			}
			edge := result.LinkResults[0].Instance
			var other c.Instance
			admin.request("POST", objects(root), c.WriteRequest{IdempotencyKey: c.NewID(), Values: values(root)}, nil, 201, &other)
			admin.request("POST", data.URL+"/data/links/"+relation.ID+"/instances",
				c.LinkWriteRequest{SourceID: other.ID, TargetID: edge.TargetID}, nil, 409, nil)
			readOntologyPropertyEdge(t, graphSite{admin: admin, data: data}, relation.ID, edge.SourceID, edge.TargetID, "", link.Properties)
			path := objects(root) + "/" + edge.SourceID
			var row c.Instance
			admin.request("GET", path, nil, nil, 200, &row)
			cascadePreview(t, admin, path+"/cascade-delete", map[string]string{"If-Match": strconv.Quote(row.ETag)}, []c.CascadeDeleteNode{
				{SchemaID: root.ID, ID: edge.SourceID},
				{SchemaID: child.ID, ID: edge.TargetID, ParentSchemaID: root.ID, ParentID: edge.SourceID, LinkID: relation.ID, EdgeID: edge.ID, Depth: 1},
			})
			admin.request("GET", objects(child)+"/"+edge.TargetID, nil, nil, 200, nil)
		}
	}
}
