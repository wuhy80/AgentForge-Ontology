package metadata

import (
	"net/http"
	"time"

	"github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
	"github.com/wuhy80/AgentForge-Ontology/services/metadata/helpdocs"
)

func (h *handler) helpStatus(w http.ResponseWriter, r *http.Request, p contracts.Principal) error {
	if h.cfg.Help == nil {
		return problem(503, "help_unavailable", "帮助目录暂不可用")
	}
	writeJSON(w, 200, h.cfg.Help.Status())
	return nil
}

func (h *handler) askHelp(w http.ResponseWriter, r *http.Request, p contracts.Principal) error {
	if h.cfg.Help == nil || h.cfg.SessionChecker == nil {
		return problem(503, "help_unavailable", "帮助服务暂不可用")
	}
	var input struct {
		Question string `json:"question"`
		Revision string `json:"revision"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8192)
	if err := decode(r, &input); err != nil {
		return err
	}
	check, err := platform.SessionRequest(r)
	if err != nil {
		return problem(401, "unauthenticated", "请重新登录后提问")
	}
	initial, err := h.cfg.SessionChecker.CheckSession(r.Context(), check)
	if err != nil || !initial.User.Enabled || initial.ExpiresAt <= time.Now().Unix() || initial.User.TenantID != p.TenantID || initial.User.ID != p.Subject {
		return problem(401, "unauthenticated", "会话已变化，请重新登录后提问")
	}
	answer, err := h.cfg.Help.Ask(r.Context(), p.TenantID+":"+p.Subject, input.Question, input.Revision)
	if err != nil {
		if value, ok := helpdocs.IsError(err); ok {
			return problem(value.Status, value.Code, value.Message)
		}
		return problem(503, "help_ai_unavailable", "帮助AI暂不可用，请使用普通搜索")
	}
	latest, err := h.cfg.SessionChecker.CheckSession(r.Context(), check)
	if err != nil || !latest.User.Enabled || latest.ExpiresAt <= time.Now().Unix() || latest.User.TenantID != p.TenantID || latest.User.ID != p.Subject || latest.User.ETag != initial.User.ETag || latest.AccessTokenID != initial.AccessTokenID {
		return problem(401, "unauthenticated", "会话已变化，请重新登录后提问")
	}
	writeJSON(w, 200, answer)
	return nil
}
