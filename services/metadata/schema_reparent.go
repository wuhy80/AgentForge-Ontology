package metadata

import (
	"context"
	"database/sql"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func checkReparentTargetFamilyBudget(ctx context.Context, tx *sql.Tx, tenant string, target c.Definition, moving []definitionRow) error {
	top := target.ID
	if len(target.Schema.AncestorIDs) > 0 {
		top = target.Schema.AncestorIDs[0]
	}
	rows, err := tx.QueryContext(ctx, `SELECT id FROM af_meta_definitions WHERE tenant_id=? AND kind='schema' AND status<>'deleted' AND
 (id=? OR JSON_CONTAINS(current_json,JSON_QUOTE(?),'$.schema.ancestorIds') OR JSON_CONTAINS(draft_json,JSON_QUOTE(?),'$.schema.ancestorIds')) LIMIT ?`, tenant, top, top, top, c.MaxSchemaFamily+1)
	if err != nil {
		return err
	}
	ids := map[string]bool{}
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			break
		}
		ids[id] = true
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		return err
	}
	for _, item := range moving {
		ids[item.d.ID] = true
	}
	if len(ids) > c.MaxSchemaFamily {
		return problem(422, "schema_family_budget", "换父后的完整类型族超过32个模型（含草稿）")
	}
	return nil
}
