package data

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"sort"
	"strings"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func cascadeBlocked() error {
	return problem(409, "cascade_blocked", "删除范围受限或仍有其他关联，请先核对组合配置、关联和阶段计算")
}
func cascadeChanged() error {
	return problem(409, "cascade_changed", "删除范围、定义或权限已变化，请重新预览")
}
func cascadeBudget() error {
	return problem(422, "cascade_budget", "级联删除超过单笔事务或关联检查预算，未删除任何记录")
}

type cascadeRef struct{ schema, id string }

// Discover through the authoritative tenant registry, never a user's filtered
// navigation pages. Re-read after locking ALL affected Schema and Link gates.
func cascadeTree(ctx context.Context, db compositionReader, tenant string, root c.CascadeDeleteNode, batch bool) ([]c.CascadeDeleteNode, error) {
	limit := c.MaxCascadeAtomicObjects
	if batch {
		limit = c.MaxCascadeBatchTreeObjects
	}
	rows, err := db.QueryContext(ctx, `SELECT whole_schema,whole_id,part_schema,part_id,link_id,edge_id
 FROM af_data_composition_owners WHERE tenant_id=? ORDER BY part_schema,part_id LIMIT ?`, tenant, maxTopologyEdges+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	children := map[cascadeRef][]c.CascadeDeleteNode{}
	count := 0
	for rows.Next() {
		var n c.CascadeDeleteNode
		if err = rows.Scan(&n.ParentSchemaID, &n.ParentID, &n.SchemaID, &n.ID, &n.LinkID, &n.EdgeID); err != nil {
			return nil, err
		}
		count++
		if count > maxTopologyEdges {
			return nil, cascadeBudget()
		}
		if n.SchemaID == root.SchemaID && n.ID == root.ID {
			return nil, cascadeBlocked()
		}
		key := cascadeRef{n.ParentSchemaID, n.ParentID}
		children[key] = append(children[key], n)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	nodes := []c.CascadeDeleteNode{root}
	for i := 0; i < len(nodes); i++ {
		current := nodes[i]
		for _, child := range children[cascadeRef{current.SchemaID, current.ID}] {
			if len(nodes) >= limit {
				return nil, cascadeBudget()
			}
			child.Depth = current.Depth + 1
			nodes = append(nodes, child)
		}
	}
	if len(nodes) < 2 {
		return nil, cascadeBlocked()
	}
	return nodes, nil
}

// All managed edges have endpoint FKs. Check both directions and context
// roles, even on relations outside the caller's catalog. Unknown physical
// references fail closed. Never execute a catalog-provided identifier.
var cascadeTablePattern = regexp.MustCompile("^af_l_[a-f0-9]{32}$")

type cascadeFK struct{ table, column string }

func cascadeReferences(ctx context.Context, tx *sql.Tx, tenant string, nodes []c.CascadeDeleteNode) error {
	models := map[string][]string{}
	expected := map[cascadeFK]map[string]bool{}
	for _, n := range nodes {
		models[n.SchemaID] = append(models[n.SchemaID], n.ID)
		if n.Depth == 0 {
			continue
		}
		for _, column := range []string{"source_id", "target_id"} {
			key := cascadeFK{linkTableName(n.LinkID), column}
			if expected[key] == nil {
				expected[key] = map[string]bool{}
			}
			expected[key][n.EdgeID] = true
		}
	}
	tables := make([]string, 0, len(models))
	for model := range models {
		tables = append(tables, model)
	}
	sort.Strings(tables)
	remaining := maxTopologyEdges
	for _, model := range tables {
		rows, err := tx.QueryContext(ctx, `SELECT table_schema=DATABASE(),table_name,column_name FROM information_schema.key_column_usage
 WHERE referenced_table_schema=DATABASE() AND referenced_table_name=? AND referenced_column_name='id' LIMIT ?`, tableName(model), remaining+1)
		if err != nil {
			return err
		}
		var refs []cascadeFK
		for rows.Next() {
			var local bool
			var ref cascadeFK
			if err = rows.Scan(&local, &ref.table, &ref.column); err != nil {
				rows.Close()
				return err
			}
			if !local || !cascadeTablePattern.MatchString(ref.table) || (ref.column != "source_id" && ref.column != "target_id" && ref.column != "context_id") {
				rows.Close()
				return cascadeBlocked()
			}
			refs = append(refs, ref)
		}
		rows.Close()
		if err = rows.Err(); err != nil {
			return err
		}
		remaining -= len(refs)
		if remaining < 0 {
			return cascadeBudget()
		}
		for _, ref := range refs {
			if err = checkCascadeReferences(ctx, tx, tenant, ref, models[model], expected[ref]); err != nil {
				return err
			}
		}
	}
	for _, unseen := range expected {
		if len(unseen) != 0 {
			return cascadeBlocked()
		}
	}
	return nil
}

func checkCascadeReferences(ctx context.Context, tx *sql.Tx, tenant string, ref cascadeFK, ids []string, unseen map[string]bool) error {
	args := []any{tenant}
	for _, id := range ids {
		args = append(args, id)
	}
	q := "SELECT id FROM " + quote(ref.table) + " WHERE tenant_id=? AND " + quote(ref.column) + " IN (?" + strings.Repeat(",?", len(ids)-1) + ") LIMIT ?"
	rows, err := tx.QueryContext(ctx, q, append(args, len(unseen)+1)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var edge string
		if err = rows.Scan(&edge); err != nil {
			return err
		}
		if !unseen[edge] {
			return cascadeBlocked()
		}
		delete(unseen, edge)
	}
	return rows.Err()
}

// A cascade removes both endpoints. Do not enqueue a stage calculation
// against a record that will no longer exist, or orphan an outstanding job.
func cascadeComputation(ctx context.Context, tx *sql.Tx, tenant string, d c.Definition, id string) error {
	var busy bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM af_data_lifecycle_computations q
 JOIN af_data_outbox o ON o.id=q.id WHERE o.tenant_id=? AND o.schema_id=? AND o.entity_id=?
 AND q.status NOT IN ('succeeded','failed','timed_out','canceled','interrupted'))`, tenant, d.ID, id).Scan(&busy); err != nil {
		return err
	}
	if busy {
		return cascadeBlocked()
	}
	if life := d.Schema.Lifecycle; life != nil {
		stageID := life.InitialStageID
		var actual string
		err := tx.QueryRowContext(ctx, "SELECT stage_id FROM af_data_record_lifecycles WHERE "+lifecycleStageScope, tenant, d.ID, id).Scan(&actual)
		if err == nil {
			stageID = actual
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		for _, stage := range life.Stages {
			if stage.ID == stageID {
				if stage.ComputesOn(c.LifecycleLinkDeleted) {
					return cascadeBlocked()
				}
				return nil
			}
		}
		return cascadeBlocked()
	}
	return nil
}
