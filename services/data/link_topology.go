package data

import (
	"context"
	"database/sql"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

const maxTopologyEdges = 4096

type topologyEdge struct{ source, target string }

// Writers hold the Link gate. The locking read observes committed edges even
// if the enclosing transaction already established an older read snapshot.
func checkLinkTopology(ctx context.Context, db interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, d c.Definition, proposed *topologyEdge, locking bool) error {
	if d.Link.Topology == "" {
		return nil
	}
	statement := "SELECT source_id,target_id FROM " + quote(linkTableName(d.ID)) + " WHERE tenant_id=? LIMIT ?"
	if locking {
		statement += " FOR SHARE"
	}
	rows, err := db.QueryContext(ctx, statement, d.TenantID, maxTopologyEdges+1)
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
		if d.Link.Topology == "tree" && parents[edge.target] > 1 {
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
