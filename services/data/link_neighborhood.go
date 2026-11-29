package data

import (
	"context"
	"database/sql"
	"net/http"
	"strconv"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func (h *handler) linkNeighborhood(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	result, err := h.readLinkNeighborhood(r)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, 200, result)
}

func (h *handler) readLinkNeighborhood(r *http.Request) (c.LinkNeighborhood, error) {
	out := c.LinkNeighborhood{}
	ctx := r.Context()
	p, err := h.principal(r)
	if err != nil {
		return out, err
	}
	parameters := r.URL.Query()
	for key, values := range parameters {
		if (key != "direction" && key != "instanceId" && key != "depth" && key != "limit") || len(values) != 1 {
			return out, problem(422, "invalid_link_query", "层级查询包含未知或重复参数")
		}
	}
	direction, anchor := parameters.Get("direction"), parameters.Get("instanceId")
	depth, depthErr := strconv.Atoi(parameters.Get("depth"))
	limit, limitErr := strconv.Atoi(parameters.Get("limit"))
	if depthErr != nil || limitErr != nil || depth < 1 || depth > 8 || limit < 1 || limit > 100 ||
		(direction != "in" && direction != "out") || !uuidPattern.MatchString(anchor) {
		return out, problem(422, "invalid_link_query", "层级查询需要方向、实例 UUID、1 至 8 层及 1 至 100 个节点")
	}
	current, err := h.currentLink(ctx, p, r.PathValue("linkId"))
	if err != nil {
		return out, err
	}
	relation, err := h.authorizeLink(ctx, p, "link.query", current.Definition.ID)
	if err != nil {
		return out, err
	}
	if current.Definition.Link.Topology == "" {
		return out, problem(422, "unsupported_link_topology", "层级查询需要已生效的托管树或 DAG")
	}
	plan, err := h.planLink(ctx, current.Definition)
	if err != nil {
		return out, err
	}
	defer plan.close()
	schema := plan.source.Definition
	read, err := h.authorize(ctx, p, "instance.read", schema.ID)
	if err != nil {
		return out, err
	}
	query, err := h.authorize(ctx, p, "instance.query", schema.ID)
	if err != nil {
		return out, err
	}
	err = h.cfg.Engine.WithTx(ctx, func(tx *sql.Tx) error {
		if err := h.linkGates(ctx, tx, p, plan, &current); err != nil {
			return err
		}
		var edges []c.LinkNeighborhoodEdge
		edges, err := visibleTopologyEdges(ctx, tx, current.Definition, schema, anchor, read, query)
		if err != nil {
			return err
		}
		out = buildNeighborhood(edges, anchor, direction, depth, limit)
		if err := h.recheckLink(ctx, p, "link.query", current.Definition.ID, relation); err != nil {
			return err
		}
		if err := h.recheck(ctx, p, "instance.read", schema.ID, read); err != nil {
			return err
		}
		return h.recheck(ctx, p, "instance.query", schema.ID, query)
	})
	return out, err
}

func visibleTopologyEdges(ctx context.Context, tx *sql.Tx, link, schema c.Definition, anchor string, read, query c.Decision) ([]c.LinkNeighborhoodEdge, error) {
	filters := []*c.Expression{read.RowFilter, query.RowFilter}
	for _, filter := range filters {
		if _, err := selectInstanceFields(ctx, tx, schema, nil, link.TenantID, anchor, filter, false); err != nil {
			return nil, err
		}
	}
	table := quote(tableName(schema.ID))
	statement := "SELECT e.source_id,e.target_id FROM " + quote(linkTableName(link.ID)) +
		" e JOIN " + table + " s ON s.tenant_id=e.tenant_id AND s.id=e.source_id JOIN " + table +
		" t ON t.tenant_id=e.tenant_id AND t.id=e.target_id WHERE e.tenant_id=?"
	args := []any{link.TenantID}
	for _, alias := range []string{"s", "t"} {
		for _, filter := range filters {
			compiler := expressionCompiler{schema: schema.Schema, allowed: []string{"*"}, column: func(field c.Property) (string, error) {
				return alias + "." + quote(columnName(field.ID)), nil
			}}
			predicate, values, err := compiler.compile(filter, 0)
			if err != nil {
				return nil, err
			}
			statement += " AND (" + predicate + ")"
			args = append(args, values...)
		}
	}
	rows, err := tx.QueryContext(ctx, statement+" ORDER BY e.source_id,e.target_id LIMIT ?", append(args, maxTopologyEdges+1)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var edges []c.LinkNeighborhoodEdge
	for rows.Next() {
		var edge c.LinkNeighborhoodEdge
		if err := rows.Scan(&edge.SourceID, &edge.TargetID); err != nil {
			return nil, err
		}
		edges = append(edges, edge)
	}
	if len(edges) > maxTopologyEdges {
		return nil, problem(422, "link_topology_budget", "关系拓扑超过查询预算")
	}
	return edges, rows.Err()
}

func buildNeighborhood(edges []c.LinkNeighborhoodEdge, anchor, direction string, depth, limit int) c.LinkNeighborhood {
	out := c.LinkNeighborhood{Nodes: []c.LinkNeighborhoodNode{{ID: anchor}}, Edges: []c.LinkNeighborhoodEdge{}}
	adjacent := make(map[string][]c.LinkNeighborhoodEdge)
	endpoints := func(edge c.LinkNeighborhoodEdge) (string, string) {
		if direction == "in" {
			return edge.TargetID, edge.SourceID
		}
		return edge.SourceID, edge.TargetID
	}
	for _, edge := range edges {
		from, _ := endpoints(edge)
		adjacent[from] = append(adjacent[from], edge)
	}
	seen := map[string]bool{anchor: true}
	for i := 0; i < len(out.Nodes); i++ {
		node := out.Nodes[i]
		if node.Depth >= depth {
			continue
		}
		for _, edge := range adjacent[node.ID] {
			_, target := endpoints(edge)
			if !seen[target] {
				if len(out.Nodes)-1 >= limit {
					out.Truncated = true
					continue
				}
				seen[target] = true
				out.Nodes = append(out.Nodes, c.LinkNeighborhoodNode{ID: target, Depth: node.Depth + 1})
			}
			out.Edges = append(out.Edges, edge)
		}
	}
	return out
}
