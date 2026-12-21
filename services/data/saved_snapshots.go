package data

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

const maxSnapshotRows = 100
const maxSnapshotBytes = 2 << 20
const snapshotKey = "tenant_id=? AND user_id=? AND template_id=?"

func (h *handler) snapshotLive() string {
	return snapshotKey + " AND expires_at>" + h.platformNow()
}

// A moving query instant is observation metadata. Recheck current data and
// authority at a new instant, but report a change only when its content differs.
func sameSnapshotContent(left, right []byte) bool {
	var a, b c.QueryResult
	if json.Unmarshal(left, &a) != nil || json.Unmarshal(right, &b) != nil {
		return false
	}
	a.AsOf, b.AsOf = "", ""
	aa, errA := json.Marshal(a)
	bb, errB := json.Marshal(b)
	return errA == nil && errB == nil && bytes.Equal(aa, bb)
}

func (h *handler) savedExecutionQuery(ctx context.Context, p c.Principal, saved c.SavedQuery, params map[string]json.RawMessage) (c.QuerySpec, error) {
	input, schema, err := h.validateSavedInput(ctx, p, savedQueryInput(saved))
	if err != nil {
		return c.QuerySpec{}, err
	}
	var neighbor *c.Schema
	if input.Query.Relation != nil && input.Query.Relation.Where != nil {
		current, err := h.current(ctx, p.TenantID, input.Query.Relation.NeighborSchemaID)
		if err != nil {
			return c.QuerySpec{}, err
		}
		neighbor = current.Definition.Schema
	}
	_, err = savedParameterFields(&input.Query, schema, input.Parameters, params, false, neighbor)
	return input.Query, err
}

// Resolve a shared template against the original live session. The worker has
// only its fingerprint. A change in the template or sharing group invalidates it.
func (h *handler) snapshotTemplate(ctx context.Context, p c.Principal, id, etag, fingerprint string) (c.SavedQuery, time.Time, error) {
	session, err := h.cfg.SessionChecker.CheckSession(ctx, c.SessionCheck{Method: http.MethodGet, SessionFingerprint: fingerprint})
	if err != nil {
		err = savedShareSessionError(err)
		var failure *apiError
		if errors.As(err, &failure) && failure.status == 401 {
			err = problem(403, "snapshot_session_expired", "创建快照的会话已失效，请重新创建")
		}
		return c.SavedQuery{}, time.Time{}, err
	}
	expires := time.Unix(session.ExpiresAt, 0).UTC()
	if fingerprint == "" || !session.User.Enabled || session.User.ID != p.Subject || session.User.TenantID != p.TenantID ||
		session.AccessTokenID != "" || !expires.After(time.Now()) || len(session.User.SessionGroups) > 64 {
		return c.SavedQuery{}, expires, savedQueryNotFound()
	}
	item, err := scanSavedQuery(h.cfg.Engine.DB().QueryRowContext(ctx,
		h.platformBind("SELECT "+savedSummaryColumns+"TRUE,template_json FROM af_data_saved_queries WHERE tenant_id=? AND id=? AND etag=? AND "+h.savedShareGroupFilter()),
		p.TenantID, id, etag, savedGroupJSON(session.User.SessionGroups)), true)
	return item, expires, err
}

type snapshotJob struct {
	p                                            c.Principal
	templateID, templateETag, fingerprint, lease string
	params                                       map[string]json.RawMessage
	info                                         c.SavedQuerySnapshot
}

func (h *handler) captureSnapshot(ctx context.Context, job snapshotJob) ([]byte, time.Time, error) {
	saved, expires, err := h.snapshotTemplate(ctx, job.p, job.templateID, job.templateETag, job.fingerprint)
	if err != nil {
		return nil, expires, err
	}
	job.p.ExpiresAt = expires.Unix()
	query, err := h.savedExecutionQuery(ctx, job.p, saved, job.params)
	if err != nil {
		return nil, expires, err
	}
	query.Page = c.Page{Limit: maxSnapshotRows}
	result, err := h.executeQuery(ctx, job.p, query)
	if err != nil {
		return nil, expires, err
	}
	if result.HasMore {
		return nil, expires, problem(422, "snapshot_budget", "完整快照最多包含100行，请缩小查询范围")
	}
	result.Fields = safeQueryProperties(result.Fields)
	payload, err := json.Marshal(result)
	if err != nil {
		return nil, expires, err
	}
	if len(payload) > maxSnapshotBytes {
		return nil, expires, problem(422, "snapshot_budget", "完整快照不能超过2MiB")
	}
	// Query execution checks data decisions. Recheck template discovery and
	// membership too, after the business read.
	saved, expires, err = h.snapshotTemplate(ctx, job.p, job.templateID, job.templateETag, job.fingerprint)
	if err == nil {
		_, _, err = h.validateSavedInput(ctx, job.p, savedQueryInput(saved))
	}
	return payload, expires, err
}

