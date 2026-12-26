package data

import (
	"context"
	"database/sql"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

type compositionReader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func ownershipDrift() error {
	return problem(409, "composition_drift", "组合关系与归属登记不一致，请先核对存储")
}

func lockComposition(ctx context.Context, tx *sql.Tx, tenant string) error {
	return lockPlatformComposition(ctx, tx, tenant, false)
}

// Endpoint and Link gates are already held. Serialize even disjoint Link
// writes: each can be the last edge that closes a cycle through other models.
func lockPlatformComposition(ctx context.Context, tx *sql.Tx, tenant string, postgres bool) error {
	const insert = "INSERT INTO af_data_composition_locks (tenant_id) VALUES (?)"
	if !postgres {
		_, err := execWrite(ctx, tx, insert+" ON DUPLICATE KEY UPDATE tenant_id=tenant_id", tenant)
		return err
	}
	// DO NOTHING leaves an existing row unlocked. Lock it in a separate
	// READ COMMITTED statement before taking the snapshot of all owners.
	if _, err := tx.ExecContext(ctx, managedSQL(insert+" ON CONFLICT (tenant_id) DO NOTHING", postgres), tenant); err != nil {
		return err
	}
	const lock = "SELECT tenant_id FROM af_data_composition_locks WHERE tenant_id=? FOR UPDATE"
	var id string
	return tx.QueryRowContext(ctx, managedSQL(lock, postgres), tenant).Scan(&id)
}

func compositionEdge(link *c.Link, source, target string) topologyEdge {
	return topologyEdge{source: link.SourceSchemaID + "/" + source, target: link.TargetSchemaID + "/" + target}
}

func readOwners(ctx context.Context, db compositionReader, d c.Definition, locking, postgres bool) ([]topologyEdge, map[string]topologyEdge, error) {
	query := `SELECT link_id,edge_id,whole_schema,whole_id,part_schema,part_id
 FROM af_data_composition_owners WHERE tenant_id=? LIMIT ?`
	if locking {
		query += " FOR SHARE"
	}
	rows, err := db.QueryContext(ctx, managedSQL(query, postgres), d.TenantID, maxTopologyEdges+1)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var edges []topologyEdge
	local := map[string]topologyEdge{}
	for rows.Next() {
		var linkID, id, wholeSchema, whole, partSchema, part string
		if err = rows.Scan(&linkID, &id, &wholeSchema, &whole, &partSchema, &part); err != nil {
			return nil, nil, err
		}
		edge := topologyEdge{source: wholeSchema + "/" + whole, target: partSchema + "/" + part}
		edges = append(edges, edge)
		if linkID == d.ID {
			local[id] = edge
		}
	}
	return edges, local, rows.Err()
}

func verifyComposition(ctx context.Context, db compositionReader, d c.Definition, locking bool) error {
	return verifyPlatformComposition(ctx, db, d, locking, false)
}

func verifyPlatformComposition(ctx context.Context, db compositionReader, d c.Definition, locking, postgres bool) error {
	edges, local, err := readOwners(ctx, db, d, locking, postgres)
	if err != nil {
		return err
	}
	if err = validateTopologyEdges(edges, true); err != nil {
		return err
	}
	query := "SELECT id,source_id,target_id FROM " + quote(linkTableName(d.ID)) + " WHERE tenant_id=? LIMIT ?"
	if locking {
		query += " FOR SHARE"
	}
	rows, err := db.QueryContext(ctx, managedSQL(query, postgres), d.TenantID, maxTopologyEdges+1)
	if err != nil {
		return err
	}
	defer rows.Close()
	drift := false
	for rows.Next() {
		var id, source, target string
		if err = rows.Scan(&id, &source, &target); err != nil {
			return err
		}
		if local[id] != compositionEdge(d.Link, source, target) {
			drift = true
		}
		delete(local, id)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	if drift || len(local) != 0 {
		return ownershipDrift()
	}
	return nil
}

// A single applyTransactionLinks pass only adds owners. Load the graph after
// any deletes, under the tenant lock, then validate every proposed prefix.
// Discard the graph with the attempt, including on savepoint rollback.
type compositionClaims struct {
	tenant string
	edges  []topologyEdge
}

func (claims *compositionClaims) claim(ctx context.Context, tx *sql.Tx, d c.Definition, edge c.LinkInstance, postgres bool) error {
	if claims.edges == nil {
		if err := lockPlatformComposition(ctx, tx, d.TenantID, postgres); err != nil {
			return err
		}
		edges, _, err := readOwners(ctx, tx, d, true, postgres)
		if err != nil {
			return err
		}
		claims.tenant, claims.edges = d.TenantID, edges
	} else if claims.tenant != d.TenantID {
		return ownershipDrift()
	}
	next := append(claims.edges, compositionEdge(d.Link, edge.SourceID, edge.TargetID))
	if err := validateTopologyEdges(next, true); err != nil {
		return err
	}
	const insert = `INSERT INTO af_data_composition_owners
 (tenant_id,part_schema,part_id,whole_schema,whole_id,link_id,edge_id) VALUES (?,?,?,?,?,?,?)`
	if err := writeCompositionOwner(ctx, tx, d, edge, managedSQL(insert, postgres)); err != nil {
		return err
	}
	claims.edges = next
	return nil
}

func releaseComposition(ctx context.Context, tx *sql.Tx, d c.Definition, edge c.LinkInstance, postgres bool) error {
	if !d.Link.Composition {
		return nil
	}
	if err := lockPlatformComposition(ctx, tx, d.TenantID, postgres); err != nil {
		return err
	}
	const remove = `DELETE FROM af_data_composition_owners
 WHERE tenant_id=? AND part_schema=? AND part_id=? AND whole_schema=? AND whole_id=? AND link_id=? AND edge_id=?`
	return writeCompositionOwner(ctx, tx, d, edge, managedSQL(remove, postgres))
}

func writeCompositionOwner(ctx context.Context, tx *sql.Tx, d c.Definition, edge c.LinkInstance, statement string) error {
	result, err := execWrite(ctx, tx, statement,
		d.TenantID, d.Link.TargetSchemaID, edge.TargetID, d.Link.SourceSchemaID, edge.SourceID, d.ID, edge.ID)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return ownershipDrift()
	}
	return nil
}
