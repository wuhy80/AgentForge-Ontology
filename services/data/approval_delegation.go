package data

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

const maxApprovalDelegation = 30 * 24 * time.Hour

type approvalDelegation struct {
	Subject string    `json:"subject"`
	Until   time.Time `json:"until"`
}

func (b stageApprovalBinding) delegateActive(now time.Time) bool {
	return b.Delegation != nil && now.Before(b.Delegation.Until)
}

func checkDelegationTime(ctx context.Context, tx *sql.Tx, binding stageApprovalBinding, postgres bool) error {
	if binding.Delegation == nil {
		return problem(409, "delegation_expired", "委托已撤回或到期")
	}
	// Re-read the database clock after the authorization checks. PostgreSQL's
	// transaction timestamp would not advance while the transaction is open.
	var now time.Time
	if err := tx.QueryRowContext(ctx, "SELECT "+managedNow(postgres)).Scan(&now); err != nil {
		return err
	}
	if !binding.delegateActive(now) {
		return problem(409, "delegation_expired", "委托已到期，请刷新待办")
	}
	return nil
}

func (h *handler) checkApprovalVote(ctx context.Context, tx *sql.Tx, tenant string, d c.Definition, record string, binding stageApprovalBinding, owner, actor string) error {
	if err := h.checkApprovalMember(ctx, tx, tenant, d, record, binding, owner); err != nil {
		return err
	}
	if actor != "" && actor != owner {
		return h.checkApprovalRecordAccess(ctx, tx, tenant, actor, d, record)
	}
	return nil
}

