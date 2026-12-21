package metadata

import (
	"context"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

const (
	compositionOrphansCode    = "composition_orphans"
	compositionOrphansMessage = "已有部件缺少组合归属，请先为所有部件建立归属"
)

func validateCascadeDeleteChange(current, candidate *c.Link) error {
	if current != nil && candidate != nil && current.CascadeDeleteParts != candidate.CascadeDeleteParts {
		return problem(422, "migration_required", "显式级联删除部件只能在新建托管组合关系时设置，已生效后不能开启或关闭")
	}
	return nil
}

func validateOwnerRoots(parts map[string][]string, required map[string]bool) error {
	if !c.CompositionRootsReachable(parts, required) {
		return problem(422, "composition_without_root", "强制归属的部件模型必须能从无需整体的模型经组合关系到达")
	}
	return nil
}

// Under the tenant publication guard, replace the current declaration by its
// candidate (or remove it on disable). Never infer roots from a user's catalog.
func checkCompositionRoots(ctx context.Context, tx *metadataTx, d c.Definition, active bool) error {
	l := d.Link
	if l == nil || !l.Composition || active && !l.RequiredOwner {
		// Adding an optional path cannot remove a root.
		return nil
	}
	parts := make(map[string][]string)
	required := make(map[string]bool)
	// Match the Data composition definition budget, including the candidate.
	const maxRules = 4096
	count := 0
	add := func(source, target string, mandatory bool) {
		count++
		parts[source] = append(parts[source], target)
		if mandatory {
			required[target] = true
		}
	}
	if active {
		add(l.SourceSchemaID, l.TargetSchemaID, l.RequiredOwner)
	}
	rows, err := tx.QueryContext(ctx, tx.pick(`SELECT
 JSON_UNQUOTE(JSON_EXTRACT(current_json,'$.link.sourceSchemaId')),
 JSON_UNQUOTE(JSON_EXTRACT(current_json,'$.link.targetSchemaId')),
 COALESCE(JSON_UNQUOTE(JSON_EXTRACT(current_json,'$.link.requiredOwner'))='true',0)
 FROM af_meta_definitions
 WHERE tenant_id=? AND id<>? AND kind='link' AND status='active'
 AND JSON_UNQUOTE(JSON_EXTRACT(current_json,'$.link.composition'))='true'
 AND JSON_UNQUOTE(JSON_EXTRACT(current_json,'$.link.storageBinding.mode'))='managed'
 LIMIT ?`, `SELECT current_json::jsonb #>> '{link,sourceSchemaId}',
 current_json::jsonb #>> '{link,targetSchemaId}',
 COALESCE(current_json::jsonb #>> '{link,requiredOwner}'='true',false)
 FROM af_meta_definitions
 WHERE tenant_id=? AND id<>? AND kind='link' AND status='active'
 AND current_json::jsonb #>> '{link,composition}'='true'
 AND current_json::jsonb #>> '{link,storageBinding,mode}'='managed'
 LIMIT ?`), d.TenantID, d.ID, maxRules-count+1)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if count >= maxRules {
			return problem(422, "link_topology_budget", "组合关系定义超出归属校验预算")
		}
		var source, target string
		var mandatory bool
		if err := rows.Scan(&source, &target, &mandatory); err != nil {
			return err
		}
		add(source, target, mandatory)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return validateOwnerRoots(parts, required)
}
