package data

import (
	"context"
	"database/sql"
	"encoding/json"
	"math"
	"net/http"
	"strconv"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

const orderStep int64 = 1024

type orderedMember struct {
	edge     c.LinkInstance
	position int64
	visible  bool
}

func orderScopeETag(current c.CurrentDefinition, source string, members []*orderedMember) string {
	rows := make([]any, 0, len(members))
	for _, member := range members {
		rows = append(rows, []any{member.edge.ID, member.edge.ETag, member.position})
	}
	return digest([]any{current.Definition.TenantID, current.Definition.ID, current.ETag, source, rows})
}

func (plan *linkPlan) readOrderedMembers(ctx context.Context, tx *sql.Tx, p c.Principal, source string, filter *c.Expression) ([]*orderedMember, bool, error) {
	target := plan.target.Definition
	compiler := expressionCompiler{schema: target.Schema, allowed: []string{"*"}, column: func(property c.Property) (string, error) {
		return "t." + quote(columnName(property.ID)), nil
	}}
	predicate, args, err := compiler.compile(filter, 0)
	if err != nil {
		return nil, false, err
	}
	values := "NULL"
	if len(plan.definition.Link.Properties) > 0 {
		values = "e.edge_values"
	}
	// Keep visibility in the projection: hidden members still occupy positions
	// and prevent edits to an incomplete scope.
	statement := "SELECT e.id,e.target_id,e.etag,e.order_key," + values + ",(" + predicate + ") FROM " + quote(linkTableName(plan.definition.ID)) + " e JOIN " + quote(tableName(target.ID)) + " t ON t.tenant_id=e.tenant_id AND t.id=e.target_id WHERE e.tenant_id=? AND e.source_id=? ORDER BY e.order_key,e.id LIMIT ? FOR SHARE"
	args = append(args, p.TenantID, source, c.MaxOrderedLinkMembers+1)
	rows, err := tx.QueryContext(ctx, managedSQL(statement, plan.postgres), args...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	members := []*orderedMember{}
	complete := true
	var last int64
	for rows.Next() {
		m := &orderedMember{edge: c.LinkInstance{LinkID: plan.definition.ID, SourceID: source}}
		var value []byte
		var visible sql.NullBool
		if err = rows.Scan(&m.edge.ID, &m.edge.TargetID, &m.edge.ETag, &m.position, &value, &visible); err != nil {
			return nil, false, err
		}
		if m.position <= last {
			return nil, false, problem(409, "link_order_invalid", "顺序键无效或重复，请核对存储状态")
		}
		last = m.position
		m.visible = visible.Valid && visible.Bool
		complete = complete && m.visible
		if len(value) > 0 {
			if err = json.Unmarshal(value, &m.edge.Values); err != nil {
				return nil, false, err
			}
			if err = validateEdgeValues(plan.definition.Link, m.edge.Values); err != nil {
				return nil, false, err
			}
		}
		members = append(members, m)
		if len(members) > c.MaxOrderedLinkMembers {
			return nil, false, problem(422, "link_order_budget", "顺序范围超过成员预算")
		}
	}
	return members, complete, rows.Err()
}

func visibleOrderItem(members []*orderedMember, index int, readFields []string) c.LinkOrderItem {
	member := members[index]
	edge := member.edge
	if edge.Values != nil {
		edge.Values = make(map[string]json.RawMessage, len(member.edge.Values))
		for id, value := range member.edge.Values {
			if edgeFieldAllowed(readFields, id) {
				edge.Values[id] = value
			}
		}
	}
	out := c.LinkOrderItem{LinkInstance: edge}
	if index > 0 && members[index-1].visible {
		out.PreviousEdgeID = members[index-1].edge.ID
	}
	if index+1 < len(members) && members[index+1].visible {
		out.NextEdgeID = members[index+1].edge.ID
	}
	return out
}

func (plan *linkPlan) placeOrderedMember(ctx context.Context, tx *sql.Tx, p c.Principal, members []*orderedMember, moved *orderedMember, insert bool) error {
	index := -1
	for i, member := range members {
		if member == moved {
			index = i
			break
		}
	}
	if index < 0 {
		return problem(422, "invalid_link_order", "待移动成员不存在")
	}
	left := int64(0)
	if index > 0 {
		left = members[index-1].position
	}
	right := int64(0)
	if index+1 < len(members) {
		right = members[index+1].position
	}
	position := int64(0)
	if right == 0 {
		if left <= math.MaxInt64-orderStep {
			position = left + orderStep
		}
	} else if right > left && right-left > 1 {
		position = left + (right-left)/2
	}
	table := quote(linkTableName(plan.definition.ID))
	if position == 0 {
		// The bounded scope is already locked by the common Link gate.
		// Negative temporary keys avoid collisions during the local rebalance.
		update := managedSQL("UPDATE "+table+" SET order_key=? WHERE tenant_id=? AND id=?", plan.postgres)
		for i, m := range members {
			if insert && m == moved {
				continue
			}
			if _, err := tx.ExecContext(ctx, update, -int64(i+1)*orderStep, p.TenantID, m.edge.ID); err != nil {
				return err
			}
		}
		for i, m := range members {
			m.position = int64(i+1) * orderStep
			if insert && m == moved {
				continue
			}
			if _, err := tx.ExecContext(ctx, update, m.position, p.TenantID, m.edge.ID); err != nil {
				return err
			}
		}
	} else {
		moved.position = position
	}
	if insert {
		return insertPlatformEdge(ctx, tx, p, moved.edge, true, moved.position, plan.postgres)
	}
	update := managedSQL("UPDATE "+table+" SET order_key=?,etag=? WHERE tenant_id=? AND id=?", plan.postgres)
	_, err := tx.ExecContext(ctx, update, moved.position, moved.edge.ETag, p.TenantID, moved.edge.ID)
	return err
}

func orderDestination(members []*orderedMember, moved *orderedMember, before, after string, insert bool) ([]*orderedMember, bool, error) {
	others := make([]*orderedMember, 0, len(members))
	for _, m := range members {
		if m != moved {
			others = append(others, m)
		}
	}
	if !insert && (before == moved.edge.ID || after == moved.edge.ID) {
		return members, false, nil
	}
	at := len(others)
	if before != "" || after != "" {
		at = -1
		for i, m := range others {
			if m.edge.ID == before {
				at = i
			}
			if m.edge.ID == after {
				at = i + 1
			}
		}
		if at < 0 {
			return nil, false, problem(404, "not_found", "相对位置不属于此顺序范围")
		}
	}
	desired := append(others, nil)
	copy(desired[at+1:], desired[at:])
	desired[at] = moved
	changed := insert || len(desired) != len(members)
	for i := 0; !changed && i < len(members); i++ {
		changed = desired[i] != members[i]
	}
	return desired, changed, nil
}

func (h *handler) linkOrder(w http.ResponseWriter, r *http.Request) {
	p, err := h.principal(r)
	if err != nil {
		writeError(w, err)
		return
	}
	var input c.LinkOrderChange
	direction, limit, cursor := "asc", 25, ""
	changing := r.Method != http.MethodGet
	if changing {
		if err = decode(w, r, &input); err != nil {
			writeError(w, err)
			return
		}
	} else {
		params := r.URL.Query()
		for key, values := range params {
			if len(values) != 1 || key != "sourceId" && key != "limit" && key != "cursor" && key != "direction" {
				writeError(w, problem(422, "invalid_link_order", "顺序查询参数无效"))
				return
			}
		}
		input.SourceID = params.Get("sourceId")
		cursor = params.Get("cursor")
		if value := params.Get("limit"); value != "" {
			limit, err = strconv.Atoi(value)
		}
		if value := params.Get("direction"); value != "" {
			direction = value
		}
	}
	if err != nil || limit < 1 || limit > 100 || direction != "asc" && direction != "desc" || !uuidPattern.MatchString(input.SourceID) {
		writeError(w, problem(422, "invalid_link_order", "需要有效的范围对象、方向和分页大小"))
		return
	}
	if changing {
		if r.URL.RawQuery != "" || input.BeforeID != "" && input.AfterID != "" || input.BeforeID != "" && !uuidPattern.MatchString(input.BeforeID) || input.AfterID != "" && !uuidPattern.MatchString(input.AfterID) {
			writeError(w, problem(422, "invalid_link_order", "相对位置参数无效"))
			return
		}
		if r.Method == http.MethodPost {
			if input.EdgeID != "" || !uuidPattern.MatchString(input.TargetID) {
				writeError(w, problem(422, "invalid_link_order", "插入需要目标对象"))
				return
			}
		} else if !uuidPattern.MatchString(input.EdgeID) || input.TargetID != "" || input.Values != nil {
			writeError(w, problem(422, "invalid_link_order", "移动只能提交成员及相对位置"))
			return
		}
		header := r.Header.Get("If-Match")
		if len(header) != 66 || header[0] != '"' || header[65] != '"' {
			writeError(w, problem(428, "precondition_required", "调整顺序需要完整列表的强 ETag"))
			return
		}
	}
	current, err := h.currentLink(r.Context(), p, r.PathValue("linkId"))
	if err != nil {
		writeError(w, err)
		return
	}
	if !current.Definition.Link.Ordered {
		writeError(w, problem(422, "link_not_ordered", "此关系尚未定义为有序成员"))
		return
	}
	plan, err := h.scopedLinkPlan(r.Context(), p, current, "")
	if err != nil {
		writeError(w, err)
		return
	}
	defer plan.close()
	query, err := h.authorizeLink(r.Context(), p, "link.query", current.Definition.ID)
	if err != nil {
		writeError(w, err)
		return
	}
	sourceRead, err := h.authorize(r.Context(), p, "instance.read", plan.source.Definition.ID)
	if err != nil {
		writeError(w, err)
		return
	}
	targetQuery, err := h.authorize(r.Context(), p, "instance.query", plan.target.Definition.ID)
	if err != nil {
		writeError(w, err)
		return
	}
	var create, remove, targetRead c.Decision
	filter := targetQuery.RowFilter
	if changing {
		create, err = h.authorizeLink(r.Context(), p, "link.create", current.Definition.ID)
		if err == nil {
			remove, err = h.authorizeLink(r.Context(), p, "link.delete", current.Definition.ID)
		}
		if err == nil {
			targetRead, err = h.authorize(r.Context(), p, "instance.read", plan.target.Definition.ID)
		}
		if err != nil {
			writeError(w, err)
			return
		}
		if targetRead.RowFilter != nil {
			if filter == nil {
				filter = targetRead.RowFilter
			} else {
				filter = &c.Expression{Op: "and", Args: []c.Expression{*filter, *targetRead.RowFilter}}
			}
		}
		if err = validateEdgeValues(current.Definition.Link, input.Values); err != nil {
			writeError(w, err)
			return
		}
		for id := range input.Values {
			if !edgeFieldAllowed(create.WriteFields, id) {
				writeError(w, problem(403, "forbidden_field", "无权写入关系属性"))
				return
			}
		}
	}
	var out c.LinkOrderPage
	var changed c.LinkOrderResult
	err = h.linkFactTx(r.Context(), p, plan, current, func(tx *sql.Tx) error {
		if _, err := selectManagedInstance(r.Context(), tx, plan.source.Definition, p.TenantID, input.SourceID, sourceRead.RowFilter, true, plan.postgres); err != nil {
			return err
		}
		members, complete, err := plan.readOrderedMembers(r.Context(), tx, p, input.SourceID, filter)
		if err != nil {
			return err
		}
		tag := orderScopeETag(current, input.SourceID, members)
		if changing {
			if !complete {
				return problem(403, "incomplete_link_order", "无法调整包含不可访问成员的顺序范围")
			}
			if r.Header.Get("If-Match") != strconv.Quote(tag) {
				return problem(412, "precondition_failed", "成员或顺序已改变，请重新读取")
			}
			var moved *orderedMember
			inserting := r.Method == http.MethodPost
			if inserting {
				if len(members) >= c.MaxOrderedLinkMembers {
					return problem(422, "link_order_budget", "此顺序范围已达到成员预算")
				}
				if _, err = selectManagedInstance(r.Context(), tx, plan.target.Definition, p.TenantID, input.TargetID, filter, true, plan.postgres); err != nil {
					return err
				}
				for _, m := range members {
					if m.edge.TargetID == input.TargetID {
						return problem(409, "conflict", "该对象已在此顺序范围中")
					}
				}
				moved = &orderedMember{edge: c.LinkInstance{ID: c.NewID(), LinkID: current.Definition.ID, SourceID: input.SourceID, TargetID: input.TargetID, ETag: c.NewID(), Values: input.Values}, visible: true}
			} else {
				for _, m := range members {
					if m.edge.ID == input.EdgeID {
						moved = m
						break
					}
				}
				if moved == nil {
					return problem(404, "not_found", "成员不属于此顺序范围")
				}
			}
			desired, modified, err := orderDestination(members, moved, input.BeforeID, input.AfterID, inserting)
			if err != nil {
				return err
			}
			if modified {
				moved.edge.ETag = c.NewID()
				if err = plan.placeOrderedMember(r.Context(), tx, p, desired, moved, inserting); err != nil {
					return err
				}
				event := "link.reordered"
				if inserting {
					event = "link.created"
				}
				if err = emitLink(mutationContext(r), tx, p, plan, event, moved.edge); err != nil {
					return err
				}
			}
			changed = c.LinkOrderResult{ETag: orderScopeETag(current, input.SourceID, desired), Instance: moved.edge}
			if changed.Instance.Values != nil {
				safe := map[string]json.RawMessage{}
				for id, v := range changed.Instance.Values {
					if edgeFieldAllowed(query.ReadFields, id) {
						safe[id] = v
					}
				}
				changed.Instance.Values = safe
			}
		} else {
			out = c.LinkOrderPage{Data: []c.LinkOrderItem{}, Complete: complete, ETag: tag, ReadableFields: []string{}}
			for _, field := range current.Definition.Link.Properties {
				if edgeFieldAllowed(query.ReadFields, field.ID) {
					out.ReadableFields = append(out.ReadableFields, field.ID)
				}
			}
			fingerprint := digest([]any{input.SourceID, direction, limit, tag})
			auth := digest([]c.Decision{query, sourceRead, targetQuery})
			last := ""
			if cursor != "" {
				previous, e := parseCursor(h.cfg.CursorSecret, cursor)
				if e != nil {
					return e
				}
				if previous.Fingerprint != fingerprint || previous.TenantID != p.TenantID || previous.Subject != p.Subject || previous.SchemaID != current.Definition.ID || previous.Digest != current.ETag || previous.Authorization != auth {
					return problem(422, "invalid_cursor", "顺序、定义或授权已改变")
				}
				last = previous.LastID
			}
			indices := []int{}
			for i, m := range members {
				if m.visible {
					indices = append(indices, i)
				}
			}
			if direction == "desc" {
				for i, j := 0, len(indices)-1; i < j; i, j = i+1, j-1 {
					indices[i], indices[j] = indices[j], indices[i]
				}
			}
			started := last == ""
			for _, i := range indices {
				if !started {
					started = members[i].edge.ID == last
					continue
				}
				if len(out.Data) == limit {
					out.HasMore = true
					break
				}
				out.Data = append(out.Data, visibleOrderItem(members, i, query.ReadFields))
			}
			if !started {
				return problem(422, "invalid_cursor", "顺序游标成员已改变")
			}
			if out.HasMore {
				out.NextCursor, err = signCursor(h.cfg.CursorSecret, pageCursor{Fingerprint: fingerprint, TenantID: p.TenantID, Subject: p.Subject, SchemaID: current.Definition.ID, Digest: current.ETag, Authorization: auth, LastID: out.Data[len(out.Data)-1].ID, Expires: time.Now().Add(time.Hour).Unix()})
				if err != nil {
					return err
				}
			}
		}
		if err = h.recheckLink(r.Context(), p, "link.query", current.Definition.ID, query); err != nil {
			return err
		}
		if err = h.recheck(r.Context(), p, "instance.read", plan.source.Definition.ID, sourceRead); err != nil {
			return err
		}
		if err = h.recheck(r.Context(), p, "instance.query", plan.target.Definition.ID, targetQuery); err != nil {
			return err
		}
		if changing {
			if err = h.recheckLink(r.Context(), p, "link.create", current.Definition.ID, create); err != nil {
				return err
			}
			if err = h.recheckLink(r.Context(), p, "link.delete", current.Definition.ID, remove); err != nil {
				return err
			}
			if err = h.recheck(r.Context(), p, "instance.read", plan.target.Definition.ID, targetRead); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		writeError(w, err)
		return
	}
	tag := out.ETag
	if changing {
		tag = changed.ETag
	}
	w.Header().Set("ETag", strconv.Quote(tag))
	if changing {
		writeJSON(w, 200, changed)
	} else {
		writeJSON(w, 200, out)
	}
}