func (h *handler) approvalDelegations(w http.ResponseWriter, r *http.Request) {
	p, err := h.principal(r)
	if err != nil {
		writeError(w, err)
		return
	}
	target := inboxReply{SchemaID: r.PathValue("schemaId"), RecordID: r.PathValue("entityId")}
	id := r.PathValue("approvalId")
	if !uuidPattern.MatchString(target.SchemaID) || !uuidPattern.MatchString(target.RecordID) || !uuidPattern.MatchString(id) {
		writeError(w, problem(404, "not_found", "审批不可访问"))
		return
	}
	var input c.ApprovalDelegationRequest
	var until time.Time
	postgres := h.platformPostgres()
	write := r.Method == http.MethodPost
	if write {
		r.Body = http.MaxBytesReader(w, r.Body, 8<<10)
		if err = decode(w, r, &input); err != nil {
			writeError(w, err)
			return
		}
		input.DelegateID, input.IdempotencyKey, input.Note = strings.ToLower(input.DelegateID), strings.ToLower(input.IdempotencyKey), strings.TrimSpace(input.Note)
		if input.Operation == "grant" {
			until, err = time.Parse(time.RFC3339, input.ExpiresAt)
			input.ExpiresAt = until.UTC().Format(time.RFC3339Nano)
		}
		if (input.Operation != "grant" && input.Operation != "revoke") || !uuidPattern.MatchString(input.IdempotencyKey) ||
			input.Note == "" || utf8.RuneCountInString(input.Note) > 500 || (postgres && strings.ContainsRune(input.Note, 0)) ||
			(input.Operation == "grant" && (err != nil || !uuidPattern.MatchString(input.DelegateID))) || (input.Operation == "revoke" && (input.DelegateID != "" || input.ExpiresAt != "")) {
			writeError(w, problem(422, "invalid_delegation", "委托操作、办理人、期限或说明不合法"))
			return
		}
		if r.Header.Get("If-Match") == "" {
			writeError(w, problem(428, "precondition_required", "委托需要当前待办的强ETag"))
			return
		}
	}
	out := c.ApprovalDelegationResult{}
	events := []c.ApprovalDelegationEvent{}
	more := false
	err = h.withReplyTarget(r.Context(), p, target, write, func(tx *sql.Tx, _ c.Decision, d c.Definition) error {
		ctx := r.Context()
		var owner, submitter, state string
		var raw sql.NullString
		var revision int64
		var now time.Time
		lookup := "SELECT assignee,submitted_by,state,lifecycle_binding,revision," + managedNow(postgres) +
			" FROM af_data_record_approvals WHERE " + commentScope + " AND id=?"
		if write {
			lookup += " FOR UPDATE"
		}
		err := tx.QueryRowContext(ctx, managedSQL(lookup, postgres), p.TenantID, d.ID, target.RecordID, id).Scan(&owner, &submitter, &state, &raw, &revision, &now)
		if err == sql.ErrNoRows {
			return problem(404, "not_found", "审批不可访问")
		}
		if err != nil {
			return err
		}
		if !write {
			var participated bool
			const access = "SELECT EXISTS(SELECT 1 FROM af_data_approval_delegations WHERE " + commentScope + " AND approval_id=? AND (delegate_id=? OR actor=?))"
			if err = tx.QueryRowContext(ctx, managedSQL(access, postgres), p.TenantID, d.ID, target.RecordID, id, p.Subject, p.Subject).Scan(&participated); err != nil {
				return err
			}
			if p.Subject != owner && p.Subject != submitter && !participated {
				return problem(404, "not_found", "委托记录不可访问")
			}
			const history = "SELECT id,operation,actor,delegate_id,expires_at,note,created_at FROM af_data_approval_delegations WHERE " + commentScope + " AND approval_id=? ORDER BY created_at DESC,id DESC LIMIT 51"
			rows, err := tx.QueryContext(ctx, managedSQL(history, postgres), p.TenantID, d.ID, target.RecordID, id)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var e c.ApprovalDelegationEvent
				var at, expires time.Time
				if err = rows.Scan(&e.ID, &e.Operation, &e.Actor, &e.DelegateID, &expires, &e.Note, &at); err != nil {
					return err
				}
				if len(events) == 50 {
					more = true
					break
				}
				e.At, e.ExpiresAt = at.UTC().Format(time.RFC3339Nano), expires.UTC().Format(time.RFC3339Nano)
				events = append(events, e)
			}
			return rows.Err()
		}
		if err = h.checkApprovalRecordAccess(ctx, tx, p.TenantID, p.Subject, d, target.RecordID); err != nil {
			return err
		}
		hash := digest(input)
		var oldHash, oldETag, oldActor string
		const receipt = "SELECT request_hash,result_etag,actor FROM af_data_approval_delegations WHERE " + commentScope + " AND approval_id=? AND id=?"
		err = tx.QueryRowContext(ctx, managedSQL(receipt, postgres), p.TenantID, d.ID, target.RecordID, id, input.IdempotencyKey).Scan(&oldHash, &oldETag, &oldActor)
		if err == nil {
			if oldActor != p.Subject {
				return problem(404, "not_found", "委托回执不可访问")
			}
			if oldHash != hash {
				return problem(409, "idempotency_conflict", "此幂等键已用于其他委托操作")
			}
			out = c.ApprovalDelegationResult{ApprovalID: id, ETag: oldETag}
			return nil
		}
		if err != sql.ErrNoRows {
			return err
		}
		if owner != p.Subject {
			return problem(404, "not_found", "仅原办理人可以管理委托")
		}
		if state != "pending" {
			return problem(409, "approval_resolved", "审批已结束，不能改变委托")
		}
		if r.Header.Get("If-Match") != strconv.Quote(approvalETag(p.TenantID, d.ID, target.RecordID, id, owner, state, revision)) {
			return problem(412, "precondition_failed", "待办已改变，请重新读取")
		}
		var binding stageApprovalBinding
		if !raw.Valid || json.Unmarshal([]byte(raw.String), &binding) != nil {
			return problem(422, "delegation_unsupported", "仅支持阶段审批委托")
		}
		stage, _, _, err := readManagedLifecycleStage(ctx, tx, p.TenantID, d.ID, target.RecordID, postgres)
		if err != nil {
			return err
		}
		if d.Schema.Lifecycle == nil {
			return problem(409, "lifecycle_approval_changed", "审批流程已改变")
		}
		current := lifecycleApprovalFor(d.Schema.Lifecycle, stage)
		if stage != binding.StageID || current == nil || !current.SameRouting(binding.LifecycleApproval) {
			return problem(409, "lifecycle_approval_changed", "审批流程已改变")
		}
		delegate := ""
		if input.Operation == "grant" {
			if err = h.checkApprovalMember(ctx, tx, p.TenantID, d, target.RecordID, binding, owner); err != nil {
				return err
			}
			if binding.Delegation != nil {
				return problem(409, "delegation_exists", "请先撤回现有委托")
			}
			if !until.After(now) || until.After(now.Add(maxApprovalDelegation)) || input.DelegateID == owner || input.DelegateID == submitter {
				return problem(422, "invalid_delegation", "委托期限须为未来30天内，且不能委托本人或提交人")
			}
			duplicate, err := h.approvalSeatTaken(ctx, tx, p.TenantID, d.ID, target.RecordID, id, binding.RoundID, input.DelegateID)
			if err != nil {
				return err
			}
			if duplicate {
				return problem(409, "approval_duplicate_assignee", "此人已参与本轮其他审批席位")
			}
			if err = h.checkApprovalRecordAccess(ctx, tx, p.TenantID, input.DelegateID, d, target.RecordID); err != nil {
				return err
			}
			delegate = input.DelegateID
			binding.Delegation = &approvalDelegation{Subject: delegate, Until: until.UTC()}
		} else {
			if binding.Delegation == nil {
				return problem(409, "delegation_missing", "当前没有可以撤回的委托")
			}
			delegate, until = binding.Delegation.Subject, binding.Delegation.Until
			binding.Delegation = nil
		}
		binding.DelegationGuard = true
		encoded, err := json.Marshal(binding)
		if err != nil {
			return err
		}
		const update = "UPDATE af_data_record_approvals SET lifecycle_binding=?,revision=revision+1 WHERE " + commentScope + " AND id=?"
		if _, err = tx.ExecContext(ctx, managedSQL(update, postgres), string(encoded), p.TenantID, d.ID, target.RecordID, id); err != nil {
			return err
		}
		out = c.ApprovalDelegationResult{ApprovalID: id, ETag: approvalETag(p.TenantID, d.ID, target.RecordID, id, owner, state, revision+1)}
		const insert = `INSERT INTO af_data_approval_delegations
			(tenant_id,schema_id,entity_id,approval_id,id,operation,actor,delegate_id,expires_at,note,request_hash,result_etag,created_at)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`
		if _, err = tx.ExecContext(ctx, managedSQL(insert, postgres), p.TenantID, d.ID, target.RecordID, id, input.IdempotencyKey, input.Operation, p.Subject, delegate, until.UTC(), input.Note, hash, out.ETag, now); err != nil {
			return err
		}
		if input.Operation == "grant" {
			if err = h.checkApprovalRecordAccess(ctx, tx, p.TenantID, delegate, d, target.RecordID); err != nil {
				return err
			}
			if err = h.checkApprovalMember(ctx, tx, p.TenantID, d, target.RecordID, binding, owner); err != nil {
				return err
			}
			return checkDelegationTime(ctx, tx, binding, postgres)
		}
		return h.checkApprovalRecordAccess(ctx, tx, p.TenantID, p.Subject, d, target.RecordID)
	})
	if err != nil {
		writeError(w, platformWriteError(err))
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if !write {
		writeJSON(w, 200, map[string]any{"data": events, "hasMore": more})
		return
	}
	w.Header().Set("ETag", strconv.Quote(out.ETag))
	writeJSON(w, 200, out)
}
