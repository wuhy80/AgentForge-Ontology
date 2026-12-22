package data

import (
	"context"
	"database/sql"
	"encoding/json"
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
func cascadeTree(ctx context.Context, db compositionReader, tenant string, root c.CascadeDeleteNode, batch, postgres bool) ([]c.CascadeDeleteNode, error) {
	limit := c.MaxCascadeAtomicObjects
	if batch {
		limit = c.MaxCascadeBatchTreeObjects
	}
	const query = `SELECT whole_schema,whole_id,part_schema,part_id,link_id,edge_id
 FROM af_data_composition_owners WHERE tenant_id=? ORDER BY part_schema,part_id LIMIT ?`
	rows, err := db.QueryContext(ctx, managedSQL(query, postgres), tenant, maxTopologyEdges+1)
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

// A dropped FK is invisible in pg_constraint. Derive the expected endpoints
// from all relevant tenant gates, including Links outside the deletion tree.
// If a gate cannot be decoded, its references cannot be ruled out even if
// the corresponding physical constraints are also missing.
func postgresCascadeKeys(ctx context.Context, tx *sql.Tx, tenant string, models []string) (map[cascadeFK]string, error) {
	const query = `WITH gates AS (
		SELECT definition_id, digest, CASE WHEN definition IS JSON OBJECT THEN definition::json END AS d
		FROM public.af_data_gates WHERE tenant_id=$1
	)
	SELECT definition_id,digest,d FROM gates
	WHERE d IS NULL OR d ->> 'kind' IS NULL
	   OR (d ->> 'kind'='link' AND (d #>> '{link,sourceSchemaId}' IS NULL OR d #>> '{link,targetSchemaId}' IS NULL))
	   OR ARRAY[d #>> '{link,sourceSchemaId}', d #>> '{link,targetSchemaId}', d #>> '{link,contextSchemaId}'] && $2::text[]
	LIMIT $3`
	rows, err := tx.QueryContext(ctx, query, tenant, models, maxTopologyEdges+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	targets := make(map[string]bool, len(models))
	for _, model := range models {
		targets[tableName(model)] = true
	}
	keys := map[cascadeFK]string{}
	for rows.Next() {
		var id, storedDigest string
		var raw []byte
		var d c.Definition
		if err := rows.Scan(&id, &storedDigest, &raw); err != nil {
			return nil, err
		}
		if json.Unmarshal(raw, &d) != nil || d.ID != id || d.TenantID != tenant || d.Kind != c.KindLink || digest(d) != storedDigest {
			return nil, cascadeBlocked()
		}
		spec, err := postgresManagedTable(d)
		if err != nil {
			return nil, cascadeBlocked()
		}
		for _, fk := range spec.foreignKeys {
			if targets[fk.target] {
				keys[cascadeFK{spec.name, fk.column}] = fk.target
			}
		}
		if len(keys) > maxTopologyEdges {
			return nil, cascadeBudget()
		}
	}
	return keys, rows.Err()
}

// Filter only on the referenced table. Keep malformed and cross-schema FKs
// visible so that even an empty, unknown referencing table blocks deletion.
// Managed Link rows can be deleted too, but may never be FK targets.
const postgresCascadeInbound = `SELECT COALESCE(
		ns.nspname='public' AND src.relkind='r' AND src.relpersistence='p'
		AND dst.relkind='r' AND dst.relpersistence='p' AND NOT dst.relispartition
		AND NOT src.relispartition AND NOT src.relrowsecurity AND NOT src.relforcerowsecurity
		AND NOT EXISTS (SELECT FROM pg_catalog.pg_inherits WHERE inhrelid=src.oid OR inhparent=src.oid)
		AND NOT EXISTS (SELECT FROM pg_catalog.pg_rewrite WHERE ev_class=src.oid)
		AND NOT EXISTS (SELECT FROM pg_catalog.pg_trigger WHERE tgrelid=src.oid AND (NOT tgisinternal OR tgenabled<>'O'))
		AND NOT EXISTS (SELECT FROM pg_catalog.pg_constraint WHERE confrelid=src.oid AND contype='f')
		AND f.convalidated AND NOT f.condeferrable AND NOT f.condeferred
		AND f.confmatchtype='s' AND f.confdeltype='r' AND f.confupdtype='r'
		AND NOT EXISTS (SELECT FROM pg_catalog.pg_trigger WHERE tgconstraint=f.oid AND tgenabled<>'O')
		AND cardinality(f.conkey)=2 AND cardinality(f.confkey)=2
		AND local_tenant.attname='tenant_id' AND remote_tenant.attname='tenant_id' AND remote_id.attname='id'
		AND local_tenant.attnotnull AND endpoint.attnotnull AND remote_tenant.attnotnull AND remote_id.attnotnull
		AND f.conname::text=src.relname::text || '_' || endpoint.attname::text || '_fk', false),
		src.relname, COALESCE(endpoint.attname,'')
	FROM pg_catalog.pg_constraint f
	JOIN pg_catalog.pg_class dst ON dst.oid=f.confrelid
	JOIN pg_catalog.pg_namespace nd ON nd.oid=dst.relnamespace
	JOIN pg_catalog.pg_class src ON src.oid=f.conrelid
	JOIN pg_catalog.pg_namespace ns ON ns.oid=src.relnamespace
	LEFT JOIN pg_catalog.pg_attribute local_tenant ON local_tenant.attrelid=f.conrelid AND local_tenant.attnum=f.conkey[1]
	LEFT JOIN pg_catalog.pg_attribute endpoint ON endpoint.attrelid=f.conrelid AND endpoint.attnum=f.conkey[2]
	LEFT JOIN pg_catalog.pg_attribute remote_tenant ON remote_tenant.attrelid=f.confrelid AND remote_tenant.attnum=f.confkey[1]
	LEFT JOIN pg_catalog.pg_attribute remote_id ON remote_id.attrelid=f.confrelid AND remote_id.attnum=f.confkey[2]
	WHERE f.contype='f' AND nd.nspname='public' AND dst.relname=$1 LIMIT $2`

func cascadeReferences(ctx context.Context, tx *sql.Tx, tenant string, nodes []c.CascadeDeleteNode, postgres bool) error {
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
	query := `SELECT table_schema=DATABASE(),table_name,column_name FROM information_schema.key_column_usage
 WHERE referenced_table_schema=DATABASE() AND referenced_table_name=? AND referenced_column_name='id' LIMIT ?`
	var declared map[cascadeFK]string
	if postgres {
		var err error
		declared, err = postgresCascadeKeys(ctx, tx, tenant, tables)
		if err != nil {
			return err
		}
		query = postgresCascadeInbound
	}
	remaining := maxTopologyEdges
	for _, model := range tables {
		target := tableName(model)
		rows, err := tx.QueryContext(ctx, query, target, remaining+1)
		if err != nil {
			return err
		}
		var refs []cascadeFK
		for rows.Next() {
			var valid bool
			var ref cascadeFK
			if err = rows.Scan(&valid, &ref.table, &ref.column); err != nil {
				rows.Close()
				return err
			}
			if !valid || !cascadeTablePattern.MatchString(ref.table) ||
				(ref.column != "source_id" && ref.column != "target_id" && ref.column != "context_id") ||
				postgres && declared[ref] != target {
				rows.Close()
				return cascadeBlocked()
			}
			delete(declared, ref)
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
			if err = checkCascadeReferences(ctx, tx, tenant, ref, models[model], expected[ref], postgres); err != nil {
				return err
			}
		}
	}
	if len(declared) != 0 {
		return cascadeBlocked()
	}
	for _, unseen := range expected {
		if len(unseen) != 0 {
			return cascadeBlocked()
		}
	}
	return nil
}

func checkCascadeReferences(ctx context.Context, tx *sql.Tx, tenant string, ref cascadeFK, ids []string, unseen map[string]bool, postgres bool) error {
	args := []any{tenant}
	for _, id := range ids {
		args = append(args, id)
	}
	table := quote(ref.table)
	if postgres {
		table = "ONLY public." + table
	}
	q := "SELECT id FROM " + table + " WHERE tenant_id=? AND " + quote(ref.column) + " IN (?" + strings.Repeat(",?", len(ids)-1) + ") LIMIT ?"
	rows, err := tx.QueryContext(ctx, managedSQL(q, postgres), append(args, len(unseen)+1)...)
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
func cascadeComputation(ctx context.Context, tx *sql.Tx, tenant string, d c.Definition, id string, postgres bool) error {
	var busy bool
	const query = `SELECT EXISTS(SELECT 1 FROM af_data_lifecycle_computations q
 JOIN af_data_outbox o ON o.id=q.id WHERE o.tenant_id=? AND o.schema_id=? AND o.entity_id=?
 AND q.status NOT IN ('succeeded','failed','timed_out','canceled','interrupted'))`
	if err := tx.QueryRowContext(ctx, managedSQL(query, postgres), tenant, d.ID, id).Scan(&busy); err != nil {
		return err
	}
	if busy {
		return cascadeBlocked()
	}
	if life := d.Schema.Lifecycle; life != nil {
		if postgres {
			return cascadeBlocked()
		}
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
