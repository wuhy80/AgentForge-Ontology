package metadata

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

const disabledDefinition = "disabled"

func supportsCallableWriteLifecycle(callable *c.Callable) bool {
	return callable != nil && callable.SideEffects == "dataWrite" && len(callable.DataWrite) != 0
}

// Before write scopes were introduced, a dataWrite callable could be published
// as a declaration without a runtime or any granted operations.
func writeDeclarationOnly(callable *c.Callable) bool {
	return callable != nil && (callable.SideEffects == "externalWrite" || callable.SideEffects == "dataWrite") && callable.Runtime == nil &&
		callable.RecordRead == nil && len(callable.DataWrite) == 0
}

func supportsCallableLifecycle(callable *c.Callable) bool {
	return supportsCallableWriteLifecycle(callable) || writeDeclarationOnly(callable) ||
		callable != nil && (callable.SideEffects == "" || callable.SideEffects == "none") && len(callable.DataWrite) == 0
}

func supportsMappedSchemaLifecycle(d c.Definition) bool {
	return d.Kind == c.KindSchema && d.Schema != nil && (d.Schema.Mode == "db_2_schema" || d.Schema.Mode == "schema_2_db") &&
		d.Schema.StorageLayout == "single" && d.Schema.StorageBinding != nil
}

func definitionOnlyLink(d c.Definition) bool {
	return d.Kind == c.KindLink && d.Link != nil && d.Link.StorageBinding == nil
}

func supportsStorageLifecycle(d c.Definition) bool {
	switch d.Kind {
	case c.KindLink:
		if d.Link != nil && d.Link.StorageBinding != nil {
			switch d.Link.StorageBinding.Mode {
			case "managed", "junction", "foreign_key":
				return true
			}
		}
	case c.KindSchema:
		return d.Schema != nil && d.Schema.Mode == "schema_2_db" &&
			d.Schema.StorageLayout == "single" && d.Schema.StorageBinding == nil
	}
	return false
}

