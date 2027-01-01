package data

import (
	"context"
	"database/sql"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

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
	parameters, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return out, problem(422, "invalid_link_query", "层级查询参数编码无效")
	}
	for key, values := range parameters {
		if key == "additionalLinkId" && len(values) < c.MaxNeighborhoodLinks {
			continue
		}
		if (key != "direction" && key != "instanceId" && key != "depth" && key != "limit" && key != "contextId" && key != "targetInstanceId") || len(values) != 1 {
			return out, problem(422, "invalid_link_query", "层级查询包含未知或重复参数")
		}
	}
	direction, anchor := parameters.Get("direction"), parameters.Get("instanceId")
	depth, depthErr := strconv.Atoi(parameters.Get("depth"))
	limit, limitErr := strconv.Atoi(parameters.Get("limit"))
	target := parameters.Get("targetInstanceId")
	if parameters.Has("targetInstanceId") && (!uuidPattern.MatchString(target) || limit < depth) {
		return out, problem(422, "invalid_link_query", "最短路径需要目标实例 UUID，节点上限不能小于遍历层数")
	}
	if depthErr != nil || limitErr != nil || depth < 1 || depth > 8 || limit < 1 || limit > 100 ||
		(direction != "in" && direction != "out") || !uuidPattern.MatchString(anchor) {
		return out, problem(422, "invalid_link_query", "层级查询需要方向、实例 UUID、1 至 8 层及 1 至 100 个节点")
	}
	ids := append([]string{r.PathValue("linkId")}, parameters["additionalLinkId"]...)
	slices.Sort(ids)
	relations := make([]c.CurrentDefinition, 0, len(ids))
	grants := make([]c.Decision, 0, len(ids))
	var model c.CurrentDefinition
	var firstPlan *linkPlan
	contextID := parameters.Get("contextId")
	for i, id := range ids {
		if !uuidPattern.MatchString(id) || (i > 0 && id == ids[i-1]) {
			return out, problem(422, "invalid_link_query", "层级查询需要互不重复的关系 UUID")
		}
		current, err := h.currentScopedLink(ctx, p, id, contextID)
		if err != nil {
			return out, err
		}
		decision, err := h.authorizeLink(ctx, p, "link.query", id)
		if err != nil {
			return out, err
		}
		link := current.Definition.Link
		if link.Topology == "" || link.StorageBinding == nil || link.StorageBinding.Mode != "managed" || link.SourceSchemaID != link.TargetSchemaID {
			return out, problem(422, "unsupported_link_topology", "层级查询需要已生效的同模型托管树或 DAG")
		}
		if i == 0 {
			plan, err := h.scopedLinkPlan(ctx, p, current, contextID)
			if err != nil {
				return out, err
			}
			model = plan.source
			firstPlan = plan
			defer plan.close()
		} else if link.SourceSchemaID != model.Definition.ID || link.ContextSchemaID != firstPlan.definition.Link.ContextSchemaID {
			return out, problem(422, "unsupported_link_topology", "合并遍历的关系必须属于同一对象模型")
		}
		relations = append(relations, current)
		grants = append(grants, decision)
	}
	schema := model.Definition
	read, err := h.authorize(ctx, p, "instance.read", schema.ID)
	if err != nil {
		return out, err
	}
	query, err := h.authorize(ctx, p, "instance.query", schema.ID)
	if err != nil {
		return out, err
	}
	err = h.cfg.Engine.WithTx(ctx, func(tx *sql.Tx) error {
		if err := h.linkGates(ctx, tx, p, firstPlan, nil); err != nil {
			return err
		}
		if err := firstPlan.checkContextRow(ctx, tx, p); err != nil {
			return err
		}
		endpoint := topologyEndpoint{model, read, query}
		if err := endpoint.checkAnchor(ctx, tx, anchor, firstPlan.postgres); err != nil {
			return err
		}
		var edges []c.LinkNeighborhoodEdge
		for _, current := range relations {
			if err := h.gate(ctx, tx, p, current); err != nil {
				return err
			}
			part, err := visibleTopologyEdges(ctx, tx, current.Definition, endpoint, endpoint, maxTopologyEdges-len(edges), contextID, firstPlan.postgres)
			if err != nil {
				return err
			}
			if len(relations) > 1 {
				for i := range part {
					part[i].LinkID = current.Definition.ID
				}
			}
			edges = append(edges, part...)
		}
		if target == "" {
			out = buildNeighborhood(edges, anchor, direction, depth, limit)
		} else {
			out = shortestVisiblePath(edges, strings.ToLower(anchor), strings.ToLower(target), direction, depth)
		}
		for i, current := range relations {
			if err := h.recheckLink(ctx, p, "link.query", current.Definition.ID, grants[i]); err != nil {
				return err
			}
		}
		if err := h.recheck(ctx, p, "instance.read", schema.ID, read); err != nil {
			return err
		}
		if err := h.recheckLinkContext(ctx, p, firstPlan); err != nil {
			return err
		}
		return h.recheck(ctx, p, "instance.query", schema.ID, query)
	})
	return out, err
}

type topologyEndpoint struct {
	current     c.CurrentDefinition
	read, query c.Decision
}

func (e topologyEndpoint) checkAnchor(ctx context.Context, tx *sql.Tx, id string, postgres bool) error {
	d := e.current.Definition
	for _, filter := range []*c.Expression{e.read.RowFilter, e.query.RowFilter} {
		if _, err := selectManagedFields(ctx, tx, d, nil, d.TenantID, id, filter, false, postgres); err != nil {
			return err
		}
	}
	return nil
}

