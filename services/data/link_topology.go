package data

import (
	"context"
	"database/sql"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

const maxTopologyEdges = 4096

type topologyEdge struct{ source, target string }

// Both write paths hold the endpoint and Link gates. A composition needs
// the tenant-wide claim before inserting the edge in the same transaction.
func (claims *compositionClaims) preparePlatformEdge(ctx context.Context, tx *sql.Tx, p c.Principal, plan *linkPlan, edge c.LinkInstance) error {
	d := plan.definition
	if d.Link.Composition {
		return claims.claim(ctx, tx, d, edge, plan.postgres)
	}
	proposed := &topologyEdge{edge.SourceID, edge.TargetID}
	if err := checkPlatformTopology(ctx, tx, d, edge.ContextID, proposed, true, plan.postgres); err != nil {
		return err
	}
	return checkPlatformTemporalEdge(ctx, tx, p, d.Link, edge, plan.postgres)
}

func checkLinkTopology(ctx context.Context, db compositionReader, d c.Definition, proposed *topologyEdge, locking bool) error {
	return checkContextTopology(ctx, db, d, "", proposed, locking)
}

func checkContextTopology(ctx context.Context, db compositionReader, d c.Definition, contextID string, proposed *topologyEdge, locking bool) error {
	return checkPlatformTopology(ctx, db, d, contextID, proposed, locking, false)
}

// Writers hold the Link gate. The locking read observes committed edges even
// if the enclosing transaction already established an older read snapshot.
func checkPlatformTopology(ctx context.Context, db compositionReader, d c.Definition, contextID string, proposed *topologyEdge, locking, postgres bool) error {
	if d.Link.Composition {
		return verifyPlatformComposition(ctx, db, d, locking, postgres)
	}
	if d.Link.Topology == "" {
		return nil
	}
	columns := "source_id,target_id"
	where := "tenant_id=?"
	args := []any{d.TenantID}
	if d.Link.ContextSchemaID != "" {
		if contextID != "" {
			where += " AND context_id=?"
			args = append(args, contextID)
		} else {
			if proposed != nil {
				return problem(422, "invalid_link_context", "写入需要上下文实例")
			}
			// During publication the same business node in two contexts
			// represents two independent topology nodes. UUIDs are fixed width.
			columns = "CONCAT(context_id,source_id),CONCAT(context_id,target_id)"
		}
	}
	statement := "SELECT " + columns + " FROM " + quote(linkTableName(d.ID)) + " WHERE " + where + " LIMIT ?"
	if locking {
		statement += " FOR SHARE"
	}
	rows, err := db.QueryContext(ctx, managedSQL(statement, postgres), append(args, maxTopologyEdges+1)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	edges := make([]topologyEdge, 0)
	for rows.Next() {
		var edge topologyEdge
		if err := rows.Scan(&edge.source, &edge.target); err != nil {
			return err
		}
		edges = append(edges, edge)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if proposed != nil {
		edges = append(edges, *proposed)
	}
	return validateTopologyEdges(edges, d.Link.Topology == "tree")
}

func validateTopologyEdges(edges []topologyEdge, singleParent bool) error {
	if len(edges) > maxTopologyEdges {
		return problem(422, "link_topology_budget", "关系拓扑超过存量校验预算")
	}
	children := make(map[string][]string)
	parents := make(map[string]int)
	for _, edge := range edges {
		children[edge.source] = append(children[edge.source], edge.target)
		if _, exists := parents[edge.source]; !exists {
			parents[edge.source] = 0
		}
		parents[edge.target]++
		if singleParent && parents[edge.target] > 1 {
			return problem(409, "link_topology_conflict", "关系操作不符合当前拓扑约束")
		}
	}
	roots := make([]string, 0)
	for id, count := range parents {
		if count == 0 {
			roots = append(roots, id)
		}
	}
	visited := 0
	for len(roots) != 0 {
		id := roots[len(roots)-1]
		roots = roots[:len(roots)-1]
		visited++
		for _, child := range children[id] {
			parents[child]--
			if parents[child] == 0 {
				roots = append(roots, child)
			}
		}
	}
	if visited != len(parents) {
		return problem(409, "link_topology_conflict", "关系操作不符合当前拓扑约束")
	}
	return nil
}
