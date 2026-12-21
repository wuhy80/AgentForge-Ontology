package data

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

func (h *handler) savedShareGroupFilter() string {
	if h.cfg.Engine.Capabilities().Driver == "postgresql" {
		return "share_group_id IN (SELECT jsonb_array_elements_text(?::jsonb))"
	}
	return "share_group_id IN (SELECT group_id FROM JSON_TABLE(?, '$[*]' COLUMNS(group_id CHAR(36) PATH '$')) AS member_groups)"
}

func savedSharedCursorKey(saved c.SavedQuery) string {
	return digest([]string{saved.ID, saved.GroupID, saved.ETag})
}

func savedGroupJSON(groups []c.SessionGroup) string {
	ids := make([]string, 0, len(groups))
	for _, group := range groups {
		ids = append(ids, group.ID)
	}
	raw, _ := json.Marshal(ids)
	return string(raw)
}

func (h *handler) savedShareGroups(r *http.Request, p c.Principal) ([]c.SessionGroup, error) {
	check, err := platform.SessionRequest(r)
	if err != nil {
		return nil, savedShareSessionError(err)
	}
	if check.Token == "" || h.cfg.SessionChecker == nil {
		return nil, savedQueryNotFound()
	}
	session, err := h.cfg.SessionChecker.CheckSession(r.Context(), check)
	if err != nil {
		return nil, savedShareSessionError(err)
	}
	if !session.User.Enabled || session.User.ID != p.Subject || session.User.TenantID != p.TenantID ||
		len(session.User.SessionGroups) > 64 {
		return nil, savedQueryNotFound()
	}
	return session.User.SessionGroups, nil
}

func savedShareSessionError(err error) error {
	var access *platform.AccessError
	if errors.As(err, &access) {
		return problem(access.Status, access.Code, access.Message)
	}
	return problem(503, "identity_unavailable", "无法确认当前用户组资格")
}

func (h *handler) accessSavedQuery(r *http.Request, p c.Principal, id string) (c.SavedQuery, error) {
	out, err := h.loadSavedQuery(r.Context(), p, id)
	if err == nil || !uuidPattern.MatchString(id) {
		return out, err
	}
	api, ok := err.(*apiError)
	if !ok || api.status != http.StatusNotFound {
		return out, err
	}
	groups, err := h.savedShareGroups(r, p)
	if err != nil || len(groups) == 0 {
		return out, savedQueryNotFound()
	}
	return scanSavedQuery(h.cfg.Engine.DB().QueryRowContext(r.Context(),
		h.platformBind("SELECT "+savedSummaryColumns+"TRUE,template_json FROM af_data_saved_queries WHERE tenant_id=? AND user_id<>? AND id=? AND "+h.savedShareGroupFilter()),
		p.TenantID, p.Subject, id, savedGroupJSON(groups)), true)
}

func (h *handler) recheckSavedShare(r *http.Request, p c.Principal, previous c.SavedQuery) error {
	fresh, err := h.accessSavedQuery(r, p, previous.ID)
	if err != nil {
		return err
	}
	if !fresh.Shared || fresh.ETag != previous.ETag || fresh.GroupID != previous.GroupID {
		return savedQueryNotFound()
	}
	return nil
}

func (h *handler) savedQuerySharingHTTP(w http.ResponseWriter, r *http.Request) {
	p, err := h.savedQueryPrincipal(r)
	if err == nil {
		err = h.updateSavedSharing(w, r, p)
	}
	if err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *handler) updateSavedSharing(w http.ResponseWriter, r *http.Request, p c.Principal) error {
	etag, err := savedQueryPrecondition(r)
	if err != nil {
		return err
	}
	var input c.SavedQuerySharing
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := decode(w, r, &input); err != nil {
		return err
	}
	owned, err := h.loadSavedQuery(r.Context(), p, r.PathValue("id"))
	if err != nil {
		return err
	}
	if input.GroupID != "" {
		groups, err := h.savedShareGroups(r, p)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(groups, func(group c.SessionGroup) bool { return group.ID == input.GroupID }) {
			return problem(422, "invalid_saved_query_group", "请选择本人所在的启用用户组")
		}
		if _, _, err := h.validateSavedInput(r.Context(), p, savedQueryInput(owned)); err != nil {
			return err
		}
	}
	res, err := h.cfg.Engine.DB().ExecContext(r.Context(), h.platformBind(`UPDATE af_data_saved_queries
		SET share_group_id=NULLIF(?,''), etag=?, updated_at=`+h.platformNow()+`
		WHERE tenant_id=? AND user_id=? AND id=? AND etag=?`), input.GroupID, digest(c.NewID()),
		p.TenantID, p.Subject, owned.ID, etag)
	if err != nil {
		return platformWriteError(err)
	}
	n, err := res.RowsAffected()
	if err == nil && n != 1 {
		return problem(412, "precondition_failed", "保存查询已改变，请重新读取后修改")
	}
	return err
}