func (h *handler) snapshotRequest(r *http.Request) (snapshotJob, error) {
	p, err := h.savedQueryPrincipal(r)
	job := snapshotJob{p: p, templateID: r.PathValue("id")}
	if err != nil {
		return job, err
	}
	if h.cfg.Engine == nil || h.cfg.SessionChecker == nil {
		return job, problem(503, "snapshot_unavailable", "查询快照服务尚未就绪")
	}
	if !uuidPattern.MatchString(job.templateID) {
		return job, savedQueryNotFound()
	}
	job.fingerprint = computeFingerprint(r)
	if job.fingerprint == "" {
		return job, problem(403, "browser_session_required", "查询快照需要登录会话")
	}
	return job, nil
}

func (h *handler) loadSnapshot(ctx context.Context, job *snapshotJob, result bool) ([]byte, error) {
	var params, payload []byte
	fields := "config_id,template_etag,fingerprint,interval_minutes,result_revision,checked_at,expires_at,failed"
	dest := []any{&job.info.ID, &job.templateETag, &job.fingerprint, &job.info.IntervalMinutes, &job.info.ResultRevision, &job.info.CheckedAt, &job.info.ExpiresAt, &job.info.Failed}
	if result {
		fields += ",params,payload"
		dest = append(dest, &params, &payload)
	}
	err := h.cfg.Engine.DB().QueryRowContext(ctx, h.platformBind("SELECT "+fields+" FROM af_data_saved_query_snapshots WHERE "+h.snapshotLive()),
		job.p.TenantID, job.p.Subject, job.templateID).Scan(dest...)
	if err == nil {
		job.info.CheckedAt = job.info.CheckedAt.UTC()
		job.info.ExpiresAt = job.info.ExpiresAt.UTC()
		if result {
			err = json.Unmarshal(params, &job.params)
		}
	}
	return payload, err
}

func (h *handler) savedSnapshotHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	job, err := h.snapshotRequest(r)
	if err != nil {
		writeError(w, err)
		return
	}
	ctx := r.Context()
	switch r.Method {
	case http.MethodGet:
		_, err = h.loadSnapshot(ctx, &job, false)
		if errors.Is(err, sql.ErrNoRows) {
			writeJSON(w, 200, nil)
			return
		}
		if err == nil {
			var saved c.SavedQuery
			saved, _, err = h.snapshotTemplate(ctx, job.p, job.templateID, job.templateETag, job.fingerprint)
			if err == nil {
				_, _, err = h.validateSavedInput(ctx, job.p, savedQueryInput(saved))
			}
			var denial *apiError
			if errors.As(err, &denial) && denial.status < 500 {
				// The subscriber can still remove their own configuration.
				// Withhold change notifications after access is lost.
				job.info.Failed = true
				job.info.ResultRevision = 0
				job.info.CheckedAt = time.Time{}
				err = nil
			}
		}
		if err == nil {
			writeJSON(w, 200, job.info)
			return
		}
	case http.MethodPost:
		err = h.createSnapshot(w, r, &job)
		if err == nil {
			writeJSON(w, 201, job.info)
			return
		}
	case http.MethodDelete:
		var id string
		id, err = savedQueryPrecondition(r)
		if err == nil {
			var res sql.Result
			res, err = h.cfg.Engine.DB().ExecContext(ctx, h.platformBind("DELETE FROM af_data_saved_query_snapshots WHERE "+snapshotKey+" AND config_id=?"),
				job.p.TenantID, job.p.Subject, job.templateID, id)
			if err != nil {
				err = platformWriteError(err)
			} else {
				var count int64
				count, err = res.RowsAffected()
				if err == nil && count != 1 {
					err = problem(412, "precondition_failed", "快照已移除或已重新创建，请刷新")
				}
			}
		}
		if err == nil {
			w.WriteHeader(204)
			return
		}
	}
	writeError(w, err)
}

