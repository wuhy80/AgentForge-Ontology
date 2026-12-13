package metadata

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
)

func TestMySQLDataQualityResolvesCurrentEnumRules(t *testing.T) {
	dsn := os.Getenv("METADATA_TEST_DSN")
	if dsn == "" {
		t.Skip("set METADATA_TEST_DSN for isolated data quality validation")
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
	tenant := "quality-metadata-" + c.NewID()
	defer func() {
		if _, err := engine.DB().Exec("DELETE FROM af_meta_definitions WHERE tenant_id=?", tenant); err != nil {
			t.Error(err)
		}
	}()
	enum := c.Definition{ID: c.NewID(), TenantID: tenant, CategoryID: c.NewID(), GroupID: c.NewID(), Kind: c.KindEnum, Name: "质量检查状态",
		Enum: &c.Enum{Values: []c.EnumValue{{Code: "active", Label: "可用"}, {Code: "old", Label: "历史", Deprecated: true}}}}
	encoded, _ := json.Marshal(enum)
	if _, err := engine.DB().Exec("INSERT INTO af_meta_definitions (id,tenant_id,category_id,group_id,kind,name,name_key,current_json,current_digest,status) VALUES (?,?,?,?,?,?,?,?,?,'active')",
		enum.ID, tenant, enum.CategoryID, enum.GroupID, enum.Kind, enum.Name, enum.Name, string(encoded), digestDefinition(enum)); err != nil {
		t.Fatal(err)
	}
	schema := c.Definition{ID: c.NewID(), TenantID: tenant, CategoryID: enum.CategoryID, GroupID: enum.GroupID, Kind: c.KindSchema, Name: "质量检查对象",
		Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{{ID: "status", Name: "状态", DataType: "string", EnumID: enum.ID}},
			QualityRules: []c.DataQualityRule{{ID: c.NewID(), Name: "允许历史状态", Kind: "assertion", Condition: &c.Expression{Op: "eq", Field: "status", Value: json.RawMessage(`"old"`)}}}}}
	if err := canonicalDefinition(&schema, false); err != nil {
		t.Fatal(err)
	}
	tx, err := engine.DB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := validateEnumReferences(ctx, tx, schema); err != nil {
		t.Fatal("known historical enum code rejected", err)
	}
	if schema.Schema.Properties[0].EnumValues != nil || schema.Schema.Properties[0].EnumETag != "" {
		t.Fatal("quality validation persisted derived enum metadata")
	}
	schema.Schema.QualityRules[0].Condition.Value = json.RawMessage(`"missing"`)
	var problem *apiError
	if err := validateEnumReferences(ctx, tx, schema); !errors.As(err, &problem) || problem.code != "invalid_quality_rule" {
		t.Fatalf("unknown enum quality constant accepted: %v", err)
	}
	schema.Schema.QualityRules[0].Condition.Value = json.RawMessage(`"old"`)
	schema.TenantID = "other-tenant"
	if err := validateEnumReferences(ctx, tx, schema); err == nil {
		t.Fatal("cross-tenant enum quality rule accepted")
	}
}
