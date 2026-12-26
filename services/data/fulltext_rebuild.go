package data

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func (h *handler) rebuildSearchIndex(w http.ResponseWriter, r *http.Request) {
	p, err := h.principal(r)
	if err != nil {
		writeError(w, err)
		return
	}
	if h.platformPostgres() {
		writeError(w, problem(422, "search_unavailable", "PostgreSQL 平台暂不支持全文索引、语义检索和知识问答"))
		return
	}
	var input struct{}
	if err = decode(w, r, &input); err != nil {
		writeError(w, err)
		return
	}
	current, err := h.current(r.Context(), p.TenantID, r.PathValue("schemaId"))
	if err != nil {
		writeError(w, err)
		return
	}
	if current.Definition.Schema == nil || current.Definition.Schema.StorageBinding != nil || !hasFulltext(current.Definition.Schema) {
		writeError(w, problem(422, "search_unavailable", "此模型没有可重建的托管全文索引"))
		return
	}
	if r.Header.Get("If-Match") != strconv.Quote(current.ETag) {
		writeError(w, problem(412, "precondition_failed", "重建需要当前模型的强 ETag"))
		return
	}
	decision, err := h.authorize(r.Context(), p, "definition.publish", current.Definition.ID)
	if err != nil {
		writeError(w, err)
		return
	}
	if h.cfg.Engine == nil {
		writeError(w, problem(503, "storage_unavailable", "存储未配置"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	conn, err := h.cfg.Engine.DB().Conn(ctx)
	if err != nil {
		writeError(w, err)
		return
	}
	defer conn.Close()
	restore, err := fulltextSession(ctx, conn)
	if err != nil {
		writeError(w, err)
		return
	}
	defer restore()
	var database string
	if err = conn.QueryRowContext(ctx, "SELECT DATABASE()").Scan(&database); err != nil {
		writeError(w, err)
		return
	}
	lock := "af_schema_" + digest([]string{database, p.TenantID, current.Definition.ID})[:48]
	var acquired sql.NullInt64
	if err = conn.QueryRowContext(ctx, "SELECT GET_LOCK(?,5)", lock).Scan(&acquired); err != nil || !acquired.Valid || acquired.Int64 != 1 {
		writeError(w, problem(409, "search_index_busy", "索引正在重建，请稍后重试"))
		return
	}
	defer func() {
		release, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		var result sql.NullInt64
		_ = conn.QueryRowContext(release, "SELECT RELEASE_LOCK(?)", lock).Scan(&result)
	}()
	pause := func() error {
		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		var status, signature string
		if err = tx.QueryRowContext(ctx, "SELECT status,digest FROM af_data_gates WHERE tenant_id=? AND definition_id=? FOR UPDATE", p.TenantID, current.Definition.ID).Scan(&status, &signature); err != nil {
			return err
		}
		if err = rejectFamilyReservation(ctx, tx, p.TenantID, current.Definition.ID); err != nil {
			return err
		}
		if signature != current.ETag || status != "ready" && status != "reindexing" {
			return problem(409, "mapping_unavailable", "模型存储状态不允许重建")
		}
		if err = verifyTable(ctx, tx, current.Definition); err != nil {
			return problem(409, "physical_schema_changed", "模型物理结构已改变")
		}
		if err = h.recheck(ctx, p, "definition.publish", current.Definition.ID, decision); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE af_data_gates SET status='reindexing' WHERE tenant_id=? AND definition_id=?", p.TenantID, current.Definition.ID); err != nil {
			return err
		}
		return tx.Commit()
	}
	if err = pause(); err != nil {
		writeError(w, err)
		return
	}
	for _, index := range current.Definition.Schema.Indexes {
		if index.Type != "fulltext" {
			continue
		}
		statement := "ALTER TABLE " + quote(tableName(current.Definition.ID)) + " DROP INDEX " + quote(physical("ix_", index.ID)) + ", ADD " + platformIndex(index)
		if _, err = conn.ExecContext(ctx, statement); err != nil {
			writeError(w, problem(503, "search_rebuild_incomplete", "全文索引重建未完成，模型保持暂停；请用原模型 ETag 重试恢复"))
			return
		}
	}
	finish := func() error {
		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err = verifyTable(ctx, tx, current.Definition); err != nil {
			return err
		}
		latest, err := h.current(ctx, p.TenantID, current.Definition.ID)
		if err != nil {
			return err
		}
		if latest.ETag != current.ETag {
			return problem(409, "definition_changed", "重建期间模型定义已改变")
		}
		if err = h.recheck(ctx, p, "definition.publish", current.Definition.ID, decision); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, "UPDATE af_data_gates SET status='ready' WHERE tenant_id=? AND definition_id=? AND digest=? AND status='reindexing'", p.TenantID, current.Definition.ID, current.ETag)
		if err != nil {
			return err
		}
		rows, _ := result.RowsAffected()
		if rows != 1 {
			return fmt.Errorf("search rebuild gate changed")
		}
		payload, _ := json.Marshal(map[string]string{"actor": p.Subject, "schemaId": current.Definition.ID})
		if _, err = tx.ExecContext(ctx, "INSERT INTO af_data_outbox (id,tenant_id,schema_id,entity_id,event_type,payload) VALUES (?,?,?,?,?,?)", c.NewID(), p.TenantID, current.Definition.ID, current.Definition.ID, "search.rebuilt", string(payload)); err != nil {
			return err
		}
		return tx.Commit()
	}
	if err = finish(); err != nil {
		writeError(w, problem(503, "search_rebuild_incomplete", "全文索引验证未完成，模型保持暂停；请用原模型 ETag 重试恢复"))
		return
	}
	writeJSON(w, 200, map[string]string{"schemaId": current.Definition.ID, "status": "ready"})
}
