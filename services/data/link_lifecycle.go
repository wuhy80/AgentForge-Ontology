package data

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"sort"

	"github.com/go-sql-driver/mysql"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func (h *handler) managedLinkLifecycleHTTP(w http.ResponseWriter, r *http.Request) {
	tenant, err := h.internalTenant(r)
	if err != nil {
		writeError(w, err)
		return
	}
	id := r.PathValue("id")
	var command c.ManagedLinkLifecycle
	if err = decode(w, r, &command); err != nil {
		writeError(w, err)
		return
	}
	if !uuidPattern.MatchString(id) || len(command.Digest) != 64 {
		writeError(w, problem(422, "invalid_lifecycle", "定义标识或摘要无效"))
		return
	}
	deletionCheck := r.Pattern == "POST /internal/definitions/{id}/managed-storage-delete-check"
	if deletionCheck && command.Restore {
		writeError(w, problem(422, "invalid_lifecycle", "删除检查不能请求恢复"))
		return
	}
	ctx := r.Context()
	postgres := h.platformPostgres()
	var storageStatus string
	check := func(tx *sql.Tx) error {
		statement := "SELECT definition,digest,status FROM af_data_gates WHERE tenant_id=? AND definition_id=?"
		if !command.Preview {
			var candidate []byte
			if e := tx.QueryRowContext(ctx, h.platformBind("SELECT definition FROM af_data_gates WHERE tenant_id=? AND definition_id=? AND digest=?"), tenant, id, command.Digest).Scan(&candidate); e == nil {
				var d c.Definition
				if json.Unmarshal(candidate, &d) != nil || d.ID != id || d.TenantID != tenant {
					return problem(409, "mapping_unavailable", "定义存储无法核对")
				}
				if e = lockPlatformOwnerTarget(ctx, tx, d, postgres); e != nil {
					return e
				}
			} else if e == sql.ErrNoRows {
				return problem(409, "mapping_unavailable", "定义存储未就绪或已改变")
			} else {
				return e
			}
			statement += " FOR UPDATE"
		}
		var raw, digest, status string
		err := tx.QueryRowContext(ctx, h.platformBind(statement), tenant, id).Scan(&raw, &digest, &status)
		if err == nil {
			if reserved := rejectPlatformFamilyReservation(ctx, tx, tenant, id, postgres); reserved != nil {
				return reserved
			}
		}
		if err == sql.ErrNoRows || err == nil && (digest != command.Digest || status != "ready" && status != "lifecycle_paused") {
			return problem(409, "mapping_unavailable", "定义存储未就绪或已改变")
		}
		if err != nil {
			return err
		}
		if deletionCheck && status != "lifecycle_paused" {
			return problem(409, "mapping_unavailable", "删除检查要求存储已停用")
		}
		var definition c.Definition
		if err := json.Unmarshal([]byte(raw), &definition); err != nil {
			return err
		}
		link := definition.Kind == c.KindLink && definition.Link != nil && definition.Link.StorageBinding != nil && definition.Link.StorageBinding.Mode == "managed"
		mappedLink := definition.Kind == c.KindLink && definition.Link != nil && definition.Link.StorageBinding != nil &&
			(definition.Link.StorageBinding.Mode == "junction" || definition.Link.StorageBinding.Mode == "foreign_key")
		schema := definition.Kind == c.KindSchema && definition.Schema != nil && definition.Schema.Mode == "schema_2_db" &&
			definition.Schema.StorageLayout == "single" && definition.Schema.StorageBinding == nil
		mappedSchema := definition.Kind == c.KindSchema && definition.Schema != nil && (definition.Schema.Mode == "db_2_schema" || definition.Schema.Mode == "schema_2_db") &&
			definition.Schema.StorageLayout == "single" && definition.Schema.StorageBinding != nil
		if definition.ID != id || definition.TenantID != tenant || (!link && !schema && !mappedLink && !mappedSchema) || postgres && mappedLink {
			return problem(422, "unsupported_lifecycle", "定义存储不支持当前生命周期操作")
		}
		var hasData bool
		if mappedLink {
			// Only the Link gate changes. Taking endpoint locks after the Link
			// gate would reverse the normal relation-operation lock order.
			plan, err := h.planLink(ctx, definition)
			if err != nil {
				return problem(409, "mapping_unavailable", "无法复核映射关系的物理结构")
			}
			defer plan.close()
			if !command.Restore {
				var impact c.StorageDefinitionImpact
				if err := plan.mappedStorageImpact(ctx, tenant, &impact); err != nil {
					return problem(409, "mapping_unavailable", "无法复核映射关系的存量")
				}
				hasData = impact.HasData
			}
		} else if mappedSchema {
			var impact *c.StorageDefinitionImpact
			if !command.Restore {
				impact = &c.StorageDefinitionImpact{}
			}
			if err := h.checkMappedSchemaStorage(ctx, tenant, c.CurrentDefinition{Definition: definition, ETag: digest}, impact); err != nil {
				return problem(409, "mapping_unavailable", "无法复核映射对象的结构或存量")
			}
			hasData = impact != nil && impact.HasData
		} else {
			table := tableName(id)
			verify := func() error { return verifyTable(ctx, tx, definition) }
			if link {
				table = linkTableName(id)
				verify = func() error { return verifyLinkTable(ctx, tx, definition) }
			}
			if postgres {
				verify = func() error {
					spec, err := postgresManagedTable(definition)
					if err != nil {
						return err
					}
					return verifyPostgresManagedTable(ctx, tx, spec)
				}
			}
			lookup := "SELECT EXISTS(SELECT 1 FROM " + quote(table) + " WHERE tenant_id=?)"
			if err := tx.QueryRowContext(ctx, h.managedSQL(lookup), tenant).Scan(&hasData); err != nil {
				var mysqlErr *mysql.MySQLError
				if errors.As(err, &mysqlErr) && (mysqlErr.Number == 1146 || mysqlErr.Number == 1054) || postgres && (postgresErrorCode(err) == "42P01" || postgresErrorCode(err) == "42703") {
					return problem(409, "mapping_unavailable", "物理结构无法确认")
				}
				return err
			}
			if err := verify(); err != nil {
				return problem(409, "mapping_unavailable", "物理结构无法确认")
			}
			if link && definition.Link.Composition && !deletionCheck {
				if err := validatePlatformOwnerChange(ctx, tx, definition, !command.Restore, command.Preview, postgres); err != nil {
					return err
				}
			}
			if link && (command.Restore || definition.Link.Composition) {
				if err := checkPlatformTopology(ctx, tx, definition, "", nil, !command.Preview, postgres); err != nil {
					return err
				}
			}
		}
		next := "ready"
		if !command.Restore {
			if hasData {
				return problem(409, "definition_data_in_use", "定义仍有实例")
			}
			if schema || mappedSchema {
				var pending bool
				inPlan := "JSON_CONTAINS(JSON_EXTRACT(mapped_target,'$.chunks'),JSON_OBJECT('schemaId',?))"
				if postgres {
					// A damaged plan can hide a secondary model. Keep admission closed
					// for this tenant until its job is resolved or its inputs expire.
					inPlan = "CASE WHEN " + pgCSVInvalidTarget + " THEN TRUE ELSE " + pgCSVTargetContainsSchema + " END"
				}
				query := `SELECT EXISTS(SELECT 1 FROM af_data_csv_imports
					WHERE tenant_id=? AND (schema_id=? OR ` + inPlan + `)
					AND (mapped_pending<>'' OR (status IN ('queued','failed','paused','pausing') AND expires_at>` + h.platformNow() + ")))"
				if err := tx.QueryRowContext(ctx, h.platformBind(query), tenant, id, id).Scan(&pending); err != nil {
					return err
				}
				if pending {
					return problem(409, "definition_csv_import_in_use", "模型仍有未处理的 CSV 导入任务")
				}
			}
			if schema || link {
				var pending bool
				scope := "o.schema_id=?"
				args := []any{tenant, id}
				if link {
					// A damaged relation event cannot identify which Link it occupies.
					// Restrict that uncertainty to events on this Link's endpoint models.
					scope = `o.schema_id IN (?,?) AND o.event_type IN (?,?) AND
 CASE WHEN JSON_VALID(o.payload) THEN
 COALESCE(JSON_UNQUOTE(JSON_EXTRACT(o.payload,'$.linkId')) NOT REGEXP ?
 OR JSON_UNQUOTE(JSON_EXTRACT(o.payload,'$.linkId'))=?,TRUE) ELSE TRUE END`
					if postgres {
						scope = `o.schema_id IN (?,?) AND o.event_type IN (?,?) AND
 CASE WHEN pg_input_is_valid(o.payload,'jsonb') THEN
 COALESCE((o.payload::jsonb->>'linkId') COLLATE "C" !~ ?
 OR (o.payload::jsonb->>'linkId')=?,TRUE) ELSE TRUE END`
					}
					args = []any{tenant, definition.Link.SourceSchemaID, definition.Link.TargetSchemaID, c.LifecycleLinkCreated, c.LifecycleLinkDeleted, uuidPattern.String(), id}
				}
				if err := tx.QueryRowContext(ctx, h.platformBind(`SELECT EXISTS(SELECT 1 FROM af_data_lifecycle_computations q
 JOIN af_data_outbox o ON o.id=q.id WHERE o.tenant_id=? AND q.status NOT IN ('succeeded','failed','timed_out','canceled','interrupted')
 AND `+scope+")"), args...).Scan(&pending); err != nil {
					return err
				}
				if pending {
					return problem(409, "definition_stage_compute_in_use", "定义仍有未结束的记录阶段计算")
				}
			}
			if deletionCheck && (schema || mappedSchema) {
				for _, table := range []string{
					"af_data_property_files", "af_data_record_comments", "af_data_comment_reply_reads", "af_data_record_follows",
					"af_data_record_notices", "af_data_record_approvals", "af_data_record_lifecycles",
					"af_data_record_lifecycle_runs",
				} {
					var retained bool
					if err := tx.QueryRowContext(ctx, h.platformBind("SELECT EXISTS(SELECT 1 FROM "+table+" WHERE tenant_id=? AND schema_id=?)"), tenant, id).Scan(&retained); err != nil {
						return err
					}
					if retained {
						return problem(409, "definition_retained_records", "定义仍有保留的业务记录")
					}
				}
			}
			impact, err := h.savedQueryImpact(ctx, tx, tenant, id, false)
			if err != nil {
				return err
			}
			if impact.Referenced {
				return problem(409, "definition_saved_query_in_use", "仍有保存查询引用此定义")
			}
			next = "lifecycle_paused"
		}
		if !deletionCheck && !command.Preview && status != next {
			_, err = tx.ExecContext(ctx, h.platformBind("UPDATE af_data_gates SET status=? WHERE tenant_id=? AND definition_id=?"), next, tenant, id)
		}
		storageStatus = status
		if !command.Preview && !deletionCheck {
			storageStatus = next
		}
		return err
	}
	if command.Preview {
		w.Header().Set("Cache-Control", "no-store")
		tx, beginErr := h.cfg.Engine.DB().BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted, ReadOnly: true})
		if beginErr != nil {
			writeError(w, beginErr)
			return
		}
		defer tx.Rollback()
		err = check(tx)
		if err == nil {
			err = tx.Commit()
		}
	} else {
		err = h.cfg.Engine.WithTx(ctx, check)
	}
	if err != nil {
		writeError(w, err)
		return
	}
	if r.Pattern == "POST /internal/definitions/{id}/managed-storage-recovery" {
		w.Header().Set("X-Ontology-Storage-Status", storageStatus)
	}
	w.WriteHeader(204)
}

