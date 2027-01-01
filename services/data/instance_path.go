package data

import (
	"context"
	"database/sql"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

type instancePathQuery struct {
	anchor, target graphVertex
	linkIDs        []string
	direction      string
	depth          int
}

func parseInstancePath(r *http.Request) (instancePathQuery, error) {
	var q instancePathQuery
	args, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return q, problem(422, "invalid_link_query", "路径查询参数编码无效")
	}
	for key, values := range args {
		switch key {
		case "additionalLinkId":
			if len(values) < c.MaxNeighborhoodLinks {
				continue
			}
		case "schemaId", "instanceId", "targetSchemaId", "targetInstanceId", "direction", "depth":
			if len(values) == 1 {
				continue
			}
		}
		return q, problem(422, "invalid_link_query", "路径查询包含未知、重复或超限参数")
	}
	q.depth, err = strconv.Atoi(args.Get("depth"))
	q.direction = args.Get("direction")
	if err != nil || q.depth < 1 || q.depth > 8 || q.direction != "in" && q.direction != "out" {
		return q, problem(422, "invalid_link_query", "路径查询需要 in 或 out 方向和 1 至 8 层深度")
	}
	for _, key := range []string{"schemaId", "instanceId", "targetSchemaId", "targetInstanceId"} {
		if !uuidPattern.MatchString(args.Get(key)) {
			return q, problem(422, "invalid_link_query", "起点与目标均须指定模型及记录 UUID")
		}
	}
	q.anchor = graphVertex{strings.ToLower(args.Get("schemaId")), strings.ToLower(args.Get("instanceId"))}
	q.target = graphVertex{strings.ToLower(args.Get("targetSchemaId")), strings.ToLower(args.Get("targetInstanceId"))}
	q.linkIDs = append([]string{r.PathValue("linkId")}, args["additionalLinkId"]...)
	for i, id := range q.linkIDs {
		if !uuidPattern.MatchString(id) {
			return q, problem(422, "invalid_link_query", "路径查询需要有效的关系 UUID")
		}
		q.linkIDs[i] = strings.ToLower(id)
	}
	slices.Sort(q.linkIDs)
	if len(slices.Compact(q.linkIDs)) != len(q.linkIDs) {
		return q, problem(422, "invalid_link_query", "路径查询不能重复选择同一关系")
	}
	return q, nil
}

func (h *handler) instancePath(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	p, err := h.principal(r)
	if err != nil {
		writeError(w, err)
		return
	}
	q, err := parseInstancePath(r)
	if err != nil {
		writeError(w, err)
		return
	}
	result, err := h.readInstancePath(r.Context(), p, q)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, 200, result)
}

func (h *handler) readInstancePath(ctx context.Context, p c.Principal, q instancePathQuery) (c.LinkNeighborhood, error) {
	var result c.LinkNeighborhood
	relations := make([]c.CurrentDefinition, 0, len(q.linkIDs))
	grants := make(map[string]c.Decision)
	links := make(map[string]*c.Link)
	models := make(map[string]topologyEndpoint)
	for _, id := range q.linkIDs {
		current, err := h.currentLinkDefinition(ctx, p, id)
		if err != nil {
			return result, err
		}
		d := current.Definition
		grants[d.ID], err = h.authorizeLink(ctx, p, "link.query", d.ID)
		if err != nil {
			return result, err
		}
		link := d.Link
		if link.StorageBinding.Mode != "managed" || link.Temporal || link.ContextSchemaID != "" {
			return result, problem(422, "unsupported_link_topology", "实例路径只支持无业务上下文、无有效时间的托管关系")
		}
		plan, err := h.logicalLinkPlan(ctx, d)
		if err != nil {
			return result, err
		}
		for _, schema := range []c.CurrentDefinition{plan.source, plan.target} {
			modelID := schema.Definition.ID
			if old, ok := models[modelID]; ok {
				if old.current.ETag != schema.ETag || c.EnumContextDigest(old.current.Definition) != c.EnumContextDigest(schema.Definition) {
					return result, problem(409, "mapping_unavailable", "路径端点定义已变化，请重新读取")
				}
				continue
			}
			read, err := h.authorize(ctx, p, "instance.read", modelID)
			if err != nil {
				return result, err
			}
			query, err := h.authorize(ctx, p, "instance.query", modelID)
			if err != nil {
				return result, err
			}
			models[modelID] = topologyEndpoint{schema, read, query}
		}
		relations = append(relations, current)
		links[d.ID] = link
	}
	anchor, hasAnchor := models[q.anchor.schemaID]
	if _, hasTarget := models[q.target.schemaID]; !hasAnchor || !hasTarget {
		return result, problem(422, "invalid_link_query", "起点与目标模型必须属于所选关系的端点")
	}
	modelIDs := slices.Sorted(maps.Keys(models))
	postgres := h.platformPostgres()
	err := h.cfg.Engine.WithTx(ctx, func(tx *sql.Tx) error {
		// Acquire every endpoint gate before the sorted relation gates. No
		// edge is read until all selected definitions have passed admission.
		for _, id := range modelIDs {
			if err := h.readGate(ctx, tx, p, models[id].current); err != nil {
				return err
			}
		}
		for _, current := range relations {
			if err := h.readGate(ctx, tx, p, current); err != nil {
				return err
			}
		}
		if err := anchor.checkAnchor(ctx, tx, q.anchor.id, postgres); err != nil {
			return err
		}
		var edges []c.LinkNeighborhoodEdge
		for _, current := range relations {
			d := current.Definition
			part, err := visibleTopologyEdges(ctx, tx, d, models[d.Link.SourceSchemaID], models[d.Link.TargetSchemaID], maxTopologyEdges-len(edges), "", postgres)
			if err != nil {
				return err
			}
			for i := range part {
				part[i].LinkID = d.ID
			}
			edges = append(edges, part...)
		}
		result = traverseNeighborhood(edges, links, q.anchor, q.target, q.direction, q.depth, maxTopologyEdges)
		for _, current := range relations {
			id := current.Definition.ID
			if err := h.recheckLink(ctx, p, "link.query", id, grants[id]); err != nil {
				return err
			}
		}
		for _, id := range modelIDs {
			if err := h.recheck(ctx, p, "instance.read", id, models[id].read); err != nil {
				return err
			}
			if err := h.recheck(ctx, p, "instance.query", id, models[id].query); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return c.LinkNeighborhood{}, err
	}
	return result, nil
}
