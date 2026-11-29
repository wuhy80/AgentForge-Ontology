package data

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

const maxCSVImportChunks = 40

// RunCSVImportWorker advances durable imports one transaction at a time.
func RunCSVImportWorker(ctx context.Context, cfg Config) {
	if cfg.Engine == nil || cfg.SessionChecker == nil {
		return
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	h := &handler{cfg: cfg, client: client}
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := h.processCSVImport(ctx); err != nil && ctx.Err() == nil {
				log.Printf("CSV import worker failed: %T", err)
			}
		}
	}
}

func (h *handler) registerCSVImports(mux *http.ServeMux) {
	mux.HandleFunc("POST /data/csv-imports", h.csvImportHTTP)
	mux.HandleFunc("GET /data/csv-imports", h.csvImportHTTP)
	mux.HandleFunc("GET /data/csv-imports/{job}", h.csvImportHTTP)
	mux.HandleFunc("DELETE /data/csv-imports/{job}", h.csvImportHTTP)
	mux.HandleFunc("PUT /data/csv-imports/{job}/failed-chunk", h.csvImportHTTP)
	mux.HandleFunc("GET /data/csv-imports/{job}/failed-chunk", h.csvImportHTTP)
}

func validateCSVChunk(schema, etag string, chunk []c.TransactionOperation) error {
	if len(chunk) == 0 || len(chunk) > c.MaxBulkWriteItems {
		return problem(422, "invalid_csv_import", "每块需要 1 至 100 条记录")
	}
	for _, item := range chunk {
		if item.SchemaID != schema || item.SchemaETag != etag || item.Operation != "create" || item.ID != "" ||
			item.IfMatch != "" || item.Match != nil || len(item.ValueRefs) != 0 || item.ConflictPolicy != "" {
			return problem(422, "invalid_csv_import", "导入块只能包含同一当前 Schema 的创建操作")
		}
	}
	return nil
}

func (h *handler) csvImportSession(r *http.Request) (c.Principal, string, error) {
	p, err := h.principal(r)
	if err != nil {
		return p, "", err
	}
	token, present, err := platform.SessionCookie(r)
	if err != nil || !present {
		return p, "", problem(403, "browser_session_required", "导入任务需要登录会话")
	}
	hash := sha256.Sum256([]byte(token))
	return p, hex.EncodeToString(hash[:]), nil
}

func (h *handler) csvImportHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	p, fingerprint, err := h.csvImportSession(r)
	if err != nil {
		writeError(w, err)
		return
	}
	if h.cfg.Engine == nil || h.cfg.SessionChecker == nil {
		writeError(w, problem(503, "csv_import_unavailable", "导入任务服务未配置"))
		return
	}
	ctx := r.Context()
	var job c.CSVImportStatus
	status := http.StatusOK
	id := strings.ToLower(r.PathValue("job"))
	switch {
	case r.Method == http.MethodGet && id == "":
		schema := r.URL.Query().Get("schemaId")
		if !uuidPattern.MatchString(schema) {
			writeError(w, problem(422, "invalid_csv_import", "请选择导入模型"))
			return
		}
		items, err := h.listCSVImports(ctx, p, schema)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, 200, items)
		return
	case r.Method == http.MethodPost:
		job, err = h.createCSVImport(w, r, p, fingerprint)
		status = http.StatusAccepted
	case !uuidPattern.MatchString(id):
		err = sql.ErrNoRows
	case r.Method == http.MethodDelete:
		job, err = h.changeCSVImport(ctx, p, id, nil, true)
	case r.Method == http.MethodPut:
		var correction c.CSVImportCorrection
		if err = decode(w, r, &correction); err == nil {
			job, err = h.changeCSVImport(ctx, p, id, &correction, false)
		}
	case strings.HasSuffix(r.URL.Path, "/failed-chunk"):
		repair, repairErr := h.csvImportRepair(ctx, p, id)
		if repairErr == nil {
			writeJSON(w, 200, repair)
			return
		}
		err = repairErr
	default:
		job, err = readCSVImport(h.cfg.Engine.DB().QueryRowContext(ctx, csvImportStatusSQL, p.TenantID, p.Subject, id))
	}
	if errors.Is(err, sql.ErrNoRows) {
		err = problem(404, "not_found", "导入任务不存在")
	}
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, status, job)
}

