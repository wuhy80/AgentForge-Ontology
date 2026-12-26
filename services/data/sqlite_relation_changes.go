package data

import (
	"context"
	"encoding/json"
	"slices"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func (s *mappedMutationStore) changeSQLiteRelations(ctx context.Context, old, next c.Instance, changed []string) error {
	links, err := s.h.readMappedWriteLinks(ctx, s.platformTx, s.p.TenantID, s.current.Definition.ID)
	if err != nil {
		return err
	}
	for _, d := range links {
		b := d.Link.StorageBinding
		owner := d.Link.SourceSchemaID
		if b.ForeignKeySide == "target" {
			owner = d.Link.TargetSchemaID
		}
		if owner != old.SchemaID {
			continue
		}
		if b.Mode != "foreign_key" || b.DataSourceID != s.table.source.ID {
			return mappedWriteUnsupported("mapped_relation_mutation_unsupported")
		}
		field := ""
		for _, p := range s.current.Definition.Schema.Properties {
			if p.Mapping.Column == b.ForeignKeyColumn {
				field = p.ID
				break
			}
		}
		if field == "" {
			return mappedWriteUnsupported("mapped_relation_field_required")
		}
		if !slices.Contains(changed, field) || string(old.Values[field]) == string(next.Values[field]) {
			continue
		}
		// Remove and add are authorized independently. Both events and the
		// eventual UPDATE share the caller's SQLite transaction.
		images := [2]c.Instance{old, next}
		for i, item := range images {
			raw := item.Values[field]
			if string(raw) == "null" {
				continue
			}
			var target string
			if json.Unmarshal(raw, &target) != nil || !validWriteID(true, target) {
				return problem(422, "invalid_link_instance", "关系目标必须使用规范整数主键")
			}
			if err := s.mutateForeignKey(ctx, d, item, target, i == 0, &images[1-i]); err != nil {
				return err
			}
		}
	}
	return nil
}

// Check both directions, including self-links. A row with an outgoing
// reference must be detached explicitly before it can be deleted.
func (s *mappedMutationStore) restrictSQLiteDelete(ctx context.Context, d c.Definition, item c.Instance) error {
	current, err := s.h.currentLink(ctx, s.p, d.ID)
	if err != nil {
		return err
	}
	if digest(*current.Definition.Link) != digest(*d.Link) {
		return problem(409, "definition_changed", "关系定义已改变")
	}
	plan, err := s.h.planLink(ctx, current.Definition)
	if err != nil {
		return err
	}
	defer plan.close()
	if err := s.h.linkGates(ctx, s.platformTx, s.p, plan, &current); err != nil {
		return err
	}
	b := d.Link.StorageBinding
	if b.Mode != "foreign_key" || b.DataSourceID != s.table.source.ID {
		return mappedWriteUnsupported("mapped_relation_mutation_unsupported")
	}
	holder, other := plan.source, plan.target
	tables := plan.sourceTables
	if b.ForeignKeySide == "target" {
		holder, other = other, holder
		tables = plan.targetTables
	}
	if len(tables) != 1 || tables[0].source.ETag != s.table.source.ETag {
		return mappedWriteUnsupported("mapped_relation_mutation_unsupported")
	}
	t := tables[0]
	if err := validateSQLiteWriteSnapshot(ctx, s.tx, t); err != nil {
		return err
	}
	if _, enabled, err := readMappedWriteState(ctx, t, holder, s.tx); err != nil {
		return err
	} else if !enabled {
		return mappedWriteUnsupported("mapped_relation_target_not_initialized")
	}
	fk := t.quoted(b.ForeignKeyColumn)
	predicates := []string{}
	if item.SchemaID == holder.Definition.ID {
		predicates = append(predicates, t.quoted(t.keyColumn)+"=? AND "+fk+" IS NOT NULL")
	}
	if item.SchemaID == other.Definition.ID {
		predicates = append(predicates, fk+"=?")
	}
	if len(predicates) == 0 {
		return mappedWriteUnsupported("mapped_relation_mutation_unsupported")
	}
	for _, where := range predicates {
		var used bool
		if err := s.tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM "+t.qualified()+" WHERE "+where+")", item.ID).Scan(&used); err != nil {
			return err
		}
		if used {
			return problem(409, "relation_conflict", "对象仍有关联，请先解除关联")
		}
	}
	return nil
}
