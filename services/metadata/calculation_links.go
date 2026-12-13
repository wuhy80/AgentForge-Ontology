package metadata

import (
	"context"
	"database/sql"
	"errors"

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
		neighbor := root
		if end != root.ID {
			var raw sql.NullString
			err := tx.QueryRowContext(ctx, "SELECT current_json FROM af_meta_definitions WHERE tenant_id=? AND id=? AND status='active'", root.TenantID, end).Scan(&raw)
			if err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return problem(422, "invalid_calculation_link", "汇总对端模型必须属于同租户且已生效")
				}
				return err
			}
			neighbor, err = parseDefinition(raw)
			if err != nil {
				return err
			}
		}
		if r.Where != nil {
			var err error
			neighbor, err = resolveEnumReferences(ctx, tx, neighbor)
			if err != nil {
				return err
			}
		}
		if err := validateCalculationLinkFields(neighbor.Schema, r); err != nil {
			return err
		}
	}
	return nil
}

func validateCalculationLinkFields(schema *c.Schema, relation *c.CalculationRelation) error {
	if schema == nil || schema.Mode != "schema_2_db" || schema.StorageLayout != "single" || schema.StorageBinding != nil {
		return problem(422, "invalid_calculation_link", "汇总对端仅支持平台托管单表模型")
	}
	if relation.FieldID != "" {
		ok := false
		for _, target := range schema.Properties {
			if target.ID == relation.FieldID && !target.Deprecated && target.Calculation == nil && (target.DataType == "int64" || target.DataType == "decimal") {
				ok = true
				break
			}
		}
		if !ok {
			return problem(422, "invalid_calculation_field", "数值汇总须绑定对端未退役的普通数值字段")
		}
	}
	if _, err := c.CalculationConditionFields(schema, relation.Where, true); err != nil {
		return problem(422, "invalid_calculation_condition", "汇总条件须引用对端未退役的普通字段，且固定值符合字段类型和枚举")
	}
	return nil
}
