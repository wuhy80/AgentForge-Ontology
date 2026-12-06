package metadata

import (
	"context"
	"database/sql"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func actionFieldRetirement(ctx context.Context, db *sql.DB, tx *sql.Tx, current sql.NullString, next c.Definition) ([]string, error) {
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
	if tx == nil {
		tx, err = db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
	}
	definitions, err := readImpactSnapshot(ctx, tx, next.TenantID)
	if err != nil {
		return nil, err
	}
	return actionRetirementReferences(next, retiring, definitions), nil
}

func actionRetirementReferences(next c.Definition, retiring map[string]bool, definitions []impactDefinition) []string {
	referenced := make(map[string]bool)
	for _, entry := range definitions {
		action := entry.d.Action
		if action == nil || action.RecordRead == nil || action.RecordRead.SchemaID != next.ID {
			continue
		}
		for _, id := range action.RecordRead.FieldIDs {
			if retiring[id] {
				referenced[id] = true
			}
		}
	}
	var result []string
	for _, field := range next.Schema.Properties {
		if referenced[field.ID] {
			result = append(result, field.ID)
		}
	}
	return result
}
