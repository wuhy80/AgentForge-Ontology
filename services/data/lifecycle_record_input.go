package data

import (
	"context"
	"database/sql"
	"encoding/json"
	"maps"
	"net/http"
	"regexp"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

var lifecycleFingerprint = regexp.MustCompile("^[0-9a-f]{64}$")

func (h *handler) lifecycleRecordReadHTTP(w http.ResponseWriter, r *http.Request) {
	if len(h.cfg.ServiceToken) < 32 || !platform.EqualSecret(platform.Bearer(r), h.cfg.ServiceToken) {
		writeError(w, problem(401, "unauthorized", "内部认证失败"))
		return
	}
	var request c.LifecycleRecordInputRequest
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := decode(w, r, &request); err != nil {
		writeError(w, err)
		return
	}
	if !uuidPattern.MatchString(request.SchemaID) || !uuidPattern.MatchString(request.RunID) ||
		!lifecycleFingerprint.MatchString(request.SessionFingerprint) {
		writeError(w, problem(422, "invalid_lifecycle_inputs", "阶段计算读取参数无效"))
		return
	}
	snapshot, err := h.readLifecycleRecord(r.Context(), request)
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, snapshot)
}

func (h *handler) readLifecycleRecord(ctx context.Context, request c.LifecycleRecordInputRequest) (c.ActionRecordSnapshot, error) {
	var snapshot c.ActionRecordSnapshot
	check := c.SessionCheck{Method: http.MethodGet, SessionFingerprint: request.SessionFingerprint}
	p, err := h.executionTransactionPrincipal(ctx, check)
	if err != nil {
		return snapshot, err
	}
	schema, err := h.current(ctx, p.TenantID, request.SchemaID)
	if err != nil {
		return snapshot, err
	}
	d := schema.Definition
	if schema.Status != "active" || d.ID != request.SchemaID || d.Schema == nil ||
		d.Schema.Lifecycle == nil || d.Schema.StorageBinding != nil {
		return snapshot, problem(409, "lifecycle_binding_changed", "记录流程定义已改变")
	}
	decision, err := h.authorize(ctx, p, "instance.read", d.ID)
	if err != nil {
		return snapshot, err
	}
	postgres := h.platformPostgres()
	if postgres {
		if err := validatePostgresMutation(d); err != nil {
			return snapshot, err
		}
	}
	err = h.cfg.Engine.WithTx(ctx, func(tx *sql.Tx) error {
		if err := h.gate(ctx, tx, p, schema); err != nil {
			return err
		}
		var entityID, eventType, payload string
		const lookup = `SELECT entity_id,event_type,payload FROM af_data_outbox
			WHERE id=? AND tenant_id=? AND schema_id=?`
		err := tx.QueryRowContext(ctx, h.platformBind(lookup),
			request.RunID, p.TenantID, d.ID).Scan(&entityID, &eventType, &payload)
		if err != nil {
			return err
		}
		var event c.RecordTransitionEvent
		if json.Unmarshal([]byte(payload), &event) != nil || event.RunID != request.RunID ||
			event.ActorID != p.Subject || len(event.ComputeInputs) == 0 || !matchesLifecycleEventType(eventType, event.EventType) {
			return problem(403, "invalid_lifecycle_inputs", "原流转不可读取")
		}
		var bound bool
		for _, stage := range d.Schema.Lifecycle.Stages {
			if stage.ID == event.ToStageID && stage.ComputesOn(event.EventType) && stage.ComputeFunctionID == event.ComputeFunctionID &&
				maps.Equal(stage.ComputeInputs, event.ComputeInputs) {
				bound = true
				break
			}
		}
		if !bound {
			return problem(409, "lifecycle_binding_changed", "阶段计算配置已改变")
		}
		fields := make([]c.Property, 0, len(event.ComputeInputs))
		seen := map[string]bool{}
		for _, id := range event.ComputeInputs {
			field, found := findProperty(d.Schema, id)
			if !found || field.ID != id || !c.LifecycleParameterMatches(field, field) ||
				!fieldAllowed(decision.ReadFields, id) {
				return problem(403, "record_fields_unavailable", "阶段计算字段不可读取")
			}
			if !seen[id] {
				fields = append(fields, field)
				seen[id] = true
			}
		}
		instance, err := selectManagedFields(ctx, tx, d, fields, p.TenantID, entityID, decision.RowFilter, false, postgres)
		if err != nil {
			return err
		}
		snapshot = c.ActionRecordSnapshot{ETag: instance.ETag, Values: instance.Values}
		if encoded, err := json.Marshal(snapshot); err != nil || len(encoded) > c.MaxActionRecordBytes {
			return problem(422, "record_read_budget", "当前记录超过读取预算")
		}
		if err := h.recheck(ctx, p, "instance.read", d.ID, decision); err != nil {
			return err
		}
		fresh, err := h.executionTransactionPrincipal(ctx, check)
		if err != nil {
			return err
		}
		if fresh.TenantID != p.TenantID || fresh.Subject != p.Subject {
			return problem(403, "invalid_execution_context", "原流转会话已改变")
		}
		return nil
	})
	return snapshot, err
}
