package data

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

// The confirmation carries only versioned identities and the scope digest.
// Domain separation prevents a page cursor from serving as confirmation.
// Never store the token, cookie or session fingerprint in the receipt.
func (h *handler) cascadeMAC(p c.Principal, session, payload string) string {
	mac := hmac.New(sha256.New, []byte(h.cfg.CursorSecret))
	input, _ := json.Marshal([]string{"ontology/cascade-delete/1", p.TenantID, p.Subject, session, payload})
	mac.Write(input)
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (h *handler) signCascade(p c.Principal, session string, plan cascadePlan) (string, error) {
	raw, err := json.Marshal(plan)
	if err != nil {
		return "", err
	}
	payload := base64.RawURLEncoding.EncodeToString(raw)
	return payload + "." + h.cascadeMAC(p, session, payload), nil
}

const maxCascadeConfirmation = 64 << 10

func (h *handler) parseCascade(p c.Principal, session, token string, root c.CascadeDeleteNode, etag string) (cascadePlan, error) {
	return h.parseCascadeMode(p, session, token, root, etag, false)
}

func (h *handler) parseCascadeMode(p c.Principal, session, token string, root c.CascadeDeleteNode, etag string, batch bool) (cascadePlan, error) {
	var plan cascadePlan
	invalid := problem(422, "invalid_cascade_confirmation", "级联删除确认无效，请重新预览")
	if len(token) > maxCascadeConfirmation {
		return plan, invalid
	}
	payload, sig, ok := strings.Cut(token, ".")
	if !ok || !hmac.Equal([]byte(sig), []byte(h.cascadeMAC(p, session, payload))) {
		return plan, invalid
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil || json.Unmarshal(raw, &plan) != nil || plan.Batch != batch ||
		len(plan.Nodes) < 2 || len(plan.Nodes) > c.MaxCascadeBatchTreeObjects ||
		batch != (len(plan.Nodes) > c.MaxCascadeAtomicObjects) ||
		len(plan.Objects) != len(plan.Nodes) || len(plan.Edges) != len(plan.Nodes)-1 || plan.Nodes[0] != root || plan.Scope == "" {
		return plan, invalid
	}
	if plan.Objects[0] != etag {
		return plan, problem(412, "precondition_failed", "整体版本与预览不一致")
	}
	return plan, nil
}

func (h *handler) cascadeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	p, err := h.principal(r)
	if err != nil {
		writeError(w, err)
		return
	}
	session := computeFingerprint(r)
	if session == "" {
		writeError(w, problem(403, "browser_session_required", "级联删除需要登录会话"))
		return
	}
	if h.cfg.Engine == nil || len(h.cfg.CursorSecret) < 32 || h.cfg.SessionChecker == nil {
		writeError(w, problem(503, "cascade_unavailable", "级联删除暂不可用"))
		return
	}
	root := c.CascadeDeleteNode{SchemaID: r.PathValue("schemaId"), ID: strings.ToLower(r.PathValue("entityId"))}
	if !uuidPattern.MatchString(root.SchemaID) || !uuidPattern.MatchString(root.ID) || r.URL.RawQuery != "" {
		writeError(w, problem(422, "invalid_cascade", "请指定有效的整体模型与记录"))
		return
	}
	etag, err := mutationETag(r.Header.Get("If-Match"))
	if err != nil || len(r.Header.Values("If-Match")) != 1 {
		writeError(w, problem(428, "precondition_required", "需要整体记录的单个强 If-Match"))
		return
	}
	ctx, cancel := context.WithTimeout(mutationContext(r), dataRequestTimeout)
	defer cancel()
	batch := strings.Contains(r.Pattern, "/cascade-delete/batch")
	if strings.HasSuffix(r.Pattern, "/preview") {
		var body *struct{}
		if err = decode(w, r, &body); err != nil {
			writeError(w, err)
			return
		}
		if body == nil {
			writeError(w, problem(422, "invalid_cascade", "预览需要空对象"))
			return
		}
		preview, err := h.previewCascadeMode(ctx, p, session, root, etag, batch)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, 200, preview)
		return
	}
	var body c.CascadeDeleteRequest
	if err = decode(w, r, &body); err != nil {
		writeError(w, err)
		return
	}
	if !validWriteKey(body.IdempotencyKey) {
		writeError(w, problem(422, "invalid_cascade", "需要级联删除幂等键"))
		return
	}
	plan, err := h.parseCascadeMode(p, session, body.Confirmation, root, etag, batch)
	if err != nil {
		writeError(w, err)
		return
	}
	result, err := h.executeCascade(ctx, p, session, body, plan, strings.HasSuffix(r.Pattern, "/status"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, 200, result)
}

// A breadth-first prefix always contains the parent of every retained part.
// Keep all gates and authorization checks on the complete signed tree. Only
// the mutation and receipt operations use the suffix and its incoming edges.
func (a cascadeAccess) cascadeWrites(batch bool) (cascadeAccess, error) {
	n := len(a.operations)
	if n < 2 || len(a.links) != n-1 || batch != (n > c.MaxCascadeAtomicObjects) || n > c.MaxCascadeBatchTreeObjects {
		return cascadeAccess{}, cascadeBudget()
	}
	if batch {
		a.operations = a.operations[c.MaxCascadeAtomicObjects:]
		a.links = a.links[c.MaxCascadeAtomicObjects-1:]
	}
	if len(a.operations)+len(a.links) > c.MaxBulkWriteItems {
		return cascadeAccess{}, cascadeBudget()
	}
	return a, nil
}

// Translate PostgreSQL statement conflicts only after the callback has
// decided whether a failure can be recorded. Commit errors remain uncertain.
func (h *handler) withCascadeTx(ctx context.Context, apply func(*sql.Tx) error) error {
	if !h.platformPostgres() {
		return h.cfg.Engine.WithTx(ctx, apply)
	}
	return h.cfg.Engine.WithTx(ctx, func(tx *sql.Tx) error {
		return platformWriteError(apply(tx))
	})
}

func (h *handler) executeCascade(ctx context.Context, p c.Principal, session string, body c.CascadeDeleteRequest, plan cascadePlan, lookup bool) (c.CascadeDeleteResult, error) {
	var result c.CascadeDeleteResult
	access, scope, err := h.cascadeAccess(ctx, p, plan)
	if err != nil {
		return result, err
	}
	if scope != plan.Scope {
		return result, cascadeChanged()
	}
	writes, err := access.cascadeWrites(plan.Batch)
	if err != nil {
		return result, err
	}
	key := "cascade:" + digest(body.IdempotencyKey)
	hash := digest([]string{"cascade-delete", body.Confirmation})
	postgres := h.platformPostgres()
	err = h.withCascadeTx(ctx, func(tx *sql.Tx) error {
		raw, found, err := h.lockTransactionReceipt(ctx, tx, p, key, hash, !lookup)
		if err != nil {
			return err
		}
		if err = h.cascadeGates(ctx, tx, p, access, lookup || found); err != nil {
			return err
		}
		var saved transactionSaved
		switch {
		case found:
			if json.Unmarshal([]byte(raw), &saved) != nil || len(saved.Links) != 0 {
				return problem(500, "idempotency_corrupt", "无法核对级联删除回执")
			}
			replay, err := h.replayWriteTransaction(ctx, tx, p, writes.operations, saved)
			if err != nil {
				return err
			}
			if replay.Committed {
				if _, err = replayTransactionLinkDeletes(ctx, tx, p, writes.links, saved); err != nil {
					return err
				}
				if err = writes.checkHistoricalParts(ctx, tx, p, saved); err != nil {
					return err
				}
			}
			result.Replayed = true
		case lookup:
			result.Status = "not_found"
			return h.cascadeRecheck(ctx, p, session, access)
		default:
			if plan.Expires <= time.Now().Unix() {
				return problem(409, "cascade_expired", "级联删除确认已过期，请重新预览")
			}
			writeCtx := ctx
			if !postgres && len(plan.Nodes) > 1 {
				writeCtx = withWriteStatements(ctx, tx)
			}
			inspected, err := inspectCascade(writeCtx, tx, p, access, plan, plan.Objects[0])
			if err != nil {
				return err
			}
			if digest(inspected) != digest(plan) {
				return cascadeChanged()
			}
			if _, err = tx.ExecContext(ctx, "SAVEPOINT cascade_writes"); err != nil {
				return err
			}
			saved = transactionSaved{Status: "committed", Items: make([]mutationSaved, len(writes.operations))}
			_, err = applyTransactionLinkDeletes(writeCtx, tx, p, writes.links, &saved)
			if err == nil {
				_, err = h.applyWriteTransaction(writeCtx, tx, p, writes.operations, &saved)
			}
			// Map only deterministic SQL constraints before classifying failures.
			// Deadlocks and serialization errors must abort the entire transaction.
			if postgres && err != nil {
				switch postgresErrorCode(err) {
				case "23503", "23505":
					err = managedMutationError(err)
				}
			}
			if err == nil {
				err = checkPlatformFinalOwners(ctx, tx, p.TenantID, &saved, writes.links, postgres)
			}
			if err != nil {
				failure, safe := transactionFailure(err)
				if !safe {
					return err
				}
				if _, rollbackErr := tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT cascade_writes"); rollbackErr != nil {
					return rollbackErr
				}
				saved = transactionSaved{Status: "failed", Error: failure}
			}
			if postgres {
				if _, err = tx.ExecContext(ctx, "RELEASE SAVEPOINT cascade_writes"); err != nil {
					return err
				}
			}
			if err = h.saveTransactionReceipt(ctx, tx, p, key, hash, saved); err != nil {
				return err
			}
		}
		if err = h.cascadeRecheck(ctx, p, session, access); err != nil {
			return err
		}
		if !found && plan.Expires <= time.Now().Unix() {
			return problem(409, "cascade_expired", "级联删除确认已过期，请重新预览")
		}
		result.Status, result.Error = saved.Status, saved.Error
		result.Committed = saved.Status == "committed"
		if result.Committed {
			result.ObjectCount, result.LinkCount = len(writes.operations), len(writes.links)
			result.RemainingObjectCount = len(plan.Nodes) - result.ObjectCount
		}
		return nil
	})
	if postgres && err != nil {
		return c.CascadeDeleteResult{}, err
	}
	return result, err
}
