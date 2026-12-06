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
	marked := make(map[string]bool)
	for _, field := range next.Schema.Properties {
		if field.Deprecated {
			marked[field.ID] = true
		}
	}
	if len(marked) == 0 {
		return nil, nil
	}
	old, err := parseDefinition(current)
	if err != nil {
		return nil, err
	}
	retiring := make(map[string]bool)
	for _, field := range old.Schema.Properties {
		if !field.Deprecated && marked[field.ID] {
			retiring[field.ID] = true
		}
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
	var result []c.FieldRetirementImpact
	for _, field := range next.Schema.Properties {
		if actionFields[field.ID] || functionFields[field.ID] || policyFields[field.ID] {
			result = append(result, c.FieldRetirementImpact{
				FieldID: field.ID, ActionRecordRead: actionFields[field.ID], FunctionRecordRead: functionFields[field.ID], PermissionPolicy: policyFields[field.ID],
			})
		}
	}
	return result, nil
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