func (h *handler) callableLifecycle(operation string, preview bool) endpoint {
	return func(w http.ResponseWriter, r *http.Request, p c.Principal) error {
		ctx := r.Context()
		recoverStorage := operation == "storage-recovery"
		next := disabledDefinition
		if operation == "restore" {
			next = "active"
		}
		if recoverStorage {
			status := r.URL.Query()["status"]
			if len(status) != 1 || (status[0] != "active" && status[0] != disabledDefinition) {
				return problem(422, "invalid_lifecycle_state", "请选择要核对的当前定义状态")
			}
			next = status[0]
		}
		restore := next == "active"
		var storageStatus string
		var result c.CurrentDefinition
		check := func(tx *metadataTx) error {
			statement := "SELECT " + definitionColumns + " FROM af_meta_definitions WHERE tenant_id=? AND id=?"
			if !preview {
				statement += " FOR UPDATE"
			}
			row, err := scanDefinition(tx.QueryRowContext(ctx, statement, p.TenantID, r.PathValue("id")))
			if err != nil {
				return err
			}
			id := row.d.ID
			if err = h.authorize(ctx, p, "definition.publish", id, row.d.Kind); err != nil {
				return err
			}
			if err = h.authorize(ctx, p, "definition.read", id, row.d.Kind); err != nil {
				return err
			}
			if preview {
				var active string
				err := tx.QueryRowContext(ctx, "SELECT publication_id FROM af_meta_tenant_guards WHERE tenant_id=?", p.TenantID).Scan(&active)
				if err != nil && err != sql.ErrNoRows {
					return err
				}
				if active != "" {
					return problem(409, "publication_in_progress", "该租户发布状态已改变，请先读取权威生效状态")
				}
			}
			if row.status == "deleted" {
				return sql.ErrNoRows
			}
			if err = matchHeader(r, row.currentDigest); err != nil {
				return err
			}
			if recoverStorage && row.status != next {
				return problem(409, "lifecycle_state_changed", "定义状态已改变，请重新读取后核对")
			}
			d, err := parseDefinition(row.current)
			if err != nil {
				return err
			}
			callable := d.Action
			if d.Kind == c.KindFunction {
				callable = d.Function
			}
			storedDefinition := supportsStorageLifecycle(d) || supportsMappedSchemaLifecycle(d)
			if recoverStorage && !storedDefinition {
				return problem(422, "unsupported_lifecycle", "只有已绑定存储的单表模型和关系可以核对存储状态")
			}
			if !storedDefinition && !supportsCallableLifecycle(callable) && !definitionOnlyLink(d) && d.Kind != c.KindEnum {
				return problem(422, "unsupported_lifecycle", "当前支持 Enum、托管和映射单表 Schema、仅定义或已绑定的关系及受支持的 Action 和 Function")
			}
			if row.draft.Valid {
				return problem(409, "lifecycle_draft_exists", "请先处理已保存的草稿")
			}
			d, err = resolveEnumReferences(ctx, tx, d)
			if err != nil {
				return err
			}
			if row.status != next || recoverStorage {
				if row.status != "active" && row.status != disabledDefinition {
					return problem(409, "invalid_lifecycle_state", "定义当前状态不可转换")
				}
				if restore {
					if err := validateReferences(ctx, tx, d, nil); err != nil {
						return err
					}
				} else if d.Link != nil && d.Link.Composition {
					if err := checkCompositionRoots(ctx, tx, d, false); err != nil {
						return err
					}
				} else if d.Kind == c.KindEnum || definitionOnlyLink(d) {
					if err := checkDefinitionReferences(ctx, tx, p.TenantID, id); err != nil {
						return err
					}
					if err := h.checkSavedQueryReferences(ctx, p.TenantID, id, d.Kind == c.KindEnum && !preview); err != nil {
						return err
					}
					if definitionOnlyLink(d) {
						if err := h.checkLifecyclePolicy(ctx, tx, d, !preview); err != nil {
							return err
						}
					}
				} else if !storedDefinition {
					var referenced bool
					err = tx.QueryRowContext(ctx, `SELECT
 EXISTS (SELECT 1 FROM af_meta_dependencies WHERE tenant_id=? AND target_id=?) OR
 EXISTS (SELECT 1 FROM af_meta_definitions WHERE tenant_id=? AND kind='action' AND draft_json IS NOT NULL
 AND `+tx.pick(`JSON_UNQUOTE(JSON_EXTRACT(draft_json,'$.action.functionId'))`,
						`draft_json::jsonb #>> '{action,functionId}'`)+`=?) OR
 EXISTS (SELECT 1 FROM af_meta_definitions WHERE tenant_id=? AND kind='schema' AND draft_json IS NOT NULL
 AND `+tx.pick(`JSON_CONTAINS(draft_json, JSON_OBJECT('computeFunctionId', ?), '$.schema.lifecycle.stages')`,
						`(draft_json::jsonb #> '{schema,lifecycle,stages}') @> jsonb_build_array(jsonb_build_object('computeFunctionId',?::text))`)+`)`,
						p.TenantID, id, p.TenantID, id, p.TenantID, id).Scan(&referenced)
					if err != nil {
						return err
					}
					if referenced {
						return problem(409, "definition_in_use", "当前或草稿定义仍引用此定义")
					}
					if err := h.checkLifecyclePolicy(ctx, tx, d, !preview); err != nil {
						return err
					}
				}
			}
			if storedDefinition {
				route := "managed-storage-lifecycle"
				if recoverStorage {
					route = "managed-storage-recovery"
				}
				storageStatus, err = h.checkManagedStorageLifecycle(ctx, tx, d, row.currentDigest, route, restore, preview)
				if err != nil {
					return err
				}
			}
			if callable != nil && !restore && row.status != next {
				// A write invocation claims its durable record before a locking
				// Metadata read. Holding this definition row through the
				// impact check makes a later claim wait until disable commits.
				if err := h.checkCallableExecution(ctx, p.TenantID, id, callableImpactCheck{
					writes: supportsCallableWriteLifecycle(callable), draftTrials: writeDeclarationOnly(callable), preview: preview,
				}); err != nil {
					return err
				}
			}
			if !preview && row.status != next {
				if _, err := tx.ExecContext(ctx, "UPDATE af_meta_definitions SET status=? WHERE tenant_id=? AND id=?", next, p.TenantID, id); err != nil {
					return err
				}
				event := "definition.disabled"
				if restore {
					event = "definition.restored"
				}
				payload, err := json.Marshal(map[string]string{"status": next, "actor": p.Subject, "kind": string(d.Kind), "digest": row.currentDigest})
				if err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO af_meta_outbox (id,tenant_id,event_type,object_id,payload)
					VALUES (?,?,?,?,?)`,
					c.NewID(), p.TenantID, event, id, string(payload)); err != nil {
					return err
				}
			}
			// Keep the retained definition readable to management callers.
			result = c.CurrentDefinition{Definition: d, ETag: row.currentDigest, Status: next}
			return nil
		}
		var err error
		if preview {
			w.Header().Set("Cache-Control", "no-store")
			tx, beginErr := h.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
			if beginErr != nil {
				return beginErr
			}
			defer tx.Rollback()
			err = check(tx)
			if err == nil {
				err = tx.Commit()
			}
		} else {
			err = h.withTenantTx(ctx, p.TenantID, "", check)
		}
		if err != nil {
			return err
		}
		w.Header().Set("ETag", etagHeader(result.ETag))
		if preview {
			reply := c.CallableLifecyclePreview{DefinitionID: result.Definition.ID, TargetStatus: result.Status}
			if recoverStorage {
				reply.StorageStatus = storageStatus
			}
			writeJSON(w, http.StatusOK, reply)
		} else {
			writeJSON(w, http.StatusOK, result)
		}
		return nil
	}
}

func (h *handler) checkLifecyclePolicy(ctx context.Context, tx *metadataTx, d c.Definition, lock bool) error {
	policies := h.cfg.CallablePolicyReferences
	if policies == nil {
		return problem(503, "policy_impact_unavailable", "无法复核定义相关策略")
	}
	referenced, err := policies.HasCallablePolicyReference(ctx, tx.tx, d.TenantID, d.ID, d.Kind, lock)
	if err != nil {
		return err
	}
	if referenced {
		return problem(409, "definition_policy_in_use", "仍有策略引用此定义")
	}
	return nil
}

func (h *handler) checkManagedStorageLifecycle(ctx context.Context, tx *metadataTx, d c.Definition, digest, route string, restore, preview bool) (string, error) {
	if !restore {
		if err := checkDefinitionReferences(ctx, tx, d.TenantID, d.ID); err != nil {
			return "", err
		}
		if err := h.checkLifecyclePolicy(ctx, tx, d, false); err != nil {
			return "", err
		}
	}
	status, err := h.checkManagedStorage(ctx, d, route, c.ManagedLinkLifecycle{Digest: digest, Restore: restore, Preview: preview})
	if err != nil {
		return "", err
	}
	if !restore && !preview {
		// Take the policy lock after draining Data to avoid waiting on a
		// transaction that still needs a live authorization check.
		return status, h.checkLifecyclePolicy(ctx, tx, d, true)
	}
	return status, nil
}

func (h *handler) checkManagedStorage(ctx context.Context, d c.Definition, route string, command c.ManagedLinkLifecycle) (string, error) {
	if h.cfg.DataURL == "" || len(h.cfg.ServiceToken) < 32 {
		return "", problem(503, "link_lifecycle_unavailable", "无法复核定义存储")
	}
	callCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	body, _ := json.Marshal(command)
	req, err := http.NewRequestWithContext(callCtx, http.MethodPost,
		strings.TrimRight(h.cfg.DataURL, "/")+"/internal/definitions/"+url.PathEscape(d.ID)+"/"+route, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+h.cfg.ServiceToken)
	req.Header.Set("X-Tenant-ID", d.TenantID)
	client := *h.client
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	response, err := client.Do(req)
	if err != nil {
		return "", problem(503, "link_lifecycle_unavailable", "定义存储未确认，请重试原操作核对状态")
	}
	defer response.Body.Close()
	if response.StatusCode != 204 {
		failure := lifecycleImpactFailure(response, command.Restore && d.Kind == c.KindLink && d.Link != nil)
		if failure != nil {
			return "", failure
		}
		var conflict c.Error
		if response.StatusCode == 409 && json.NewDecoder(io.LimitReader(response.Body, 1024)).Decode(&conflict) == nil {
			switch conflict.Code {
			case "definition_data_in_use":
				return "", problem(409, conflict.Code, "定义仍有业务数据")
			case "definition_retained_records":
				return "", problem(409, conflict.Code, "定义仍有保留的业务记录")
			case "definition_saved_query_in_use":
				return "", problem(409, conflict.Code, "仍有保存查询引用此定义")
			case "definition_csv_import_in_use":
				return "", problem(409, conflict.Code, "模型仍有未处理的 CSV 导入任务")
			case "definition_stage_compute_in_use":
				return "", problem(409, conflict.Code, "定义仍有未结束的记录阶段计算")
			case "mapping_unavailable":
				return "", problem(409, conflict.Code, "定义存储未就绪或已改变")
			}
		}
		return "", problem(503, "link_lifecycle_unavailable", "无法复核定义存储")
	}
	if route != "managed-storage-recovery" {
		return "", nil
	}
	status := response.Header.Values("X-Ontology-Storage-Status")
	if len(status) != 1 || (status[0] != "ready" && status[0] != "lifecycle_paused") ||
		(!command.Preview && (status[0] == "ready") != command.Restore) {
		return "", problem(503, "storage_status_unavailable", "Data 未确认存储状态，请重新核对")
	}
	return status[0], nil
}

func checkDefinitionReferences(ctx context.Context, tx *metadataTx, tenant, id string) error {
	definitions, err := readImpactSnapshot(ctx, tx, tenant)
	if err != nil {
		return err
	}
	for _, definition := range definitions {
		if len(definition.refs[id]) > 0 {
			return problem(409, "definition_in_use", "当前或草稿定义仍引用此定义")
		}
	}
	return nil
}

func (h *handler) checkSavedQueryReferences(ctx context.Context, tenant, id string, finalEnum bool) error {
	if h.cfg.DataURL == "" || len(h.cfg.ServiceToken) < 32 {
		return problem(503, "saved_query_impact_unavailable", "无法复核保存查询引用")
	}
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(callCtx, http.MethodGet,
		strings.TrimRight(h.cfg.DataURL, "/")+"/internal/definitions/"+url.PathEscape(id)+"/saved-query-impact", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+h.cfg.ServiceToken)
	req.Header.Set("X-Tenant-ID", tenant)
	if finalEnum {
		req.Header.Set("X-Ontology-Enum-Admission", "final")
	}
	client := *h.client
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	response, err := client.Do(req)
	if err != nil {
		return problem(503, "saved_query_impact_unavailable", "无法复核保存查询引用")
	}
	defer response.Body.Close()
	if finalEnum && response.StatusCode == 409 {
		var failure c.Error
		if json.NewDecoder(io.LimitReader(response.Body, 1024)).Decode(&failure) == nil && failure.Code == "saved_query_admission_busy" {
			return problem(409, failure.Code, "保存查询正在变更，请稍后重试")
		}
	}
	if err := lifecycleImpactFailure(response, false); err != nil {
		return err
	}
	var impact struct {
		Referenced           *bool `json:"referenced"`
		EnumAdmissionChecked bool  `json:"enumAdmissionChecked"`
	}
	if response.StatusCode != http.StatusOK {
		return problem(503, "saved_query_impact_unavailable", "无法复核保存查询引用")
	}
	body, err := io.ReadAll(http.MaxBytesReader(nil, response.Body, 1024))
	if err != nil || json.Unmarshal(body, &impact) != nil || impact.Referenced == nil {
		return problem(503, "saved_query_impact_unavailable", "无法复核保存查询引用")
	}
	if *impact.Referenced {
		return problem(409, "definition_saved_query_in_use", "仍有保存查询引用此定义")
	}
	if finalEnum && !impact.EnumAdmissionChecked {
		return problem(503, "saved_query_impact_unavailable", "无法确认保存查询的并发变更")
	}
	return nil
}

func lifecycleImpactFailure(response *http.Response, restoringLink bool) error {
	if response.StatusCode != http.StatusUnprocessableEntity {
		return nil
	}
	var failure c.Error
	if json.NewDecoder(io.LimitReader(response.Body, 1024)).Decode(&failure) != nil {
		return nil
	}
	if restoringLink && failure.Code == compositionOrphansCode {
		return problem(422, compositionOrphansCode, compositionOrphansMessage)
	}
	if failure.Code == "saved_query_impact_budget" {
		return problem(422, failure.Code, "租户保存查询超过影响检查预算，无法确认是否可停用")
	}
	return nil
}
