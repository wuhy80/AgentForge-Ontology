package metadata

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
)

func TestMySQLConditionalCalculationResolvesNeighborEnums(t *testing.T) {
	dsn := os.Getenv("METADATA_TEST_DSN")
	if dsn == "" {
		t.Skip("set METADATA_TEST_DSN for isolated conditional calculation validation")
	}
	ctx := context.Background()
	engine, err := storage.Open(ctx, storage.Config{Driver: "mysql", DSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()
	if err := storage.Migrate(ctx, engine.DB(), "metadata", Migrations); err != nil {
		t.Fatal(err)
	}
	tenant := "conditional-calculation-" + c.NewID()
	defer func() {
		if _, err := engine.DB().Exec("DELETE FROM af_meta_definitions WHERE tenant_id=?", tenant); err != nil {
			t.Error(err)
		}
	}()
	enum := c.Definition{ID: c.NewID(), TenantID: tenant, CategoryID: c.NewID(), GroupID: c.NewID(), Kind: c.KindEnum, Name: "状态",
		Enum: &c.Enum{Values: []c.EnumValue{{Code: "active", Label: "有效"}, {Code: "old", Label: "历史", Deprecated: true}}}}
	neighbor := c.Definition{ID: c.NewID(), TenantID: tenant, CategoryID: enum.CategoryID, GroupID: enum.GroupID, Kind: c.KindSchema, Name: "明细",
		Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{
			{ID: "amount", Name: "金额", DataType: "decimal", Precision: 21, Scale: 3},
			{ID: "status", Name: "状态", DataType: "string", EnumID: enum.ID},
		}}}
	for _, definition := range []c.Definition{enum, neighbor} {
		encoded, _ := json.Marshal(definition)
		if _, err := engine.DB().Exec("INSERT INTO af_meta_definitions (id,tenant_id,category_id,group_id,kind,name,name_key,current_json,current_digest,status) VALUES (?,?,?,?,?,?,?,?,?,'active')",
			definition.ID, tenant, definition.CategoryID, definition.GroupID, definition.Kind, definition.Name, definition.Name, string(encoded), digestDefinition(definition)); err != nil {
			t.Fatal(err)
		}
	}
	root := c.Definition{ID: c.NewID(), TenantID: tenant, Kind: c.KindSchema, Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single"}}
	link := c.Definition{ID: c.NewID(), TenantID: tenant, Kind: c.KindLink, Link: &c.Link{SourceSchemaID: root.ID, TargetSchemaID: neighbor.ID, StorageBinding: &c.LinkStorageBinding{Mode: "managed"}}}
	relation := &c.CalculationRelation{LinkID: link.ID, Direction: "out", NeighborSchemaID: neighbor.ID, FieldID: "amount", Where: &c.Expression{Op: "eq", Field: "status", Value: json.RawMessage(`"old"`)}}
	root.Schema.Properties = []c.Property{{Calculation: &c.Calculation{Strategy: "virtual", Expression: c.CalculationExpression{Op: "avg", Relation: relation}}}}
	tx, err := engine.DB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	refs := map[string]c.Definition{link.ID: link}
	if err := validateCalculationLinks(ctx, tx, root, refs); err != nil {
		t.Fatal("neighbor enum's readable historic code rejected", err)
	}
	relation.Where.Value = json.RawMessage(`"unknown"`)
	if err := validateCalculationLinks(ctx, tx, root, refs); err == nil {
		t.Fatal("unknown neighbor enum code accepted")
	}
	relation.Where.Value = json.RawMessage(`"old"`)
	root.Schema.Properties[0].Calculation.Expression.Op, relation.FieldID = "count", ""
	if err := validateCalculationLinks(ctx, tx, root, refs); err != nil {
		t.Fatal("conditional count failed to load neighbor metadata", err)
	}
	root.TenantID = "another-tenant"
	if err := validateCalculationLinks(ctx, tx, root, refs); err == nil {
		t.Fatal("cross tenant neighbor accepted")
	}
}