func (h *handler) listCSVImports(ctx context.Context, p c.Principal, schema string) ([]c.CSVImportSummary, error) {
	rows, err := h.cfg.Engine.DB().QueryContext(ctx, `SELECT id,schema_id,status,next_chunk,total_chunks,revision,error_json
		FROM af_data_csv_imports WHERE tenant_id=? AND subject_id=? AND schema_id=?
		ORDER BY status IN ('queued','failed') DESC,expires_at DESC,id DESC LIMIT 50`, p.TenantID, p.Subject, schema)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []c.CSVImportSummary{}
	for rows.Next() {
		var item c.CSVImportSummary
		var raw []byte
		if err := rows.Scan(&item.ID, &item.SchemaID, &item.Status, &item.Completed, &item.Total, &item.Revision, &raw); err != nil {
			return nil, err
		}
		if len(raw) != 0 {
			if err := json.Unmarshal(raw, &item.Error); err != nil {
				return nil, err
			}
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (h *handler) csvImportRepair(ctx context.Context, p c.Principal, id string) (c.CSVImportRepair, error) {
	var repair c.CSVImportRepair
	var index int
	var raw []byte
	err := h.cfg.Engine.DB().QueryRowContext(ctx, `SELECT schema_id,schema_etag,revision,next_chunk,chunk_data
		FROM af_data_csv_imports WHERE tenant_id=? AND subject_id=? AND id=? AND status='failed' AND expires_at>UTC_TIMESTAMP(6)
		AND revision<100 AND (JSON_UNQUOTE(JSON_EXTRACT(error_json,'$.clientKey'))<>'' OR JSON_UNQUOTE(JSON_EXTRACT(error_json,'$.code'))='constraint_conflict')`,
		p.TenantID, p.Subject, id).Scan(&repair.SchemaID, &repair.ETag, &repair.Revision, &index, &raw)
	if err != nil {
		return repair, err
	}
	var chunks [][]c.TransactionOperation
	if err := json.Unmarshal(raw, &chunks); err != nil {
		return repair, err
	}
	if index < 0 || index >= len(chunks) {
		return repair, errors.New("invalid stored CSV repair index")
	}
	for _, row := range chunks[index] {
		repair.ClientKeys = append(repair.ClientKeys, row.ClientKey)
	}
	return repair, nil
}

const csvImportStatusSQL = "SELECT id,status,next_chunk,total_chunks,revision,error_json FROM af_data_csv_imports WHERE tenant_id=? AND subject_id=? AND id=?"

func readCSVImport(row *sql.Row) (c.CSVImportStatus, error) {
	var status c.CSVImportStatus
	var raw []byte
	err := row.Scan(&status.ID, &status.Status, &status.Completed, &status.Total, &status.Revision, &raw)
	if err == nil && len(raw) != 0 {
		err = json.Unmarshal(raw, &status.Error)
	}
	return status, err
}

func (h *handler) createCSVImport(w http.ResponseWriter, r *http.Request, p c.Principal, fingerprint string) (c.CSVImportStatus, error) {
	var input c.CSVImportRequest
	if err := decode(w, r, &input); err != nil {
		return c.CSVImportStatus{}, err
	}
	id := strings.ToLower(r.Header.Get("Idempotency-Key"))
	if len(r.Header.Values("Idempotency-Key")) != 1 || !uuidPattern.MatchString(id) || !uuidPattern.MatchString(input.SchemaID) || input.ETag == "" ||
		len(input.Chunks) == 0 || len(input.Chunks) > maxCSVImportChunks {
		return c.CSVImportStatus{}, problem(422, "invalid_csv_import", "导入需要 UUID 幂等键、当前 Schema 及 1 至 40 块")
	}
	for _, chunk := range input.Chunks {
		if err := validateCSVChunk(input.SchemaID, input.ETag, chunk); err != nil {
			return c.CSVImportStatus{}, err
		}
	}
	ctx := r.Context()
	raw, err := json.Marshal(input.Chunks)
	if err != nil {
		return c.CSVImportStatus{}, err
	}
	if len(raw) > c.MaxDataRequestBytes-1024 {
		return c.CSVImportStatus{}, problem(413, "request_too_large", "导入数据超过任务预算")
	}
	var job c.CSVImportStatus
	err = h.cfg.Engine.WithTx(ctx, func(tx *sql.Tx) error {
		// A unique owner row serializes admission and bounds retained data.
		if _, err := tx.ExecContext(ctx, `INSERT INTO af_data_csv_import_owners (tenant_id,subject_id)
 VALUES (?,?) ON DUPLICATE KEY UPDATE subject_id=subject_id`, p.TenantID, p.Subject); err != nil {
			return err
		}
		var requestHash string
		hash := digest(input)
		err := tx.QueryRowContext(ctx, "SELECT request_hash FROM af_data_csv_imports WHERE tenant_id=? AND subject_id=? AND id=?", p.TenantID, p.Subject, id).Scan(&requestHash)
		if err == nil {
			if requestHash != hash {
				return problem(409, "idempotency_conflict", "同一导入键不能代表不同内容")
			}
			job, err = readCSVImport(tx.QueryRowContext(ctx, csvImportStatusSQL, p.TenantID, p.Subject, id))
			return err
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var pending int
		if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM af_data_csv_imports
 WHERE tenant_id=? AND subject_id=? AND status IN ('queued','failed')`, p.TenantID, p.Subject).Scan(&pending); err != nil {
			return err
		}
		if pending >= 4 {
			return problem(429, "csv_import_limit", "请处理或取消已有导入任务")
		}
		if _, err = h.authorize(ctx, p, "instance.create", input.SchemaID); err != nil {
			return err
		}
		current, err := h.current(ctx, p.TenantID, input.SchemaID)
		if err != nil {
			return err
		}
		schema := current.Definition.Schema
		if current.ETag != input.ETag || current.Status != "active" || schema == nil || schema.Mode != "schema_2_db" ||
			schema.StorageLayout != "single" || schema.StorageBinding != nil {
			return problem(409, "invalid_import_schema", "导入需要相同的当前平台托管单表 Schema")
		}
		if err := h.gate(ctx, tx, p, current); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO af_data_csv_imports
 (tenant_id,subject_id,id,schema_id,schema_etag,request_hash,fingerprint,chunk_data,total_chunks,expires_at)
 VALUES (?,?,?,?,?,?,?,?,?,UTC_TIMESTAMP(6)+INTERVAL 24 HOUR)`, p.TenantID, p.Subject, id, input.SchemaID, input.ETag, hash, fingerprint, raw, len(input.Chunks)); err != nil {
			return err
		}
		job = c.CSVImportStatus{ID: id, Status: "queued", Total: len(input.Chunks)}
		return nil
	})
	return job, err
}

func (h *handler) changeCSVImport(ctx context.Context, p c.Principal, id string, correction *c.CSVImportCorrection, cancel bool) (c.CSVImportStatus, error) {
	var job c.CSVImportStatus
	err := h.cfg.Engine.WithTx(ctx, func(tx *sql.Tx) error {
		jobRow := tx.QueryRowContext(ctx, csvImportStatusSQL+" FOR UPDATE", p.TenantID, p.Subject, id)
		var err error
		if job, err = readCSVImport(jobRow); err != nil {
			return err
		}
		if cancel {
			if job.Status == "succeeded" || job.Status == "expired" {
				return problem(409, "invalid_import_state", "已结束的导入无法取消")
			}
			_, err = tx.ExecContext(ctx, `UPDATE af_data_csv_imports SET status='canceled',chunk_data=NULL,error_json=NULL,fingerprint=''
 WHERE tenant_id=? AND subject_id=? AND id=?`, p.TenantID, p.Subject, id)
			job.Status, job.Error = "canceled", nil
			return err
		}
		if job.Status != "failed" || job.Error == nil || job.Error.ClientKey == "" && job.Error.Code != "constraint_conflict" ||
			job.Revision != correction.Revision || job.Revision >= 100 {
			return problem(409, "invalid_import_state", "只可修正当前已确认回滚的错误块")
		}
		var schema, etag string
		var raw []byte
		err = tx.QueryRowContext(ctx, `SELECT schema_id,schema_etag,chunk_data FROM af_data_csv_imports
 WHERE tenant_id=? AND subject_id=? AND id=? AND expires_at>UTC_TIMESTAMP(6)`, p.TenantID, p.Subject, id).Scan(&schema, &etag, &raw)
		if err != nil {
			return err
		}
		if err = validateCSVChunk(schema, etag, correction.Chunk); err != nil {
			return err
		}
		var chunks [][]c.TransactionOperation
		if err = json.Unmarshal(raw, &chunks); err != nil {
			return err
		}
		if len(correction.Chunk) != len(chunks[job.Completed]) {
			return problem(422, "invalid_csv_import", "修正时须保留本块记录与顺序")
		}
		for i, item := range correction.Chunk {
			if item.ClientKey != chunks[job.Completed][i].ClientKey {
				return problem(422, "invalid_csv_import", "修正时须保留本块记录标识与顺序")
			}
		}
		chunks[job.Completed] = correction.Chunk
		raw, err = json.Marshal(chunks)
		if err != nil {
			return err
		}
		if len(raw) > c.MaxDataRequestBytes-1024 {
			return problem(413, "request_too_large", "导入数据超过任务预算")
		}
		_, err = tx.ExecContext(ctx, `UPDATE af_data_csv_imports SET status='queued',chunk_data=?,
 revision=revision+1,error_json=NULL,retry_at=UTC_TIMESTAMP(6) WHERE tenant_id=? AND subject_id=? AND id=?`,
			raw, p.TenantID, p.Subject, id)
		job.Status, job.Revision, job.Error = "queued", job.Revision+1, nil
		return err
	})
	return job, err
}

func (h *handler) processCSVImport(ctx context.Context) error {
	if _, err := h.cfg.Engine.DB().ExecContext(ctx, `UPDATE af_data_csv_imports
 SET status='expired',chunk_data=NULL,error_json=NULL,fingerprint=''
 WHERE status IN ('queued','failed') AND expires_at<=UTC_TIMESTAMP(6) ORDER BY expires_at LIMIT 16`); err != nil {
		return err
	}
	var p c.Principal
	var id, fingerprint string
	var raw []byte
	var index, total, revision int
	err := h.cfg.Engine.DB().QueryRowContext(ctx, `SELECT tenant_id,subject_id,id,fingerprint,chunk_data,next_chunk,total_chunks,revision
 FROM af_data_csv_imports WHERE status='queued' AND retry_at<=UTC_TIMESTAMP(6) AND expires_at>UTC_TIMESTAMP(6)
 ORDER BY retry_at,id LIMIT 1`).
		Scan(&p.TenantID, &p.Subject, &id, &fingerprint, &raw, &index, &total, &revision)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var chunks [][]c.TransactionOperation
	if err = json.Unmarshal(raw, &chunks); err != nil || len(chunks) != total || index < 0 || index >= total {
		return errors.New("invalid stored CSV import")
	}
	const match = " WHERE tenant_id=? AND subject_id=? AND id=? AND status='queued' AND next_chunk=? AND revision=? AND expires_at>UTC_TIMESTAMP(6)"
	key := []any{p.TenantID, p.Subject, id, index, revision}
	guard := func(ctx context.Context) error {
		session, err := h.cfg.SessionChecker.CheckSession(ctx, c.SessionCheck{Method: http.MethodGet, SessionFingerprint: fingerprint})
		if err != nil {
			var access *platform.AccessError
			if !errors.As(err, &access) || access.Status >= 500 {
				return problem(503, "identity_unavailable", "无法确认导入会话")
			}
		}
		if err != nil || !session.User.Enabled || session.AccessTokenID != "" || session.User.ID != p.Subject ||
			session.User.TenantID != p.TenantID || session.ExpiresAt <= time.Now().Unix() {
			return problem(403, "import_session_changed", "导入会话已失效")
		}
		return nil
	}
	progress := func(ctx context.Context, tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `UPDATE af_data_csv_imports SET
 status=IF(next_chunk+1=total_chunks,'succeeded','queued'),
 fingerprint=IF(next_chunk+1=total_chunks,'',fingerprint),
 chunk_data=IF(next_chunk+1=total_chunks,NULL,chunk_data),next_chunk=next_chunk+1,retry_at=UTC_TIMESTAMP(6)`+match, key...)
		if err != nil {
			return err
		}
		changed, err := result.RowsAffected()
		if err == nil && changed != 1 {
			return problem(409, "csv_import_changed", "导入任务状态已改变")
		}
		return err
	}
	body := c.WriteTransactionRequest{
		IdempotencyKey: fmt.Sprintf("csv-job:%s:%d:%d", id, index, revision),
		Operations:     chunks[index],
	}
	result, err := h.executeWriteTransactionWithProgress(ctx, p, body, false, guard, progress)
	if err == nil && result.Committed {
		return nil
	}
	if result.Error == nil {
		var detail *apiError
		if !errors.As(err, &detail) || detail.status >= 500 || detail.status == 429 {
			_, retryErr := h.cfg.Engine.DB().ExecContext(ctx, "UPDATE af_data_csv_imports SET retry_at=UTC_TIMESTAMP(6)+INTERVAL 10 SECOND"+match, key...)
			return retryErr
		}
		if detail.code == "csv_import_changed" {
			return nil
		}
		result.Error = &c.Error{Code: detail.code, Message: detail.message}
	}
	// Only a terminal rollback receipt exposes an editable record key.
	errorJSON, err := json.Marshal(result.Error)
	if err != nil {
		return err
	}
	_, err = h.cfg.Engine.DB().ExecContext(ctx, "UPDATE af_data_csv_imports SET status='failed',error_json=?"+match, append([]any{errorJSON}, key...)...)
	return err
}
