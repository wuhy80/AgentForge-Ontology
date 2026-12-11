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
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	err = checkCSVFieldImpact(ctx, db, old, impact)
	return impact, err
}

// Only uncommitted rows in live jobs can still write a field. The first schema
// column covers legacy jobs, the chunk target plan covers multi-source jobs.
func checkCSVFieldImpact(ctx context.Context, db interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, model c.Definition, impact []c.FieldRetirementImpact) error {
	const jobBudget = 32
	rows, err := db.QueryContext(ctx, `SELECT next_chunk,total_chunks,schema_id,schema_etag,mapped_target,chunk_data FROM af_data_csv_imports
 WHERE tenant_id=? AND (schema_id=? OR JSON_CONTAINS(JSON_EXTRACT(mapped_target,'$.chunks'),JSON_OBJECT('schemaId',?)))
 AND status IN ('queued','pausing','paused','failed') AND expires_at>UTC_TIMESTAMP(6)
 ORDER BY subject_id,id LIMIT ?`, model.TenantID, model.ID, model.ID, jobBudget+1)
	if err != nil {
		return err
	}
	defer rows.Close()
	fields := make(map[string]int, len(impact))
	for i, field := range impact {
		fields[field.FieldID] = i
	}
	names := make(map[string]int, len(impact))
	for _, prop := range model.Schema.Properties {
		if i, affected := fields[prop.ID]; affected {
			names[nameKey(prop.Name)] = i
		}
	}
	incomplete := func() {
		for i := range impact {
			impact[i].ScanIncomplete = true
		}
	}
	bytesLeft := 2 * c.MaxDataRequestBytes
	for scanned := 0; rows.Next(); scanned++ {
		if scanned == jobBudget {
			incomplete()
			break
		}
		var first, total int
		var schema, etag string
		var raw, plan []byte
		if err := rows.Scan(&first, &total, &schema, &etag, &plan, &raw); err != nil {
			return err
		}
		var chunks [][]c.TransactionOperation
		bytesLeft -= len(raw)
		if len(raw) > c.MaxDataRequestBytes || bytesLeft < 0 || json.Unmarshal(raw, &chunks) != nil ||
			len(chunks) != total || first < 0 || first >= total {
			incomplete()
			break
		}
		for index := first; index < total; index++ {
			chunk := chunks[index]
			target, err := csvTargetAt(plan, index, schema, etag)
			if err != nil || validateCSVChunk(target.SchemaID, target.ETag, chunk) != nil {
				incomplete()
				break
			}
			if target.SchemaID != model.ID {
				continue
			}
			for _, op := range chunk {
				for id := range op.Values {
					if i, ok := fields[id]; ok {
						impact[i].CSVImport = true
					} else if i, ok := names[nameKey(id)]; ok {
						impact[i].CSVImport = true
					}
				}
			}
		}
	}
	return rows.Err()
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
	indexFields := make(map[string]bool)
	for _, index := range next.Indexes {
		for _, id := range index.FieldIDs {
			indexFields[id] = true
		}
	}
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
				FieldID: field.ID, Calculation: inputs[field.ID], StageCalculation: stageInputs[field.ID], Index: indexFields[field.ID],
			})
		}
	}
	return impact
}
