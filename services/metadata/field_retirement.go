package metadata

import (
	"context"
	"database/sql"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

type fieldPolicyReferences interface {
	FieldPolicyReferences(context.Context, *sql.Tx, string, string, map[string]bool, bool) (map[string]bool, error)
}

func (h *handler) metadataFieldRetirement(ctx context.Context, tx *metadataTx, current sql.NullString, next c.Definition) ([]c.FieldRetirementImpact, error) {
	if next.Schema == nil || !current.Valid {
		return nil, nil
	}
	old, err := parseDefinition(current)
	if err != nil {
		return nil, err
	}
	if len(c.AffectedSchemaFields(old.Schema, next.Schema)) == 0 {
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
	return h.metadataFieldRetirementSnapshot(ctx, tx, old, next, definitions, lock)
}

// The family caller supplies one bounded tenant snapshot with every candidate
// current overlaid. Policy reads share the same transaction and lock boundary.
func (h *handler) metadataFieldRetirementSnapshot(ctx context.Context, tx *metadataTx, old, next c.Definition, definitions []impactDefinition, lock bool) ([]c.FieldRetirementImpact, error) {
	retiring := make(map[string]bool)
	affected := c.AffectedSchemaFields(old.Schema, next.Schema)
	for _, field := range affected {
		retiring[field.ID] = true
	}
	if len(retiring) == 0 {
		return nil, nil
	}
	policies, ok := h.cfg.CallablePolicyReferences.(fieldPolicyReferences)
	if !ok {
		return nil, problem(503, "policy_impact_unavailable", "无法复核字段相关策略")
	}
	policyFields, err := policies.FieldPolicyReferences(ctx, tx.tx, next.TenantID, next.ID, retiring, lock)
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

func (h *handler) metadataSchemaFamilyImpact(ctx context.Context, tx *metadataTx, f *schemaFamilyPublication, lock bool) error {
	if f.manifest.ChangeKind != c.SchemaFamilyAlterationV1 && f.manifest.ChangeKind != c.SchemaFamilyRetirementV1 && f.manifest.ChangeKind != c.SchemaFamilyRemovalV1 {
		return nil
	}
	definitions, err := readImpactSnapshot(ctx, tx, f.manifest.Members[0].Definition.TenantID)
	if err != nil {
		return err
	}
	candidates := make(map[string]c.Definition, len(f.manifest.Members))
	for _, member := range f.manifest.Members {
		candidates[member.Definition.ID] = member.Definition
	}
	for i := range definitions {
		if candidate, ok := candidates[definitions[i].d.ID]; ok && definitions[i].summary.View == "current" {
			definitions[i].d = candidate
		}
	}
	for _, member := range f.manifest.Members {
		blocked, err := h.metadataFieldRetirementSnapshot(ctx, tx, member.Previous.Definition, member.Definition, definitions, lock)
		if err != nil {
			return err
		}
		if len(blocked) > 0 {
			return problem(422, "field_retirement_blocked", "继承族受影响字段仍有当前或草稿引用，请先迁移调用方、计算或权限配置")
		}
	}
	return nil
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
