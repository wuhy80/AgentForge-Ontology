package metadata

import (
	"context"
	"database/sql"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func validateCalculationLinks(ctx context.Context, tx *sql.Tx, root c.Definition, refs map[string]c.Definition) error {
	for _, f := range root.Schema.Properties {
		if f.Calculation == nil || f.Calculation.Expression.Relation == nil {
			continue
		}
		r := f.Calculation.Expression.Relation
		link := refs[r.LinkID].Link
		if link == nil || link.ContextSchemaID != "" || link.StorageBinding == nil || link.StorageBinding.Mode != "managed" {
			return problem(422, "invalid_calculation_link", "汇总须使用同租户的生效托管关系")
		}
		start, end := link.SourceSchemaID, link.TargetSchemaID
		if r.Direction == "in" {
			start, end = end, start
		}
		if start != root.ID || end != r.NeighborSchemaID {
			return problem(422, "invalid_calculation_link", "模型与汇总关系的方向或对端不符")
		}
		if r.FieldID == "" {
			continue
		}
		neighbor := root
		if end != root.ID {
			var raw sql.NullString
			err := tx.QueryRowContext(ctx, "SELECT current_json FROM af_meta_definitions WHERE tenant_id=? AND id=? AND status='active'", root.TenantID, end).Scan(&raw)
			if err != nil {
				return err
			}
			neighbor, err = parseDefinition(raw)
			if err != nil {
				return err
			}
		}
		ok := false
		if neighbor.Schema != nil {
			for _, target := range neighbor.Schema.Properties {
				if target.ID == r.FieldID && !target.Deprecated && target.Calculation == nil && (target.DataType == "int64" || target.DataType == "decimal") {
					ok = true
					break
				}
			}
		}
		if !ok {
			return problem(422, "invalid_calculation_field", "求和须绑定对端未退役的普通数值字段")
		}
	}
	return nil
}