func (h *handler) lockSavedQueryDefinitions(r *http.Request, tx *sql.Tx, tenant string, q c.QuerySpec) error {
	return h.lockSavedQueryDefinitionIDs(r, tx, tenant, savedQueryDefinitionIDs(q))
}

func savedQueryDefinitionIDs(q c.QuerySpec) []string {
	ids := []string{q.From.SchemaID}
	if q.Relation != nil {
		ids = append(ids, q.Relation.LinkID)
		if q.Relation.NeighborSchemaID != "" {
			ids = append(ids, q.Relation.NeighborSchemaID)
		}
	}
	if q.Rows != nil {
		for _, node := range q.Rows.Nodes {
			ids = append(ids, node.SchemaID)
		}
		for _, join := range q.Rows.Joins {
			ids = append(ids, join.LinkID)
		}
	}
	return ids
}

func (h *handler) lockSavedQueryDefinitionIDs(r *http.Request, tx *sql.Tx, tenant string, ids []string) error {
	sort.Strings(ids)
	previous := ""
	for _, id := range ids {
		if id == previous {
			continue
		}
		previous = id
		var status string
		err := tx.QueryRowContext(r.Context(), h.platformBind("SELECT status FROM af_data_gates WHERE tenant_id=? AND definition_id=? FOR UPDATE"), tenant, id).Scan(&status)
		if err == sql.ErrNoRows || err == nil && status != "ready" {
			return problem(409, "mapping_unavailable", "保存查询引用的定义存储未就绪")
		}
		if err != nil {
			return err
		}
		if _, err := h.current(r.Context(), tenant, id); err != nil {
			return err
		}
	}
	return nil
}
