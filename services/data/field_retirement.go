package data

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func hasDeprecatedField(schema *c.Schema) bool {
	return schema != nil && slices.ContainsFunc(schema.Properties, func(field c.Property) bool { return field.Deprecated })
}

func platformFieldRetirement(ctx context.Context, db interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, raw, previous string, next c.Definition) ([]c.FieldRetirementImpact, error) {
	if !hasDeprecatedField(next.Schema) {
		return nil, nil
	}
	var old c.Definition
	if json.Unmarshal([]byte(raw), &old) != nil || old.Schema == nil || digest(old) != previous {
		return nil, problem(500, "mapping_corrupt", "无法核对原定义")
	}
	impact := fieldRetirementChanges(old.Schema, next.Schema)
	if len(impact) == 0 {
		return nil, nil
	}
	// Publication holds the schema gate while scanning. Saved-query writes
	// that introduce a reference to this schema acquire the same gate.
	rows, err := db.QueryContext(ctx, `SELECT template_json FROM af_data_saved_queries
 WHERE tenant_id=? ORDER BY user_id,id LIMIT ?`, next.TenantID, savedQueryImpactBudget+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	scanned := 0
	for rows.Next() {
		scanned++
		if scanned > savedQueryImpactBudget {
			for i := range impact {
				impact[i].ScanIncomplete = !impact[i].SavedQuery
			}
			break
		}
		var encoded string
		if err := rows.Scan(&encoded); err != nil {
			return nil, err
		}
		var input c.SavedQueryInput
		if len(encoded) > c.MaxSavedQueryBytes || json.Unmarshal([]byte(encoded), &input) != nil {
			return nil, problem(500, "saved_query_corrupt", "无法读取保存查询模板")
		}
		for i := range impact {
			impact[i].SavedQuery = impact[i].SavedQuery || savedQueryUsesField(&input.Query, next.ID, impact[i].FieldID)
		}
	}
	return impact, rows.Err()
}

func fieldRetirementChanges(old, next *c.Schema) []c.FieldRetirementImpact {
	active := make(map[string]bool, len(old.Properties))
	for _, field := range old.Properties {
		active[field.ID] = !field.Deprecated
	}
	inputs := make(map[string]bool)
	for _, field := range next.Properties {
		if field.Calculation != nil {
			for _, arg := range field.Calculation.Expression.Args {
				inputs[arg.FieldID] = true
			}
		}
	}
	var impact []c.FieldRetirementImpact
	stageInputs := make(map[string]bool)
	if next.Lifecycle != nil {
		for _, stage := range next.Lifecycle.Stages {
			for _, fieldID := range stage.ComputeInputs {
				stageInputs[fieldID] = true
			}
		}
	}
	for _, field := range next.Properties {
		if field.Deprecated && active[field.ID] {
			impact = append(impact, c.FieldRetirementImpact{
				FieldID: field.ID, Calculation: inputs[field.ID], StageCalculation: stageInputs[field.ID],
			})
		}
	}
	return impact
}
