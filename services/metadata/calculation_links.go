package metadata

import (
	"context"
	"database/sql"
	"errors"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func validateCalculationLinks(ctx context.Context, tx *metadataTx, root c.Definition, refs map[string]c.Definition) error {
	models := map[string]c.Definition{root.ID: root}
	load := func(id string) (c.Definition, error) {
		if model, found := models[id]; found {
			return model, nil
		}
		var raw sql.NullString
		err := tx.QueryRowContext(ctx, "SELECT current_json FROM af_meta_definitions WHERE tenant_id=? AND id=? AND status='active'", root.TenantID, id).Scan(&raw)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return c.Definition{}, problem(422, "invalid_calculation_link", "汇总对端模型必须属于同租户且已生效")
			}
			return c.Definition{}, err
		}
		model, err := parseDefinition(raw)
		if err == nil {
			models[id] = model
		}
		return model, err
	}
	for _, f := range root.Schema.Properties {
		if f.Calculation == nil || f.Calculation.Expression.Relation == nil {
			continue
		}
		r := f.Calculation.Expression.Relation
		if err := r.ValidatePath(); err != nil {
			return problem(422, "invalid_calculation_link", err.Error())
		}
		startID := root.ID
		steps := r.Steps()
		for index, step := range steps {
			definition := refs[step.LinkID]
			link := definition.Link
			if definition.TenantID != root.TenantID || link == nil || link.ContextSchemaID != "" || link.StorageBinding == nil || link.StorageBinding.Mode != "managed" {
				return problem(422, "invalid_calculation_link", "汇总每步须使用同租户的生效托管关系")
			}
			start, end := link.SourceSchemaID, link.TargetSchemaID
			if step.Direction == "in" {
				start, end = end, start
			}
			if start != startID || end != step.NeighborSchemaID {
				return problem(422, "invalid_calculation_link", "汇总路径不连续或方向、对端不符")
			}
			neighbor, err := load(end)
			if err != nil {
				return err
			}
			if step.Where != nil {
				neighbor, err = resolveEnumReferences(ctx, tx, neighbor)
				if err != nil {
					return err
				}
			}
			input := &c.CalculationRelation{Where: step.Where}
			if index == len(steps)-1 {
				input.FieldID = r.FieldID
			}
			if err := validateCalculationLinkFields(neighbor.Schema, input); err != nil {
				return err
			}
			startID = end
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