func (h *handler) createSnapshot(w http.ResponseWriter, r *http.Request, job *snapshotJob) error {
	var input c.SavedQuerySnapshotInput
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := decode(w, r, &input); err != nil {
		return err
	}
	if input.IntervalMinutes < 0 || input.IntervalMinutes > 1440 || len(input.Parameters) > c.MaxSavedQueryParameters {
		return problem(422, "invalid_snapshot", "刷新间隔须为0至1440分钟，参数最多64个")
	}
	etag, err := savedQueryPrecondition(r)
	if err != nil {
		return err
	}
	job.params, job.templateETag = input.Parameters, etag
	ctx := r.Context()
	payload, expires, err := h.captureSnapshot(ctx, *job)
	if err != nil {
		return err
	}
	return h.storeSnapshot(ctx, job, input.IntervalMinutes, payload, expires)
}

// storeSnapshot serializes quota checks per subscriber and locks the shared
// template until its matching configuration has been persisted.
func (h *handler) storeSnapshot(ctx context.Context, job *snapshotJob, interval int, payload []byte, expires time.Time) error {
	params, err := json.Marshal(job.params)
	if err != nil || len(params) > 60<<10 {
		return problem(422, "snapshot_budget", "快照参数不能超过60KiB")
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	if limit := now.Add(24 * time.Hour); expires.After(limit) {
		expires = limit
	}
	job.info = c.SavedQuerySnapshot{ID: c.NewID(), IntervalMinutes: interval, ResultRevision: 1, CheckedAt: now, ExpiresAt: expires}
	var due any
	if interval > 0 {
		due = now.Add(time.Duration(interval) * time.Minute)
	}
	err = h.cfg.Engine.WithTx(ctx, func(tx *sql.Tx) error {
		if err := h.lockSavedQueryOwner(ctx, tx, job.p); err != nil {
			return err
		}
		var owner string
		err := tx.QueryRowContext(ctx, h.platformBind("SELECT user_id FROM af_data_saved_queries WHERE tenant_id=? AND id=? AND etag=? AND share_group_id IS NOT NULL FOR SHARE"), job.p.TenantID, job.templateID, job.templateETag).Scan(&owner)
		if errors.Is(err, sql.ErrNoRows) {
			return savedQueryNotFound()
		}
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, h.platformBind("DELETE FROM af_data_saved_query_snapshots WHERE "+snapshotKey+" AND (expires_at<="+h.platformNow()+" OR template_etag<>?)"), job.p.TenantID, job.p.Subject, job.templateID, job.templateETag)
		if err != nil {
			return err
		}
		var count int
		if err := tx.QueryRowContext(ctx, h.platformBind("SELECT COUNT(*) FROM af_data_saved_query_snapshots WHERE tenant_id=? AND user_id=? AND expires_at>"+h.platformNow()), job.p.TenantID, job.p.Subject).Scan(&count); err != nil {
			return err
		}
		if count >= 20 {
			return problem(422, "snapshot_quota", "每人最多保留20份查询快照")
		}
		_, err = tx.ExecContext(ctx, h.platformBind(`INSERT INTO af_data_saved_query_snapshots
 (tenant_id,user_id,template_owner,template_id,template_etag,config_id,fingerprint,params,interval_minutes,payload,checked_at,due_at,expires_at)
 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`), job.p.TenantID, job.p.Subject, owner, job.templateID, job.templateETag, job.info.ID, job.fingerprint, params, interval, payload, now, due, expires)
		return err
	})
	if err != nil {
		return platformWriteError(err)
	}
	return nil
}

func (h *handler) savedSnapshotResultHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	job, err := h.snapshotRequest(r)
	if err != nil {
		writeError(w, err)
		return
	}
	ctx := r.Context()
	payload, err := h.loadSnapshot(ctx, &job, true)
	if errors.Is(err, sql.ErrNoRows) {
		err = savedQueryNotFound()
	}
	if err == nil {
		var current []byte
		current, _, err = h.captureSnapshot(ctx, job)
		if err == nil && !sameSnapshotContent(payload, current) {
			err = problem(409, "snapshot_stale", "数据或访问范围已改变，请等待订阅刷新或重新生成快照")
		}
	}
	if err == nil {
		var active int
		err = h.cfg.Engine.DB().QueryRowContext(ctx, h.platformBind("SELECT 1 FROM af_data_saved_query_snapshots WHERE "+h.snapshotLive()+" AND config_id=? AND result_revision=? AND NOT failed"),
			job.p.TenantID, job.p.Subject, job.templateID, job.info.ID, job.info.ResultRevision).Scan(&active)
		if errors.Is(err, sql.ErrNoRows) {
			err = problem(409, "snapshot_stale", "快照已改变，请重新读取")
		}
	}
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(payload)
}
