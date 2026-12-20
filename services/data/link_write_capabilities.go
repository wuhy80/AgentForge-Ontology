package data

import (
	"context"
	"errors"
	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"net/http"
	"net/url"
)

func (h *handler) optionalLinkDecision(ctx context.Context, p c.Principal, operation, id string) (c.Decision, error) {
	d, err := h.authorizeLink(ctx, p, operation, id)
	var failure *apiError
	if errors.As(err, &failure) && failure.status == 403 {
		return d, nil
	}
	return d, err
}

func (h *handler) linkWriteCapabilities(w http.ResponseWriter, r *http.Request) {
	p, err := h.principal(r)
	if err != nil {
		writeError(w, err)
		return
	}
	// This is a model-level permission check, including when the intended
	// context row will only be created by a subsequent transaction.
	queryParams, parseErr := url.ParseQuery(r.URL.RawQuery)
	scope := queryParams.Get("contextSchemaId")
	if parseErr != nil || len(queryParams) != 0 && (len(queryParams) != 1 ||
		len(queryParams["contextSchemaId"]) != 1 || !uuidPattern.MatchString(scope)) {
		writeError(w, problem(422, "invalid_link_context", "关系能力仅接受一个有效的上下文模型标识"))
		return
	}
	load := func() (c.CurrentDefinition, error) {
		current, err := h.currentLinkDefinition(r.Context(), p, r.PathValue("linkId"))
		if err == nil && current.Definition.Link.ContextSchemaID != scope {
			err = problem(422, "invalid_link_context", "上下文模型与关系定义不符")
		}
		return current, err
	}
	current, err := load()
	if err != nil {
		writeError(w, err)
		return
	}
	operations := []string{"link.query", "link.create", "link.delete"}
	decisions := make([]c.Decision, len(operations))
	state := ""
	var contextDecision c.Decision
	var plan *linkPlan
	if scope != "" {
		plan, err = h.logicalLinkPlan(r.Context(), current.Definition)
		if err != nil {
			writeError(w, err)
			return
		}
		contextDecision, err = h.authorize(r.Context(), p, "instance.read", scope)
		if err != nil {
			writeError(w, err)
			return
		}
		state = contextDecision.State
	}
	for i, operation := range operations {
		decisions[i], err = h.optionalLinkDecision(r.Context(), p, operation, current.Definition.ID)
		if err != nil {
			writeError(w, err)
			return
		}
		if decisions[i].Allow {
			if state != "" && state != decisions[i].State {
				writeError(w, problem(409, "authorization_changed", "授权已改变，请重新读取"))
				return
			}
			state = decisions[i].State
		}
	}
	query, create, remove := decisions[0], decisions[1], decisions[2]
	if !query.Allow && !create.Allow && !remove.Allow {
		writeError(w, problem(403, "forbidden", "无权访问关系能力"))
		return
	}
	managed := current.Definition.Link.StorageBinding != nil && current.Definition.Link.StorageBinding.Mode == "managed"
	out := c.LinkWriteCapabilities{ContextSchemaID: scope, LinkID: current.Definition.ID, Temporal: current.Definition.Link.Temporal, Ordered: current.Definition.Link.Ordered, CanQuery: query.Allow, CanCreate: managed && create.Allow, CanDelete: managed && remove.Allow, ReadableFields: []string{}, WritableFields: []string{}, EditableFields: []string{}}
	for _, field := range current.Definition.Link.Properties {
		readable := query.Allow && edgeFieldAllowed(query.ReadFields, field.ID)
		writable := out.CanCreate && edgeFieldAllowed(create.WriteFields, field.ID)
		if readable {
			out.ReadableFields = append(out.ReadableFields, field.ID)
		}
		if writable {
			out.WritableFields = append(out.WritableFields, field.ID)
		}
		if readable && writable && out.CanDelete {
			out.EditableFields = append(out.EditableFields, field.ID)
		}
	}
	latest, err := load()
	if err != nil {
		writeError(w, err)
		return
	}
	if latest.ETag != current.ETag {
		writeError(w, problem(409, "definition_changed", "关系定义已改变"))
		return
	}
	for i, op := range operations {
		next, e := h.optionalLinkDecision(r.Context(), p, op, current.Definition.ID)
		if e != nil {
			writeError(w, e)
			return
		}
		if digest(next) != digest(decisions[i]) {
			writeError(w, problem(409, "authorization_changed", "授权已改变，请重新读取"))
			return
		}
	}
	if scope != "" {
		model, err := h.current(r.Context(), p.TenantID, scope)
		if err != nil {
			writeError(w, err)
			return
		}
		if model.ETag != plan.contextModel.ETag {
			writeError(w, problem(409, "definition_changed", "上下文模型已改变"))
			return
		}
		if err := h.recheck(r.Context(), p, "instance.read", scope, contextDecision); err != nil {
			writeError(w, err)
			return
		}
	}
	writeJSON(w, 200, out)
}
