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
	mux.HandleFunc("PUT /data/csv-imports/{job}/pause", h.csvImportHTTP)
	mux.HandleFunc("PUT /data/csv-imports/{job}/field-binding", h.csvImportHTTP)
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
	case strings.HasSuffix(r.URL.Path, "/field-binding"):
		var input c.CSVImportFieldReplacement
		if err = decode(w, r, &input); err == nil {
			job, err = h.replaceCSVImportField(ctx, p, id, input)
		}
	case strings.HasSuffix(r.URL.Path, "/pause"):
		var input struct {
			Paused          *bool `json:"paused"`
			ControlRevision *int  `json:"controlRevision"`
		}
		if err = decode(w, r, &input); err == nil {
			if input.Paused == nil || input.ControlRevision == nil || *input.ControlRevision < 0 {
				err = problem(422, "invalid_csv_import", "请提供暂停状态及当前控制修订号")
				break
			}
			job, err = h.pauseCSVImport(ctx, p, id, c.CSVImportPause{Paused: *input.Paused, ControlRevision: *input.ControlRevision})
		}
	case r.Method == http.MethodPut:
		var input struct {
			c.CSVImportCorrection
			Revision *int `json:"revision"`
		}
		if err = decode(w, r, &input); err == nil {
			if input.Revision == nil && input.SkipClientKeys != nil {
				err = problem(422, "invalid_csv_import", "跳过记录须提供失败块修订号")
				break
			}
			if input.Revision != nil {
				input.CSVImportCorrection.Revision = *input.Revision
			}
			job, err = h.changeCSVImport(ctx, p, id, &input.CSVImportCorrection, false)
		}
	case strings.HasSuffix(r.URL.Path, "/failed-chunk"):
		repair, repairErr := h.csvImportRepair(ctx, p, id)
		if repairErr == nil {
			writeJSON(w, 200, repair)
			return
		}
		err = repairErr
	default:
		job, err = readCSVImport(h.cfg.Engine.DB().QueryRowContext(ctx, h.platformBind(csvImportStatusSQL), p.TenantID, p.Subject, id))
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
	skipped := "JSON_LENGTH(skipped_rows)"
	inPlan := "JSON_CONTAINS(JSON_EXTRACT(mapped_target,'$.chunks'),JSON_OBJECT('schemaId',?))"
	if h.platformPostgres() {
		skipped = "json_array_length(skipped_rows)"
		inPlan = "CASE WHEN " + pgCSVInvalidTarget + " THEN FALSE ELSE " +
			"(mapped_target::jsonb->'chunks') @> jsonb_build_array(jsonb_build_object('schemaId',?::text)) END"
	}
	stmt := `SELECT id,schema_id,status,next_chunk,total_chunks,revision,control_revision,error_json,COALESCE(` + skipped + `,0)
		FROM af_data_csv_imports WHERE tenant_id=? AND subject_id=? AND (schema_id=? OR ` + inPlan + `)
		ORDER BY status IN ('queued','failed','paused','pausing','canceling','expiring') DESC,expires_at DESC,id DESC LIMIT 50`
	rows, err := h.cfg.Engine.DB().QueryContext(ctx, h.platformBind(stmt), p.TenantID, p.Subject, schema, schema)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []c.CSVImportSummary{}
	for rows.Next() {
		var item c.CSVImportSummary
		var raw []byte
		if err := rows.Scan(&item.ID, &item.SchemaID, &item.Status, &item.Completed, &item.Total, &item.Revision, &item.ControlRevision, &raw, &item.SkippedRows); err != nil {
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
	var raw, targetJSON []byte
	editable := "JSON_UNQUOTE(JSON_EXTRACT(error_json,'$.clientKey'))<>'' OR JSON_UNQUOTE(JSON_EXTRACT(error_json,'$.code'))='constraint_conflict'"
	if h.platformPostgres() {
		editable = "error_json->>'clientKey'<>'' OR error_json->>'code'='constraint_conflict'"
	}
	stmt := `SELECT schema_id,schema_etag,revision,next_chunk,chunk_data,mapped_target
		FROM af_data_csv_imports WHERE tenant_id=? AND subject_id=? AND id=? AND status='failed' AND expires_at>` + h.platformNow() +
		" AND revision<100 AND (" + editable + ")"
	err := h.cfg.Engine.DB().QueryRowContext(ctx, h.platformBind(stmt),
		p.TenantID, p.Subject, id).Scan(&repair.SchemaID, &repair.ETag, &repair.Revision, &index, &raw, &targetJSON)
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
	target, err := csvTargetAt(targetJSON, index, repair.SchemaID, repair.ETag)
	if err != nil {
		return repair, err
	}
	repair.SchemaID, repair.ETag = target.SchemaID, target.ETag
	if len(target.Links) > 0 {
		if err := h.cfg.Engine.WithTx(ctx, func(tx *sql.Tx) error { return h.validateCSVLinks(ctx, tx, p, chunks[index], target.Links, true) }); err != nil {
			return repair, err
		}
		repair.Links = target.Links
	}
	for _, row := range chunks[index] {
		repair.ClientKeys = append(repair.ClientKeys, row.ClientKey)
	}
	repair.CanSkipRows = true
	return repair, nil
}

const csvImportStatusSQL = "SELECT id,status,next_chunk,total_chunks,revision,control_revision,error_json,skipped_rows FROM af_data_csv_imports WHERE tenant_id=? AND subject_id=? AND id=?"

func readCSVImport(row *sql.Row) (c.CSVImportStatus, error) {
	var status c.CSVImportStatus
	var raw, skipped []byte
	err := row.Scan(&status.ID, &status.Status, &status.Completed, &status.Total, &status.Revision, &status.ControlRevision, &raw, &skipped)
	if err == nil && len(raw) != 0 {
		err = json.Unmarshal(raw, &status.Error)
	}
	if err == nil && skipped != nil {
		err = json.Unmarshal(skipped, &status.Skipped)
		status.SkippedRows = len(status.Skipped)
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
	if len(input.Links) > 0 && len(input.Links) != len(input.Chunks) {
		return c.CSVImportStatus{}, problem(422, "invalid_import_links", "关联计划须与导入块一一对应")
	}
	for i, chunk := range input.Chunks {
		schema, etag := input.SchemaID, input.ETag
		if input.MultiSource && i > 0 && len(chunk) > 0 {
			schema, etag = chunk[0].SchemaID, chunk[0].SchemaETag
			if !uuidPattern.MatchString(schema) || etag == "" {
				return c.CSVImportStatus{}, problem(422, "invalid_csv_import", "每个导入块都须指定当前目标模型和摘要")
			}
		}
		if err := validateCSVChunk(schema, etag, chunk); err != nil {
			return c.CSVImportStatus{}, err
		}
		if len(input.Links) > 0 {
			if err := validateCSVLinkShape(chunk, input.Links[i]); err != nil {
				return c.CSVImportStatus{}, err
			}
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
		if err := h.lockCSVImportOwner(ctx, tx, p); err != nil {
			return err
		}
		var requestHash string
		hash := digest(input)
		err := tx.QueryRowContext(ctx, h.platformBind("SELECT request_hash FROM af_data_csv_imports WHERE tenant_id=? AND subject_id=? AND id=?"), p.TenantID, p.Subject, id).Scan(&requestHash)
		if err == nil {
			if requestHash != hash {
				return problem(409, "idempotency_conflict", "同一导入键不能代表不同内容")
			}
			job, err = readCSVImport(tx.QueryRowContext(ctx, h.platformBind(csvImportStatusSQL), p.TenantID, p.Subject, id))
			return err
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var pending int
		if err = tx.QueryRowContext(ctx, h.platformBind(`SELECT COUNT(*) FROM af_data_csv_imports
 WHERE tenant_id=? AND subject_id=? AND status IN ('queued','failed','paused','pausing','canceling','expiring')`), p.TenantID, p.Subject).Scan(&pending); err != nil {
			return err
		}
		if pending >= 4 {
			return problem(429, "csv_import_limit", "请处理或取消已有导入任务")
		}
		mapped, err := h.bindCSVTargets(ctx, tx, p, input)
		if err != nil {
			return err
		}
		if len(raw)+len(mapped) > c.MaxDataRequestBytes-1024 {
			return problem(413, "request_too_large", "导入对象与关系超过任务预算")
		}
		expires := "UTC_TIMESTAMP(6)+INTERVAL 24 HOUR"
		if h.platformPostgres() {
			expires = h.platformNow() + " + INTERVAL '24 hours'"
		}
		if _, err = tx.ExecContext(ctx, h.platformBind(`INSERT INTO af_data_csv_imports
 (tenant_id,subject_id,id,schema_id,schema_etag,request_hash,fingerprint,chunk_data,total_chunks,expires_at,mapped_target)
 VALUES (?,?,?,?,?,?,?,?,?,`+expires+`,?)`), p.TenantID, p.Subject, id, input.SchemaID, input.ETag, hash, fingerprint, raw, len(input.Chunks), mapped); err != nil {
			return err
		}
		job = c.CSVImportStatus{ID: id, Status: "queued", Total: len(input.Chunks)}
		return nil
	})
	return job, err
}

func (h *handler) checkCSVImportTarget(ctx context.Context, tx *sql.Tx, p c.Principal, id, etag string) (*mappedCSVTarget, error) {
	if _, err := h.authorize(ctx, p, "instance.create", id); err != nil {
		return nil, err
	}
	current, err := h.current(ctx, p.TenantID, id)
	if err != nil {
		return nil, err
	}
	schema := current.Definition.Schema
	if schema != nil && schema.Abstract {
		return nil, problem(422, "abstract_schema", "抽象模型不能导入实例")
	}
	if current.Definition.ID != id || current.ETag != etag || schema == nil || schema.StorageLayout != "single" || schema.StorageBinding == nil && schema.Mode != "schema_2_db" {
		return nil, problem(409, "invalid_import_schema", "导入需要提交时的当前可写单表 Schema")
	}
	if h.platformPostgres() {
		if err := validatePostgresMutation(current.Definition); err != nil {
			return nil, err
		}
	}
	if err := h.gate(ctx, tx, p, current); err != nil {
		return nil, err
	}
	if schema.StorageBinding == nil {
		return nil, nil
	}
	return h.mappedCSVTarget(ctx, current)
}

func (h *handler) changeCSVImport(ctx context.Context, p c.Principal, id string, correction *c.CSVImportCorrection, cancel bool) (c.CSVImportStatus, error) {
	var job c.CSVImportStatus
	err := h.cfg.Engine.WithTx(ctx, func(tx *sql.Tx) error {
		jobRow := tx.QueryRowContext(ctx, h.platformBind(csvImportStatusSQL+" FOR UPDATE"), p.TenantID, p.Subject, id)
		var err error
		if job, err = readCSVImport(jobRow); err != nil {
			return err
		}
		if cancel {
			if job.Status == "succeeded" || job.Status == "expired" || job.Status == "expiring" {
				return problem(409, "invalid_import_state", "已结束的导入无法取消")
			}
			_, err = tx.ExecContext(ctx, h.platformBind(`UPDATE af_data_csv_imports
 SET status=CASE WHEN mapped_pending='' THEN 'canceled' ELSE 'canceling' END,chunk_data=NULL,error_json=NULL,
 fingerprint='',mapped_target=`+h.csvClearAllLinksSQL()+",retry_at="+h.platformNow()+
				" WHERE tenant_id=? AND subject_id=? AND id=?"), p.TenantID, p.Subject, id)
			if err == nil {
				job, err = readCSVImport(tx.QueryRowContext(ctx, h.platformBind(csvImportStatusSQL), p.TenantID, p.Subject, id))
			}
			return err
		}
		if job.Status != "failed" || job.Error == nil || job.Error.ClientKey == "" && job.Error.Code != "constraint_conflict" ||
			job.Revision != correction.Revision || job.Revision >= 100 {
			return problem(409, "invalid_import_state", "只可修正当前已确认回滚的错误块")
		}
		var schema, etag, fingerprint string
		var raw, targetJSON []byte
		err = tx.QueryRowContext(ctx, h.platformBind(`SELECT schema_id,schema_etag,fingerprint,chunk_data,mapped_target FROM af_data_csv_imports
 WHERE tenant_id=? AND subject_id=? AND id=? AND expires_at>`+h.platformNow()), p.TenantID, p.Subject, id).Scan(&schema, &etag, &fingerprint, &raw, &targetJSON)
		// The job was found above. Its deadline may have passed while waiting for the lock.
		if errors.Is(err, sql.ErrNoRows) {
			return problem(409, "invalid_import_state", "导入任务已过期")
		}
		if err != nil {
			return err
		}
		var chunks [][]c.TransactionOperation
		if err = json.Unmarshal(raw, &chunks); err != nil {
			return err
		}
		index := job.Completed
		if index < 0 || index >= len(chunks) || len(chunks) != job.Total {
			return errors.New("invalid stored CSV repair index")
		}
		target, err := csvTargetAt(targetJSON, index, schema, etag)
		if err != nil {
			return err
		}
		job.Status = "queued"
		if correction.SkipClientKeys != nil {
			if correction.Chunk != nil || correction.Links != nil {
				return problem(422, "invalid_csv_import", "跳过记录与替换失败块须分别提交")
			}
			var skipped []c.CSVImportSkippedRow
			chunks[index], skipped, err = skipCSVRows(index, chunks[index], correction.SkipClientKeys)
			if err != nil {
				return err
			}
			job.Skipped = append(job.Skipped, skipped...)
			job.SkippedRows = len(job.Skipped)
			kept := map[string]bool{}
			for _, row := range chunks[index] {
				kept[row.ClientKey] = true
			}
			links := []c.TransactionLinkCreate{}
			for _, link := range target.Links {
				key := link.Source.ClientKey
				if key == "" {
					key = link.Target.ClientKey
				}
				if kept[key] {
					links = append(links, link)
				}
			}
			if len(target.Links) > 0 {
				targetJSON, err = csvSetChunkLinks(targetJSON, index, chunks, schema, etag, links)
				if err != nil {
					return err
				}
				target.Links = links
			}
			if len(chunks[index]) == 0 {
				job.Completed++
				if job.Completed == job.Total {
					job.Status = "succeeded"
				}
			}
		} else {
			if err := validateCSVChunk(target.SchemaID, target.ETag, correction.Chunk); err != nil {
				return err
			}
			if len(correction.Chunk) != len(chunks[index]) {
				return problem(422, "invalid_csv_import", "修正时须保留本块记录与顺序")
			}
			for i, item := range correction.Chunk {
				if item.ClientKey != chunks[index][i].ClientKey {
					return problem(422, "invalid_csv_import", "修正时须保留本块记录标识与顺序")
				}
			}
			chunks[index] = correction.Chunk
			// Clearing an already empty set must preserve SQL NULL and legacy source identities.
			replaceLinks := correction.Links != nil && (len(target.Links) != 0 || len(*correction.Links) != 0)
			if replaceLinks {
				target.Links = *correction.Links
			}
			if target.Mapped != nil && len(target.Links) > 0 {
				return problem(422, "import_links_unsupported", "来源映射导入暂不支持附带托管关系")
			}
			if err := h.validateCSVLinks(ctx, tx, p, chunks[index], target.Links, true); err != nil {
				return err
			}
			if replaceLinks {
				targetJSON, err = csvSetChunkLinks(targetJSON, index, chunks, schema, etag, target.Links)
				if err != nil {
					return err
				}
			}
		}
		if err := h.checkCSVImportContinuation(ctx, tx, p, target, fingerprint); err != nil {
			return err
		}
		raw, err = json.Marshal(chunks)
		if err != nil {
			return err
		}
		if err := checkCSVRepairBudget(len(raw), targetJSON); err != nil {
			return err
		}
		var skippedJSON []byte
		if job.SkippedRows > 0 {
			skippedJSON, err = json.Marshal(job.Skipped)
			if err != nil {
				return err
			}
		}
		if job.Status == "succeeded" {
			raw, fingerprint = nil, ""
		}
		result, err := tx.ExecContext(ctx, h.platformBind(`UPDATE af_data_csv_imports SET status=?,next_chunk=?,chunk_data=?,fingerprint=?,skipped_rows=?,
 mapped_target=CASE WHEN ? THEN `+h.csvClearAllLinksSQL()+` ELSE ? END,
 revision=revision+1,error_json=NULL,retry_at=`+h.platformNow()+" WHERE tenant_id=? AND subject_id=? AND id=? AND expires_at>"+h.platformNow()),
			job.Status, job.Completed, raw, fingerprint, skippedJSON, job.Status == "succeeded", targetJSON, p.TenantID, p.Subject, id)
		if err != nil {
			return err
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if changed == 0 {
			return problem(409, "invalid_import_state", "导入任务已过期")
		}
		job.Revision++
		job.Error = nil
		return nil
	})
	return job, err
}

func skipCSVRows(index int, chunk []c.TransactionOperation, keys []string) ([]c.TransactionOperation, []c.CSVImportSkippedRow, error) {
	if len(keys) == 0 || len(keys) > len(chunk) {
		return nil, nil, problem(422, "invalid_skip_rows", "请选择当前失败块中的记录")
	}
	selected := make(map[string]bool, len(keys))
	for _, key := range keys {
		if !validWriteKey(key) || selected[key] {
			return nil, nil, problem(422, "invalid_skip_rows", "跳过记录的标识无效或重复")
		}
		selected[key] = true
	}
	var kept []c.TransactionOperation
	var skipped []c.CSVImportSkippedRow
	for _, row := range chunk {
		if selected[row.ClientKey] {
			skipped = append(skipped, c.CSVImportSkippedRow{Chunk: index + 1, ClientKey: row.ClientKey})
			delete(selected, row.ClientKey)
		} else {
			kept = append(kept, row)
		}
	}
	if len(selected) != 0 {
		return nil, nil, problem(422, "invalid_skip_rows", "记录标识不属于当前失败块")
	}
	return kept, skipped, nil
}

func (h *handler) checkCSVImportSession(ctx context.Context, p c.Principal, fingerprint string) error {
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

func (h *handler) processCSVImport(ctx context.Context) error {
	scope, args := queueTenantFilter(h.cfg.ImportAndSnapshotTenantID)
	if err := h.expireCSVImports(ctx, scope, args); err != nil {
		return err
	}
	db := h.cfg.Engine.DB()
	now := h.platformNow()
	postgres := h.platformPostgres()
	queued := "status='queued' AND expires_at>" + now
	plan := "mapped_target"
	var due string
	if postgres {
		// A JSON null is rejected by csvTargetAt. SQL NULL denotes a
		// valid single-model job and must not be conflated with it.
		plan = "CASE WHEN " + pgCSVInvalidTarget + " THEN 'null'::json ELSE mapped_target END"
		// Only the MySQL platform reconciles pending external source receipts.
		queued += " AND mapped_pending=''"
		due = queued
	} else {
		due = "(" + queued + ") OR status IN ('pausing','canceling','expiring')"
	}
	var p c.Principal
	var id, fingerprint, schemaID, schemaETag, pending string
	var raw, target []byte
	var index, total, revision int
	query := `SELECT tenant_id,subject_id,id,fingerprint,chunk_data,next_chunk,total_chunks,revision,` + plan + `,schema_id,schema_etag,mapped_pending
 FROM af_data_csv_imports WHERE retry_at<=` + now + " AND (" + due + ")" + scope + " ORDER BY retry_at,id LIMIT 1"
	err := db.QueryRowContext(ctx, h.platformBind(query), args...).
		Scan(&p.TenantID, &p.Subject, &id, &fingerprint, &raw, &index, &total, &revision, &target, &schemaID, &schemaETag, &pending)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	match := csvStepMatch + " AND " + queued
	key := []any{p.TenantID, p.Subject, id, index, revision}
	fail := func(failure *c.Error) error {
		errorJSON, err := json.Marshal(failure)
		if err != nil {
			return err
		}
		stmt := "UPDATE af_data_csv_imports SET status='failed',error_json=?" + match + " AND mapped_pending=''"
		_, err = db.ExecContext(ctx, h.platformBind(stmt), append([]any{errorJSON}, key...)...)
		return err
	}
	// A malformed queued job must not monopolize the worker. Never mark a
	// pending source receipt as failed before reconciling its outcome.
	corrupt := func() error {
		if pending != "" {
			// Only MySQL can own an unresolved external write. Preserve
			// its intent and give other ready jobs a chance to advance.
			_, retryErr := db.ExecContext(ctx, "UPDATE af_data_csv_imports SET retry_at=UTC_TIMESTAMP(6)+INTERVAL 10 SECOND"+
				csvStepMatch+" AND mapped_pending=? AND status IN ('queued','pausing','canceling','expiring')", append(key, pending)...)
			return errors.Join(errors.New("invalid pending CSV import target"), retryErr)
		}
		return fail(&c.Error{Code: "invalid_csv_import", Message: "无法核对已保存的导入计划，请取消后重新提交"})
	}
	selected, err := csvTargetAt(target, index, schemaID, schemaETag)
	if err != nil || pending != "" && selected.Mapped == nil {
		return corrupt()
	}
	if selected.Mapped != nil && postgres {
		return fail(&c.Error{Code: "mapped_writes_unsupported", Message: "PostgreSQL 平台库暂不支持外部映射写入"})
	}
	var chunks [][]c.TransactionOperation
	valid := json.Unmarshal(raw, &chunks) == nil && len(chunks) == total && index >= 0 && index < total &&
		validateCSVChunk(selected.SchemaID, selected.ETag, chunks[index]) == nil &&
		validateCSVLinkShape(chunks[index], selected.Links) == nil
	if !valid {
		if pending != "" {
			// Cancellation and expiration intentionally discard the upload.
			// A recorded source intent can still be reconciled without it.
			return h.processMappedCSV(ctx, p, id, index, revision, selected, nil)
		}
		return corrupt()
	}
	if selected.Mapped != nil {
		return h.processMappedCSV(ctx, p, id, index, revision, selected, chunks[index])
	}
	guard := func(ctx context.Context) error {
		return h.checkCSVImportSession(ctx, p, fingerprint)
	}
	progress := func(ctx context.Context, tx *sql.Tx) error {
		// Keep next_chunk last so MySQL's left-to-right assignments clear
		// the same link inputs as PostgreSQL's pre-update row.
		stmt := `UPDATE af_data_csv_imports SET
 status=CASE WHEN next_chunk+1=total_chunks THEN 'succeeded' ELSE 'queued' END,
 fingerprint=CASE WHEN next_chunk+1=total_chunks THEN '' ELSE fingerprint END,
 mapped_target=CASE WHEN next_chunk+1=total_chunks THEN ` + h.csvClearAllLinksSQL() + ` ELSE ` + h.csvClearCurrentLinksSQL() + ` END,
 chunk_data=CASE WHEN next_chunk+1=total_chunks THEN NULL ELSE chunk_data END,
 retry_at=` + now + ",next_chunk=next_chunk+1" + match
		result, err := tx.ExecContext(ctx, h.platformBind(stmt), key...)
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
		Links:          selected.Links,
	}
	ctx = context.WithValue(ctx, mutationFingerprintKey{}, fingerprint)
	result, err := h.executeWriteTransactionWithProgress(ctx, p, body, false, guard, progress)
	if err == nil && result.Committed {
		return nil
	}
	if result.Error == nil {
		var detail *apiError
		// PostgreSQL deadlocks and serialization conflicts can reach us as
		// transaction_conflict after the bounded transaction retries.
		if !errors.As(err, &detail) || detail.status >= 500 || detail.status == 429 || postgres && detail.code == "transaction_conflict" {
			delay := "+INTERVAL 10 SECOND"
			if postgres {
				delay = " + INTERVAL '10 seconds'"
			}
			stmt := "UPDATE af_data_csv_imports SET retry_at=" + now + delay + match
			_, retryErr := db.ExecContext(ctx, h.platformBind(stmt), key...)
			return retryErr
		}
		if detail.code == "csv_import_changed" {
			return nil
		}
		result.Error = &c.Error{Code: detail.code, Message: detail.message}
	}
	// Only a terminal rollback receipt exposes an editable record key.
	return fail(result.Error)
}

func (h *handler) expireCSVImports(ctx context.Context, scope string, args []any) error {
	now := h.platformNow()
	clearInputs := "chunk_data=NULL,error_json=NULL,fingerprint='',mapped_target=" + h.csvClearAllLinksSQL() + ",retry_at=" + now
	stmt := "UPDATE af_data_csv_imports SET status=IF(mapped_pending='','expired','expiring')," + clearInputs +
		" WHERE status IN ('queued','failed','pausing','paused') AND expires_at<=" + now + scope + " ORDER BY expires_at LIMIT 16"
	if h.platformPostgres() {
		// The job ID is unique only within a tenant and subject. Lock and
		// update the same bounded set without shadowing the JSON expressions.
		stmt = `WITH expired AS (
			SELECT tenant_id,subject_id,id FROM af_data_csv_imports
			WHERE status IN ('queued','failed','paused') AND mapped_pending='' AND expires_at<=` + now + scope + `
			ORDER BY expires_at,tenant_id,subject_id,id LIMIT 16 FOR UPDATE SKIP LOCKED
		)
		UPDATE af_data_csv_imports SET status='expired',` + clearInputs + `
		WHERE (tenant_id,subject_id,id) IN (SELECT tenant_id,subject_id,id FROM expired)`
	}
	_, err := h.cfg.Engine.DB().ExecContext(ctx, h.platformBind(stmt), args...)
	return err
}
