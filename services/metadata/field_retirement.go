package metadata

import (
	"context"
	"database/sql"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

type fieldPolicyReferences interface {
	FieldPolicyReferences(context.Context, *sql.Tx, string, string, map[string]bool, bool) (map[string]bool, error)
}

func (h *handler) metadataFieldRetirement(ctx context.Context, tx *sql.Tx, current sql.NullString, next c.Definition) ([]c.FieldRetirementImpact, error) {
	if next.Schema == nil || !current.Valid {
		return nil, nil
	}
	old, err := parseDefinition(current)
	if err != nil {
		return nil, err
	}
	retiring := make(map[string]bool)
	affected := c.AffectedSchemaFields(old.Schema, next.Schema)
	for _, field := range affected {
		retiring[field.ID] = true
	}
	if len(retiring) == 0 {
		return nil, nil
	}
	lock := tx != nil
	if !lock {
		tx, err = h.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
	}
	definitions, err := readImpactSnapshot(ctx, tx, next.TenantID)
	if err != nil {
		return nil, err
	}
	policies, ok := h.cfg.CallablePolicyReferences.(fieldPolicyReferences)
	if !ok {
		return nil, problem(503, "policy_impact_unavailable", "无法复核字段相关策略")
	}
	policyFields, err := policies.FieldPolicyReferences(ctx, tx, next.TenantID, next.ID, retiring, lock)
	if err != nil {
		return nil, err
	}
	actionFields, functionFields := recordRetirementReferences(next.ID, retiring, definitions)
	relationInputs, err := calculationRetirementReferences(next, definitions)
	if err != nil {
		return nil, err
	}
	writeFields := map[string]bool{}
	broadWrite := false
	for _, entry := range definitions {
		call := callableBody(entry.d)
		if call == nil || call.SideEffects != "dataWrite" {
			continue
		}
		for _, grant := range call.DataWrite {
			if grant.SchemaID != next.ID {
				continue
			}
			if grant.FieldBindings == nil {
				broadWrite = broadWrite || call.AllowsDataWrite(next.ID, "", "create") || call.AllowsDataWrite(next.ID, "", "update") || call.AllowsDataWrite(next.ID, "", "upsert")
			}
			for _, id := range grant.FieldBindings {
				writeFields[id] = true
			}
		}
	}
	var result []c.FieldRetirementImpact
	for _, field := range affected {
		writeTarget := broadWrite || writeFields[field.ID]
		if relationInputs[field.ID] || actionFields[field.ID] || functionFields[field.ID] || policyFields[field.ID] || writeTarget {
			result = append(result, c.FieldRetirementImpact{
				FieldID: field.ID, Calculation: relationInputs[field.ID], ActionRecordRead: actionFields[field.ID], FunctionRecordRead: functionFields[field.ID], PermissionPolicy: policyFields[field.ID], CallableWrite: writeTarget,
			})
		}
	}
	return result, nil
}

func calculationRetirementReferences(next c.Definition, definitions []impactDefinition) (map[string]bool, error) {
	references := map[string]bool{}
	read := func(schema *c.Schema) error {
		if schema == nil {
			return nil
		}
		for _, property := range schema.Properties {
			if property.Calculation == nil {
				continue
			}
			ref := property.Calculation.Expression.Relation
			if ref == nil {
				continue
			}
			steps := ref.Steps()
			for index, step := range steps {
				if step.NeighborSchemaID != next.ID {
					continue
				}
				if index == len(steps)-1 && ref.FieldID != "" {
					references[ref.FieldID] = true
				}
				fields, err := c.CalculationConditionFields(nil, step.Where, false)
				if err != nil {
					return problem(422, "invalid_calculation_condition", "已有汇总条件不可用，无法确认字段引用")
				}
				for _, id := range fields {
					references[id] = true
				}
			}
		}
		return nil
	}
	for _, entry := range definitions {
		if entry.d.ID == next.ID {
			continue
		}
		if err := read(entry.d.Schema); err != nil {
			return nil, err
		}
	}
	if err := read(next.Schema); err != nil {
		return nil, err
	}
	return references, nil
}

func recordRetirementReferences(schemaID string, retiring map[string]bool, definitions []impactDefinition) (actions, functions map[string]bool) {
	actions, functions = make(map[string]bool), make(map[string]bool)
	for _, entry := range definitions {
		call := callableBody(entry.d)
		if call == nil || call.RecordRead == nil || call.RecordRead.SchemaID != schemaID {
			continue
		}
		referenced := actions
		if entry.d.Kind == c.KindFunction {
			referenced = functions
		}
		for _, id := range call.RecordRead.FieldIDs {
			if retiring[id] {
				referenced[id] = true
			}
		}
	}
	return actions, functions
}
