package data

import (
	"context"
	"encoding/json"
	"errors"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

// Discovery describes conditional create fields; submitted endpoint IDs are
// checked again with row permissions under the source transaction.
func (h *handler) mappedCreateProtectedWriteFields(ctx context.Context, p c.Principal, current c.CurrentDefinition) (map[string]bool, error) {
	return h.mappedRelationFields(ctx, p, current, false)
}
func (h *handler) mappedRelationFields(ctx context.Context, p c.Principal, current c.CurrentDefinition, patch bool) (map[string]bool, error) {
	protected, err := h.mappedProtectedWriteFields(ctx, current)
	if err != nil || len(protected) == 0 {
		return protected, err
	}
	if sqliteBinding(current.Definition.Schema) {
		s, ok := h.sqliteMappingSource(p.TenantID, current.Definition.Schema.StorageBinding.DataSourceID)
		if !ok || !s.AllowLinkWrites {
			return protected, nil
		}
	} else {
		if patch || h.platformPostgres() {
			return protected, nil
		}
		source, _, err := h.loadSource(ctx, p.TenantID, current.Definition.Schema.StorageBinding.DataSourceID)
		if err != nil || source.TenantIsolation == "column" || source.Driver != "mysql" {
			return protected, err
		}
	}
	links, err := h.mappedWriteLinks(ctx, p.TenantID, current.Definition.ID)
	if err != nil {
		return nil, err
	}
	denied := map[string]bool{}
	for _, definition := range links {
		link := definition.Link
		b := link.StorageBinding
		owner, target := link.SourceSchemaID, link.TargetSchemaID
		if b.ForeignKeySide == "target" {
			owner, target = target, owner
		}
		if b.Mode != "foreign_key" || owner != current.Definition.ID {
			continue
		}
		_, err := h.authorizeLink(ctx, p, "link.create", definition.ID)
		if patch && err == nil {
			_, err = h.authorizeLink(ctx, p, "link.delete", definition.ID)
		}
		if err == nil {
			_, err = h.authorize(ctx, p, "instance.read", owner)
		}
		if err == nil {
			_, err = h.authorize(ctx, p, "instance.read", target)
		}
		if err != nil {
			var api *apiError
			if !errors.As(err, &api) || api.status != 403 {
				return nil, err
			}
			denied[b.ForeignKeyColumn] = true
		}
	}
	for _, property := range current.Definition.Schema.Properties {
		if protected[property.ID] && !denied[property.Mapping.Column] {
			delete(protected, property.ID)
		}
	}
	return protected, nil
}

// Discovery is advisory. Changes recheck relations under the platform gate.
func (h *handler) mappedWriteLinks(ctx context.Context, tenant, schema string) ([]c.Definition, error) {
	return h.readMappedWriteLinks(ctx, h.cfg.Engine.DB(), tenant, schema)
}

// Discovery uses the pool. Recheck destructive changes on the platform
// transaction holding the Schema gate, including Links still being published.
func (h *handler) readMappedWriteLinks(ctx context.Context, reader compositionReader, tenant, schema string) ([]c.Definition, error) {
	postgres := h.platformPostgres()
	query := `SELECT definition FROM af_data_gates WHERE tenant_id=?
		AND JSON_UNQUOTE(JSON_EXTRACT(definition,'$.kind'))='link'
		AND (JSON_UNQUOTE(JSON_EXTRACT(definition,'$.link.sourceSchemaId'))=?
			OR JSON_UNQUOTE(JSON_EXTRACT(definition,'$.link.targetSchemaId'))=?) LIMIT 257`
	args := []any{tenant, schema, schema}
	if postgres {
		// Gate definitions are TEXT. An unreadable gate cannot establish
		// that the endpoint is safe to delete.
		query = `WITH gates AS (
			SELECT definition, CASE WHEN definition IS JSON OBJECT THEN definition::json END AS d
			FROM af_data_gates WHERE tenant_id=?
		)
		SELECT definition FROM gates WHERE d IS NULL OR
			(d ->> 'kind'='link' AND ? IN (d #>> '{link,sourceSchemaId}',
				d #>> '{link,targetSchemaId}', d #>> '{link,contextSchemaId}'))
		LIMIT 257`
		args = []any{tenant, schema}
	}
	rows, err := reader.QueryContext(ctx, h.platformBind(query), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []c.Definition{}
	for rows.Next() {
		if len(result) >= 256 {
			return nil, problem(422, "mapped_relation_budget", "关联约束数量超过来源写入预算")
		}
		var raw string
		var d c.Definition
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		if json.Unmarshal([]byte(raw), &d) != nil || d.Link == nil || postgres && d.Link.StorageBinding == nil {
			return nil, problem(503, "mapping_unavailable", "无法核对来源关系约束")
		}
		if d.Link.StorageBinding != nil {
			result = append(result, d)
		}
	}
	return result, rows.Err()
}

func (h *handler) mappedDeleteReadiness(ctx context.Context, current c.CurrentDefinition) (bool, error) {
	links, err := h.mappedWriteLinks(ctx, current.Definition.TenantID, current.Definition.ID)
	if err == nil && sqliteBinding(current.Definition.Schema) {
		source, ok := h.sqliteMappingSource(current.Definition.TenantID, current.Definition.Schema.StorageBinding.DataSourceID)
		if ok && source.AllowLinkWrites {
			return true, nil
		}
	}
	return err == nil && len(links) == 0, err
}

func (h *handler) mappedProtectedWriteFields(ctx context.Context, current c.CurrentDefinition) (map[string]bool, error) {
	return h.readMappedProtectedWriteFields(ctx, h.cfg.Engine.DB(), current)
}

func (h *handler) readMappedProtectedWriteFields(ctx context.Context, reader compositionReader, current c.CurrentDefinition) (map[string]bool, error) {
	links, err := h.readMappedWriteLinks(ctx, reader, current.Definition.TenantID, current.Definition.ID)
	if err != nil {
		return nil, err
	}
	protected := map[string]bool{}
	if len(links) == 0 {
		return protected, nil
	}
	columns := map[string]bool{}
	for _, definition := range links {
		link := definition.Link
		b := link.StorageBinding
		owner := link.SourceSchemaID
		if b.ForeignKeySide == "target" {
			owner = link.TargetSchemaID
		}
		if b.Mode == "foreign_key" && owner == current.Definition.ID {
			columns[b.ForeignKeyColumn] = true
		}
	}
	for _, property := range current.Definition.Schema.Properties {
		if property.Mapping != nil && columns[property.Mapping.Column] {
			protected[property.ID] = true
		}
	}
	return protected, nil
}

func (s *mappedMutationStore) checkDeleteRelations(ctx context.Context, item c.Instance) error {
	links, err := s.h.readMappedWriteLinks(ctx, s.platformTx, s.p.TenantID, s.current.Definition.ID)
	if err != nil {
		return err
	}
	if s.table.source.Driver == "sqlite" && s.table.source.SQLiteLinkWrites {
		for _, link := range links {
			if err := s.restrictSQLiteDelete(ctx, link, item); err != nil {
				return err
			}
		}
		return nil
	}
	if len(links) != 0 {
		return problem(422, "mapped_relation_mutation_unsupported", "来源关系的原子变更尚未认证，暂不允许删除关系端点")
	}
	return nil
}

func (s *mappedMutationStore) checkInsertRelations(ctx context.Context, item c.Instance) error {
	if !s.h.platformPostgres() || s.table.source.Driver == "sqlite" {
		return s.checkCreateRelations(ctx, item)
	}
	// Other PostgreSQL platform mappings cannot create Link facts.
	protected, err := s.h.readMappedProtectedWriteFields(ctx, s.platformTx, s.current)
	if err != nil {
		return err
	}
	for id := range protected {
		if string(item.Values[id]) != "null" {
			return mappedWriteUnsupported("mapped_relation_mutation_unsupported")
		}
	}
	return nil
}

func (s *mappedMutationStore) checkRelationChanges(ctx context.Context, old, next c.Instance, changed []string) error {
	if s.table.source.Driver == "sqlite" && s.table.source.SQLiteLinkWrites {
		return s.changeSQLiteRelations(ctx, old, next, changed)
	}
	protected, err := s.h.readMappedProtectedWriteFields(ctx, s.platformTx, s.current)
	if err != nil || len(protected) == 0 {
		return err
	}
	for _, id := range changed {
		p, ok := findProperty(s.current.Definition.Schema, id)
		if ok && protected[p.ID] {
			return problem(422, "mapped_relation_mutation_unsupported", "来源外键关系须经已认证的关系事务修改")
		}
	}
	return nil
}
