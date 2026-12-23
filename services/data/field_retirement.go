package data

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

type fieldImpactReader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// A family shares this budget across every member, including repeated scans.
// Exhaustion cannot certify absence of references and therefore blocks change.
type fieldImpactBudget struct {
	templates, jobs, bytes int
	strict                 bool
}

func newFieldImpactBudget() *fieldImpactBudget {
	return &fieldImpactBudget{templates: savedQueryImpactBudget, jobs: 32, bytes: 2 * c.MaxDataRequestBytes}
}

func platformFieldRetirement(ctx context.Context, db interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, raw, previous string, next c.Definition) ([]c.FieldRetirementImpact, error) {
	return platformFieldRetirementBudget(ctx, db, raw, previous, next, newFieldImpactBudget())
}

func platformFieldRetirementBudget(ctx context.Context, db fieldImpactReader, raw, previous string, next c.Definition, budget *fieldImpactBudget) ([]c.FieldRetirementImpact, error) {
	var old c.Definition
	if json.Unmarshal([]byte(raw), &old) != nil || old.Schema == nil || digest(old) != previous {
		return nil, problem(500, "mapping_corrupt", "无法核对原定义")
	}
	return scanFieldImpact(ctx, db, old, next, budget, false)
}

func blocksFieldChange(field c.FieldRetirementImpact) bool {
	return field.SavedQuery || field.Calculation || field.StageCalculation || field.StageRouting || field.CSVImport || field.Index || field.ScanIncomplete
}

func scanFieldImpact(ctx context.Context, db fieldImpactReader, old, next c.Definition, budget *fieldImpactBudget, postgres bool) ([]c.FieldRetirementImpact, error) {
	impact := fieldRetirementChanges(old.Schema, next.Schema)
	if len(impact) == 0 {
		return nil, nil
	}
	// Publication holds the schema gate while scanning. Saved-query writes
	// that introduce a reference to this schema acquire the same gate.
	rows, err := db.QueryContext(ctx, managedSQL(`SELECT template_json FROM af_data_saved_queries
 WHERE tenant_id=? ORDER BY user_id,id LIMIT ?`, postgres), next.TenantID, budget.templates+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		if budget.templates == 0 {
			for i := range impact {
				impact[i].ScanIncomplete = !impact[i].SavedQuery
			}
			break
		}
		var encoded string
		if err := rows.Scan(&encoded); err != nil {
			return nil, err
		}
		budget.templates--
		budget.bytes -= len(encoded)
		if budget.bytes < 0 {
			for i := range impact {
				impact[i].ScanIncomplete = true
			}
			break
		}
		var input c.SavedQueryInput
		if len(encoded) > c.MaxSavedQueryBytes || json.Unmarshal([]byte(encoded), &input) != nil {
			return nil, problem(500, "saved_query_corrupt", "无法读取保存查询模板")
		}
		if budget.strict {
			decoder := json.NewDecoder(bytes.NewBufferString(encoded))
			decoder.DisallowUnknownFields()
			if decoder.Decode(&input) != nil || savedInputFields(input) != nil {
				return nil, problem(500, "saved_query_corrupt", "无法确认保存查询模板的受支持字段绑定")
			}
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
	err = checkCSVFieldImpactBudget(ctx, db, old, impact, budget, postgres)
	return impact, err
}

// Only uncommitted rows in live jobs can still write a field. The first schema
// column covers legacy jobs, the chunk target plan covers multi-source jobs.
func checkCSVFieldImpact(ctx context.Context, db interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, model c.Definition, impact []c.FieldRetirementImpact) error {
	return checkCSVFieldImpactBudget(ctx, db, model, impact, newFieldImpactBudget(), false)
}

func checkCSVFieldImpactBudget(ctx context.Context, db fieldImpactReader, model c.Definition, impact []c.FieldRetirementImpact, budget *fieldImpactBudget, postgres bool) error {
	inPlan := "JSON_CONTAINS(JSON_EXTRACT(mapped_target,'$.chunks'),JSON_OBJECT('schemaId',?))"
	chunk := "chunk_data"
	if postgres {
		// An unreadable plan may contain the target in a later chunk. Include
		// it in the budget and mark the scan incomplete rather than casting it.
		inPlan = "CASE WHEN " + pgCSVInvalidTarget + " THEN TRUE ELSE " + pgCSVTargetContainsSchema + " END"
		chunk = "CASE WHEN " + pgCSVInvalidTarget + " THEN NULL ELSE chunk_data END"
	}
	stmt := `SELECT next_chunk,total_chunks,schema_id,schema_etag,mapped_target,` + chunk + ` FROM af_data_csv_imports
 WHERE tenant_id=? AND (schema_id=? OR ` + inPlan + `)
 AND status IN ('queued','pausing','paused','failed') AND expires_at>` + managedNow(postgres) + `
 ORDER BY subject_id,id LIMIT ?`
	rows, err := db.QueryContext(ctx, managedSQL(stmt, postgres), model.TenantID, model.ID, model.ID, budget.jobs+1)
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
	for rows.Next() {
		if budget.jobs == 0 {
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
		budget.jobs--
		budget.bytes -= len(raw) + len(plan)
		if len(raw) > c.MaxDataRequestBytes || budget.bytes < 0 || json.Unmarshal(raw, &chunks) != nil ||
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
	stageRouting := make(map[string]bool)
	indexFields := make(map[string]bool)
	deprecated := make(map[string]bool)
	for _, field := range next.Properties {
		deprecated[field.ID] = field.Deprecated
	}
	for _, index := range next.Indexes {
		for _, id := range index.FieldIDs {
			indexFields[id] = true
		}
	}
	if next.Lifecycle != nil {
		for _, stage := range next.Lifecycle.Stages {
			ids, _ := c.LifecycleRoutingFields(next, stage.Routing, false)
			for _, id := range ids {
				stageRouting[id] = true
			}
			for _, fieldID := range stage.ComputeInputs {
				stageInputs[fieldID] = true
			}
		}
	}
	for _, field := range c.AffectedSchemaFields(old, next) {
		impact = append(impact, c.FieldRetirementImpact{
			FieldID: field.ID, Calculation: inputs[field.ID], StageCalculation: stageInputs[field.ID], StageRouting: stageRouting[field.ID], Index: indexFields[field.ID] && deprecated[field.ID],
		})
	}
	return impact
}
