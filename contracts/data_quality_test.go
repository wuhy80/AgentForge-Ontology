package contracts

import (
	"encoding/json"
	"strings"
	"testing"
)

func qualityTestSchema() *Schema {
	return &Schema{Properties: []Property{
		{ID: "amount", DataType: "decimal", Precision: 24, Scale: 3},
		{ID: "code", DataType: "string"},
		{ID: "status", DataType: "string", EnumID: "enum", EnumETag: "current", EnumValues: []EnumValue{{Code: "old", Deprecated: true}}},
		{ID: "body", DataType: "longtext"},
	}}
}

func TestDataQualityStableFieldsAndExactScalarConditions(t *testing.T) {
	schema := qualityTestSchema()
	schema.QualityRules = []DataQualityRule{
		{ID: NewID(), Name: "金额范围", Kind: "assertion", Enforce: true, Condition: &Expression{Op: "gte", Field: "amount", Value: json.RawMessage(`"9007199254740993.001"`)}},
		{ID: NewID(), Name: "业务编码", Kind: "duplicate", FieldIDs: []string{"code", "amount"}},
		{ID: NewID(), Name: "历史状态", Kind: "assertion", Condition: &Expression{Op: "eq", Field: "status", Value: json.RawMessage(`"old"`)}},
	}
	if err := ValidateQualityRules(schema, true); err != nil {
		t.Fatal(err)
	}
	fields, err := QualityRuleFields(schema, schema.QualityRules[1], true)
	if err != nil || len(fields) != 2 || fields[0] != "code" || fields[1] != "amount" {
		t.Fatalf("stable duplicate fields changed: %v %v", fields, err)
	}
	fields[0] = "mutated"
	if schema.QualityRules[1].FieldIDs[0] != "code" {
		t.Fatal("field discovery mutated definition")
	}
	schema.QualityRules[0].Condition.Value = json.RawMessage(`9007199254740993.001`)
	if ValidateQualityRules(schema, true) == nil {
		t.Fatal("JSON number bypassed exact decimal protocol")
	}
}

func TestDataQualityRejectsInvalidDefinitionsAndRetiredBindings(t *testing.T) {
	for name, change := range map[string]func(*Schema){
		"duplicate-rule-id": func(s *Schema) { s.QualityRules = append(s.QualityRules, s.QualityRules[0]) },
		"uppercase-id":      func(s *Schema) { s.QualityRules[0].ID = "AAAAAAAA-AAAA-4AAA-AAAA-AAAAAAAAAAAA" },
		"duplicate-name": func(s *Schema) {
			s.QualityRules = append(s.QualityRules, DataQualityRule{ID: NewID(), Name: "CHECK", Kind: "duplicate", FieldIDs: []string{"code"}})
		},
		"missing-condition": func(s *Schema) { s.QualityRules[0].Condition = nil },
		"mixed-rule":        func(s *Schema) { s.QualityRules[0].FieldIDs = []string{"code"} },
		"retired":           func(s *Schema) { s.Properties[0].Deprecated = true },
		"removed":           func(s *Schema) { s.Properties = s.Properties[1:] },
		"calculation":       func(s *Schema) { s.Properties[0].Calculation = &Calculation{} },
		"file":              func(s *Schema) { s.Properties[0].FileKind = "file" },
		"unknown-kind":      func(s *Schema) { s.QualityRules[0].Kind = "script" },
		"enforced-duplicate": func(s *Schema) {
			s.QualityRules[0] = DataQualityRule{ID: NewID(), Name: "check", Kind: "duplicate", Enforce: true, FieldIDs: []string{"code"}}
		},
		"repeated-key": func(s *Schema) {
			s.QualityRules[0] = DataQualityRule{ID: NewID(), Name: "check", Kind: "duplicate", FieldIDs: []string{"code", "code"}}
		},
		"large-text-key": func(s *Schema) {
			s.QualityRules[0] = DataQualityRule{ID: NewID(), Name: "check", Kind: "duplicate", FieldIDs: []string{"body"}}
		},
		"unknown-enum": func(s *Schema) {
			s.QualityRules[0].Condition = &Expression{Op: "eq", Field: "status", Value: json.RawMessage(`"unknown"`)}
		},
	} {
		t.Run(name, func(t *testing.T) {
			schema := qualityTestSchema()
			schema.QualityRules = []DataQualityRule{{ID: NewID(), Name: "check", Kind: "assertion", Condition: &Expression{Op: "isNotNull", Field: "amount"}}}
			change(schema)
			if ValidateQualityRules(schema, true) == nil {
				t.Fatal("invalid quality rule accepted")
			}
		})
	}
}

func TestDataQualitySharesTheConditionBudget(t *testing.T) {
	schema := qualityTestSchema()
	for i := 0; i < 20; i++ {
		condition := &Expression{Op: "and", Args: []Expression{{Op: "isNull", Field: "code"}, {Op: "isNotNull", Field: "amount"}}}
		schema.QualityRules = append(schema.QualityRules, DataQualityRule{ID: NewID(), Name: strings.Repeat("规", i+1), Kind: "assertion", Condition: condition})
	}
	if err := ValidateQualityRules(schema, false); err != nil {
		t.Fatal("60 shared condition nodes rejected", err)
	}
	schema.QualityRules[0].Condition.Args = append(schema.QualityRules[0].Condition.Args, make([]Expression, 5)...)
	for i := 2; i < len(schema.QualityRules[0].Condition.Args); i++ {
		schema.QualityRules[0].Condition.Args[i] = Expression{Op: "isNull", Field: "code"}
	}
	if ValidateQualityRules(schema, false) == nil {
		t.Fatal("65 shared nodes accepted")
	}
}
