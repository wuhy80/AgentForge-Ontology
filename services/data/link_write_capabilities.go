package data

import (
	"context"
	"errors"
	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"net/http"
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
	current, err := h.currentLink(r.Context(), p, r.PathValue("linkId"))
	if err != nil {
		writeError(w, err)
		return
	}
	operations := []string{"link.query", "link.create", "link.delete"}
	decisions := make([]c.Decision, len(operations))
	state := ""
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
	out := c.LinkWriteCapabilities{LinkID: current.Definition.ID, Temporal: current.Definition.Link.Temporal, Ordered: current.Definition.Link.Ordered, CanQuery: query.Allow, CanCreate: managed && create.Allow, CanDelete: managed && remove.Allow, ReadableFields: []string{}, WritableFields: []string{}, EditableFields: []string{}}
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
	latest, err := h.currentLink(r.Context(), p, current.Definition.ID)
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
	writeJSON(w, 200, out)
}
