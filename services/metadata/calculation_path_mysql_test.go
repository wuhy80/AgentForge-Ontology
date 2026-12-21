package metadata

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestMySQLCalculationPathEndpointsAndIntermediateEnums(t *testing.T) {
	testCalculationPathEndpointsAndIntermediateEnums(t, "mysql")
}

func TestPostgreSQLCalculationPathEndpointsAndIntermediateEnums(t *testing.T) {
	testCalculationPathEndpointsAndIntermediateEnums(t, "postgresql")
}

func testCalculationPathEndpointsAndIntermediateEnums(t *testing.T, driver string) {
	engine := metadataTestEngine(t, driver)
	db := databaseFor(engine)
	ctx := context.Background()
	tenant := "calculation-path-" + c.NewID()
	defer func() {
		if _, err := db.Exec("DELETE FROM af_meta_definitions WHERE tenant_id=?", tenant); err != nil {
			t.Error("clean isolated definition fixtures")
		}
	}()
	enum := c.Definition{ID: c.NewID(), TenantID: tenant, CategoryID: c.NewID(), GroupID: c.NewID(), Kind: c.KindEnum, Name: "中间状态", Enum: &c.Enum{Values: []c.EnumValue{{Code: "old", Label: "历史", Deprecated: true}}}}
	model := func(name string, properties []c.Property) c.Definition {
		return c.Definition{ID: c.NewID(), TenantID: tenant, CategoryID: enum.CategoryID, GroupID: enum.GroupID, Kind: c.KindSchema, Name: name,
			Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: properties}}
	}
	root := model("根对象", nil)
	middle := model("中间对象", []c.Property{{ID: "status", Name: "状态", DataType: "string", EnumID: enum.ID}})
	final := model("终点对象", []c.Property{{ID: "amount", Name: "金额", DataType: "decimal", Precision: 21, Scale: 3}})
	for _, definition := range []c.Definition{enum, middle, final} {
		encoded, _ := json.Marshal(definition)
		if _, err := db.Exec("INSERT INTO af_meta_definitions (id,tenant_id,category_id,group_id,kind,name,name_key,current_json,current_digest,status) VALUES (?,?,?,?,?,?,?,?,?,'active')",
			definition.ID, tenant, definition.CategoryID, definition.GroupID, definition.Kind, definition.Name, []byte(definition.Name), string(encoded), digestDefinition(definition)); err != nil {
			t.Fatal("insert isolated calculation path fixture")
		}
	}
	link := func(source, target string) c.Definition {
		return c.Definition{ID: c.NewID(), TenantID: tenant, Kind: c.KindLink, Link: &c.Link{SourceSchemaID: source, TargetSchemaID: target, StorageBinding: &c.LinkStorageBinding{Mode: "managed"}}}
	}
	first, second := link(root.ID, middle.ID), link(final.ID, middle.ID)
	refs := map[string]c.Definition{first.ID: first, second.ID: second}
	original := c.CalculationRelation{FieldID: "amount", Path: []c.CalculationRelationStep{
		{LinkID: first.ID, Direction: "out", NeighborSchemaID: middle.ID, Where: &c.Expression{Op: "eq", Field: "status", Value: json.RawMessage(`"old"`)}},
		{LinkID: second.ID, Direction: "in", NeighborSchemaID: final.ID, Where: &c.Expression{Op: "gt", Field: "amount", Value: json.RawMessage(`"9007199254740993.001"`)}},
	}}
	validate := func(relation c.CalculationRelation) error {
		t.Helper()
		root.Schema.Properties = []c.Property{{Calculation: &c.Calculation{Strategy: "virtual", Expression: c.CalculationExpression{Op: "sum", Relation: &relation}}}}
		tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
		if err != nil {
			t.Fatal("begin read-only path transaction")
		}
		defer tx.Rollback()
		return validateCalculationLinks(ctx, tx, root, refs)
	}
	clone := func() c.CalculationRelation {
		encoded, _ := json.Marshal(original)
		var copy c.CalculationRelation
		if err := json.Unmarshal(encoded, &copy); err != nil {
			t.Fatal("clone calculation path")
		}
		return copy
	}
	if err := validate(clone()); err != nil {
		t.Fatal("valid path with intermediate historic enum rejected")
	}
	four := clone()
	four.Path = append(four.Path, c.CalculationRelationStep{LinkID: second.ID, Direction: "out", NeighborSchemaID: middle.ID}, four.Path[1])
	if err := validate(four); err != nil {
		t.Fatal("four-hop finite cyclic path rejected")
	}
	for _, name := range []string{"wrong-direction", "wrong-neighbor", "intermediate-enum", "intermediate-field", "final-field", "cross-tenant-link", "context-link", "mapped-link"} {
		t.Run(name, func(t *testing.T) {
			copy := clone()
			defer func() { refs[first.ID], refs[second.ID] = first, second }()
			switch name {
			case "wrong-direction":
				copy.Path[1].Direction = "out"
			case "wrong-neighbor":
				copy.Path[1].NeighborSchemaID = middle.ID
			case "intermediate-enum":
				copy.Path[0].Where.Value = json.RawMessage(`"unknown"`)
			case "intermediate-field":
				copy.Path[0].Where = &c.Expression{Op: "isNull", Field: "amount"}
			case "final-field":
				copy.FieldID = "status"
			case "cross-tenant-link":
				other := second
				other.TenantID = "other-tenant"
				refs[second.ID] = other
			case "context-link", "mapped-link":
				other := second
				body := *second.Link
				other.Link = &body
				if name == "context-link" {
					body.ContextSchemaID = root.ID
				} else {
					body.StorageBinding = &c.LinkStorageBinding{Mode: "junction"}
				}
				refs[second.ID] = other
			}
			if err := validate(copy); err == nil {
				t.Fatal("invalid path accepted")
			}
		})
	}
	if _, err := db.Exec("UPDATE af_meta_definitions SET status='disabled' WHERE tenant_id=? AND id=?", tenant, middle.ID); err != nil {
		t.Fatal("disable isolated intermediate model")
	}
	if err := validate(clone()); err == nil {
		t.Fatal("disabled intermediate model accepted")
	}
}
