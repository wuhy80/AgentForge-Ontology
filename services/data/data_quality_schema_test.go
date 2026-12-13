package data

import (
	"encoding/json"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestDataQualityRulesDoNotChangeStorageSignature(t *testing.T) {
	field := c.NewID()
	d := c.Definition{ID: c.NewID(), TenantID: "quality-test", Kind: c.KindSchema, Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{{ID: field, Name: "编码", DataType: "string"}}}}
	before := storageSignature(d)
	d.Schema.QualityRules = []c.DataQualityRule{{ID: c.NewID(), Name: "编码必填", Kind: "assertion", Enforce: true, Condition: &c.Expression{Op: "ne", Field: field, Value: json.RawMessage(`""`)}}}
	if err := validateSchema(d); err != nil {
		t.Fatal(err)
	}
	if before != storageSignature(d) {
		t.Fatal("quality rules changed physical storage signature")
	}
	d.Schema.Properties[0].Deprecated = true
	if validateSchema(d) == nil {
		t.Fatal("Data accepted a retired quality field")
	}
}