func visibleTopologyEdges(ctx context.Context, tx *sql.Tx, link c.Definition, source, target topologyEndpoint, remaining int, contextID string, postgres bool) ([]c.LinkNeighborhoodEdge, error) {
	statement := "SELECT e.source_id,e.target_id FROM " + quote(linkTableName(link.ID)) +
		" e JOIN " + quote(tableName(source.current.Definition.ID)) + " s ON s.tenant_id=e.tenant_id AND s.id=e.source_id JOIN " + quote(tableName(target.current.Definition.ID)) +
		" t ON t.tenant_id=e.tenant_id AND t.id=e.target_id WHERE e.tenant_id=?"
	args := []any{link.TenantID}
	if contextID != "" {
		statement += " AND e.context_id=?"
		args = append(args, contextID)
	}
	for i, endpoint := range []topologyEndpoint{source, target} {
		alias := []string{"s", "t"}[i]
		for _, filter := range []*c.Expression{endpoint.read.RowFilter, endpoint.query.RowFilter} {
			compiler := expressionCompiler{schema: endpoint.current.Definition.Schema, allowed: []string{"*"}, column: func(field c.Property) (string, error) {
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
	statement += " ORDER BY e.source_id,e.target_id LIMIT ?"
	rows, err := tx.QueryContext(ctx, managedSQL(statement, postgres), append(args, remaining+1)...)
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
	if len(edges) > remaining {
		return nil, problem(422, "link_topology_budget", "关系拓扑超过查询预算")
	}
	return edges, rows.Err()
}

func buildNeighborhood(edges []c.LinkNeighborhoodEdge, anchor, direction string, depth, limit int) c.LinkNeighborhood {
	return traverseNeighborhood(edges, nil, graphVertex{id: anchor}, graphVertex{}, direction, depth, limit)
}

// Only the authorized edge set is searched. A missing target and a hidden one
// are indistinguishable. The display limit must never prune the BFS frontier.
func shortestVisiblePath(edges []c.LinkNeighborhoodEdge, anchor, target, direction string, depth int) c.LinkNeighborhood {
	return traverseNeighborhood(edges, nil, graphVertex{id: anchor}, graphVertex{id: target}, direction, depth, maxTopologyEdges)
}

// Instance IDs are unique within a Schema. Legacy single-model neighborhoods
// leave the schema component empty so their wire format stays unchanged.
type graphVertex struct{ schemaID, id string }

func (v graphVertex) node(depth int) c.LinkNeighborhoodNode {
	return c.LinkNeighborhoodNode{SchemaID: v.schemaID, ID: v.id, Depth: depth}
}

func traverseNeighborhood(edges []c.LinkNeighborhoodEdge, links map[string]*c.Link, anchor, goal graphVertex, direction string, depth, limit int) c.LinkNeighborhood {
	out := c.LinkNeighborhood{Nodes: []c.LinkNeighborhoodNode{anchor.node(0)}, Edges: []c.LinkNeighborhoodEdge{}}
	adjacent := make(map[graphVertex][]c.LinkNeighborhoodEdge)
	endpoints := func(edge c.LinkNeighborhoodEdge) (graphVertex, graphVertex) {
		from, to := graphVertex{id: edge.SourceID}, graphVertex{id: edge.TargetID}
		if link := links[edge.LinkID]; link != nil {
			from.schemaID, to.schemaID = link.SourceSchemaID, link.TargetSchemaID
		}
		if direction == "in" {
			return to, from
		}
		return from, to
	}
	for _, edge := range edges {
		from, _ := endpoints(edge)
		adjacent[from] = append(adjacent[from], edge)
	}
	seen := map[graphVertex]bool{anchor: true}
	var parents map[graphVertex]c.LinkNeighborhoodEdge
	if goal.id != "" {
		parents = make(map[graphVertex]c.LinkNeighborhoodEdge)
		out.PathStatus = "unreachable"
	}
	for i := 0; i < len(out.Nodes); i++ {
		node := out.Nodes[i]
		vertex := graphVertex{node.SchemaID, node.ID}
		if vertex == goal {
			path := c.LinkNeighborhood{PathStatus: "found", Nodes: make([]c.LinkNeighborhoodNode, node.Depth+1), Edges: make([]c.LinkNeighborhoodEdge, node.Depth)}
			for step, id := node.Depth, goal; step > 0; step-- {
				path.Nodes[step] = id.node(step)
				path.Edges[step-1] = parents[id]
				id, _ = endpoints(parents[id])
			}
			path.Nodes[0] = out.Nodes[0]
			return path
		}
		if node.Depth >= depth {
			if goal.id != "" {
				for _, edge := range adjacent[vertex] {
					if _, next := endpoints(edge); !seen[next] {
						out.PathStatus = "depth_limit"
						break
					}
				}
			}
			continue
		}
		for _, edge := range adjacent[vertex] {
			_, target := endpoints(edge)
			if !seen[target] {
				if len(out.Nodes)-1 >= limit {
					out.Truncated = true
					continue
				}
				seen[target] = true
				if goal.id != "" {
					parents[target] = edge
				}
				out.Nodes = append(out.Nodes, target.node(node.Depth+1))
			}
			if goal.id == "" {
				out.Edges = append(out.Edges, edge)
			}
		}
	}
	if goal.id != "" {
		out.Nodes = out.Nodes[:1]
	}
	return out
}
