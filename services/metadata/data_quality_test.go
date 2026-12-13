package metadata

import (
	"encoding/json"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestDataQualityCanonicalIdentityAndNames(t *testing.T) {
	d := validSchema()
	d.Schema.QualityRules = []c.DataQualityRule{{Name: "  业务条件  ", Kind: "assertion", Condition: &c.Expression{Op: "isNotNull", Field: "field-1"}}}
	if err := canonicalDefinition(&d, true); err != nil {
		t.Fatal(err)
	}
	rule := d.Schema.QualityRules[0]
	if rule.Name != "业务条件" || !lifecycleID.MatchString(rule.ID) {
		t.Fatalf("rule not canonical: %+v", rule)
	}
	d.Schema.QualityRules[0].ID = strings.ToUpper(rule.ID)
	if err := canonicalDefinition(&d, false); err != nil || d.Schema.QualityRules[0].ID != rule.ID {
		t.Fatal("stable ID changed during canonicalization", err)
	}
	d.Schema.QualityRules = append(d.Schema.QualityRules, c.DataQualityRule{ID: c.NewID(), Name: "Straße", Kind: "duplicate", FieldIDs: []string{"field-1"}}, c.DataQualityRule{ID: c.NewID(), Name: "STRASSE", Kind: "duplicate", FieldIDs: []string{"field-1"}})
	if canonicalDefinition(&d, false) == nil {
		t.Fatal("Unicode-equivalent rule names accepted")
	}
}

func TestDataQualityUpdatesAndFieldRetirement(t *testing.T) {
	old := validSchema()
	next := validSchema()
	next.Schema.QualityRules = []c.DataQualityRule{{ID: c.NewID(), Name: "业务条件", Kind: "assertion", Enforce: true, Condition: &c.Expression{Op: "ne", Field: "field-1", Value: json.RawMessage(`""`)}}}
	if err := canonicalDefinition(&next, false); err != nil {
		t.Fatal(err)
	}
	if err := compatibleUpdate(old, next); err != nil {
		t.Fatal("runtime quality rules required a storage migration", err)
	}
	if len(next.Schema.QualityRules) != 1 {
		t.Fatal("compatibility check mutated rule configuration")
	}
	next.Schema.Properties[0].Deprecated = true
	if canonicalDefinition(&next, false) == nil {
		t.Fatal("retirement ignored current quality rule dependency")
	}
	next.Schema.QualityRules = nil
	if err := canonicalDefinition(&next, false); err != nil {
		t.Fatal("retirement after removing the quality rule rejected", err)
	}
	old.Schema.Mode, next.Schema.Mode = "db_2_schema", "db_2_schema"
	old.Schema.StorageBinding = &c.StorageBinding{DataSourceID: "source", Table: "records", IDColumn: "id"}
	next.Schema.StorageBinding = old.Schema.StorageBinding
	next.Schema.Properties[0].Deprecated = false
	next.Schema.QualityRules = []c.DataQualityRule{{ID: c.NewID(), Name: "编码检查", Kind: "duplicate", FieldIDs: []string{"field-1"}}}
	if err := compatibleUpdate(old, next); err != nil {
		t.Fatal("mapped quality-only update rejected", err)
	}
}
