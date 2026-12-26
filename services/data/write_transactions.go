package data

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"

	"github.com/go-sql-driver/mysql"
	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

type preparedTransactionOperation struct {
	current   c.CurrentDefinition
	request   mutationRequest
	decisions mutationDecisions
	command   mutationCommand
	valueRefs map[string]c.TransactionResultReference
}

// Only complete terminal receipts are committed. A temporary claim stays in
// the same transaction and is never independently visible or recoverable.
type transactionSaved struct {
	Status      string                 `json:"status"`
	Items       []mutationSaved        `json:"items,omitempty"`
	Links       []transactionSavedLink `json:"links,omitempty"`
	LinkDeletes []transactionSavedLink `json:"linkDeletes,omitempty"`
	Error       *c.Error               `json:"error,omitempty"`
}

func (h *handler) writeTransactionHTTP(lookup bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, err := h.principal(r)
		if err != nil {
			writeError(w, err)
			return
		}
		var body c.WriteTransactionRequest
		if err = decode(w, r, &body); err != nil {
			writeError(w, err)
			return
		}
		if len(r.Header.Values("If-Match")) != 0 {
			writeError(w, problem(422, "invalid_transaction", "事务并发条件必须逐项提供"))
			return
		}
		if strings.HasPrefix(body.IdempotencyKey, "csv-job:") {
			writeError(w, problem(422, "invalid_transaction", "该幂等键前缀保留给导入任务"))
			return
		}
		result, err := h.executeWriteTransaction(mutationContext(r), p, body, lookup)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, result)
	}
}

func (h *handler) executeWriteTransaction(ctx context.Context, p c.Principal, body c.WriteTransactionRequest, lookup bool) (c.WriteTransactionResult, error) {
	return h.executeGuardedWriteTransaction(ctx, p, body, lookup, nil)
}

// guard revalidates the original session and callable identity immediately
// before business commit. It never supplies or expands the user's authority.
func (h *handler) executeGuardedWriteTransaction(ctx context.Context, p c.Principal, body c.WriteTransactionRequest, lookup bool, guard func(context.Context) error) (c.WriteTransactionResult, error) {
	return h.executeWriteTransactionWithProgress(ctx, p, body, lookup, guard, nil)
}

func (h *handler) executeWriteTransactionWithProgress(ctx context.Context, p c.Principal, body c.WriteTransactionRequest, lookup bool, guard func(context.Context) error, progress func(context.Context, *sql.Tx) error) (c.WriteTransactionResult, error) {
	ctx, cancel := context.WithTimeout(ctx, dataRequestTimeout)
	defer cancel()
	if p.TenantID == "" || len(p.TenantID) > 128 || p.Subject == "" || len(p.Subject) > 255 {
		return c.WriteTransactionResult{}, problem(401, "unauthorized", "需要可信身份和租户")
	}
	if !validWriteKey(body.IdempotencyKey) || len(body.Operations)+len(body.Links)+len(body.LinkDeletes) < 1 || len(body.Operations)+len(body.Links)+len(body.LinkDeletes) > c.MaxBulkWriteItems {
		return c.WriteTransactionResult{}, problem(422, "invalid_transaction", "事务需要整笔幂等键及 1..100 项操作")
	}
	budget := jsonBudget{remaining: c.MaxDataRequestBytes}
	if err := budget.add(body); err != nil {
		return c.WriteTransactionResult{}, problem(413, "request_too_large", "Data 请求体不能超过 8 MiB")
	}
	if guard != nil {
		if err := guard(ctx); err != nil {
			return c.WriteTransactionResult{}, err
		}
	}
	operations, schemas, err := h.prepareWriteTransaction(ctx, p, body)
	var links []preparedTransactionLink
	if err == nil {
		links, schemas, err = h.prepareTransactionLinks(ctx, p, body, operations, schemas)
	}
	if err == nil && h.platformPostgres() {
		// Validate all referenced models, including endpoints with no object write.
		for _, model := range schemas {
			if err = validatePostgresMutation(model.Definition); err != nil {
				break
			}
		}
	}
	if err != nil {
		if failure, safe := transactionFailure(err); safe {
			return h.recoverRejectedWriteTransaction(ctx, p, body, failure, err, lookup)
		}
		return c.WriteTransactionResult{}, err
	}
	if h.cfg.Engine == nil {
		return c.WriteTransactionResult{}, problem(503, "storage_unavailable", "数据存储未配置")
	}
	recheck := func(ctx context.Context) error {
		if err := h.recheckWriteTransaction(ctx, p, operations, nil); err != nil {
			return err
		}
		if err := h.recheckTransactionLinks(ctx, p, links); err != nil {
			return err
		}
		if guard != nil {
			return guard(ctx)
		}
		return nil
	}
	hash := digest(body)
	for attempt := 0; attempt < 3; attempt++ {
		result := c.WriteTransactionResult{Atomic: true, Results: []c.WriteResult{}}
		var callbackErr error
		err = h.cfg.Engine.WithTx(ctx, func(tx *sql.Tx) (txErr error) {
			defer func() { callbackErr = txErr }()
			raw, found, receiptErr := h.lockTransactionReceipt(ctx, tx, p, body.IdempotencyKey, hash, !lookup)
			if receiptErr != nil {
				return receiptErr
			}
			if lookup && !found {
				result.Status = "not_found"
				return recheck(ctx)
			}
			// Every managed write already participates in these gates. Sorting
			// across schemas gives mixed transactions the same admission order.
			for _, current := range schemas {
				if txErr = h.gate(ctx, tx, p, current); txErr != nil {
					return txErr
				}
			}
			for _, current := range transactionLinkGates(links) {
				if txErr = h.gate(ctx, tx, p, current); txErr != nil {
					return txErr
				}
			}
			var receipt transactionSaved
			if found && json.Unmarshal([]byte(raw), &receipt) != nil {
				return problem(500, "idempotency_corrupt", "无法核对原事务结果")
			}
			// A failed receipt contains no historical rows. Recovering it must
			// still work if its original context was removed or is now hidden.
			if !found || receipt.Status != "failed" {
				if txErr = checkTransactionContexts(ctx, tx, p, links); txErr != nil {
					return txErr
				}
			}
			if found {
				result, txErr = h.replayWriteTransaction(ctx, tx, p, operations, receipt)
				if txErr == nil && result.Committed {
					result.LinkResults, txErr = replayTransactionLinks(ctx, tx, p, links, receipt)
				}
				if txErr == nil && result.Committed {
					result.LinkDeleteResults, txErr = replayTransactionLinkDeletes(ctx, tx, p, links, receipt)
				}
				if txErr != nil {
					return txErr
				}
				if _, txErr = encodeBudgetedJSON(result); txErr != nil {
					return txErr
				}
				return recheck(ctx)
			}
			if _, txErr = tx.ExecContext(ctx, "SAVEPOINT af_transaction_writes"); txErr != nil {
				return txErr
			}
			saved := transactionSaved{Status: "committed", Items: make([]mutationSaved, len(operations))}
			writeCtx := ctx
			if !h.platformPostgres() && len(operations)+len(links) > 1 {
				writeCtx = withWriteStatements(ctx, tx)
			}
			deleted, deleteErr := applyTransactionLinkDeletes(writeCtx, tx, p, links, &saved)
			txErr = deleteErr
			if txErr == nil {
				result, txErr = h.applyWriteTransaction(writeCtx, tx, p, operations, &saved)
				if h.platformPostgres() && postgresErrorCode(txErr) == "23503" {
					txErr = managedMutationError(txErr)
				}
			}
			result.LinkDeleteResults = deleted
			if txErr == nil {
				result.LinkResults, txErr = applyTransactionLinks(writeCtx, tx, p, links, &saved)
				if h.platformPostgres() && postgresErrorCode(txErr) == "23503" {
					txErr = problem(409, "link_endpoint_conflict", "关系端点已改变或不存在，请重新读取")
				}
			}
			// Only map constraints during the write phase. A deadlock or a
			// serialization failure must abort and retry the whole transaction.
			if h.platformPostgres() && postgresErrorCode(txErr) == "23505" {
				txErr = platformWriteError(txErr)
			}
			if txErr == nil {
				txErr = checkPlatformFinalOwners(ctx, tx, p.TenantID, &saved, links, h.platformPostgres())
			}
			if txErr == nil {
				txErr = checkTransactionContexts(ctx, tx, p, links)
			}
			if txErr == nil {
				_, txErr = encodeBudgetedJSON(result)
			}
			if txErr == nil {
				txErr = recheck(ctx)
			}
			if txErr != nil {
				failure, safe := transactionFailure(txErr)
				if !safe {
					return txErr
				}
				// Failed means the write savepoint was actually rolled back AND
				// this safe terminal receipt committed. Transport/commit errors
				// return an HTTP error and never claim a known rollback outcome.
				if _, rollbackErr := tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT af_transaction_writes"); rollbackErr != nil {
					return rollbackErr
				}
				if err := saveNoticeFailure(ctx, tx, p, txErr, h.platformPostgres()); err != nil {
					return err
				}
				saved = transactionSaved{Status: "failed", Error: failure}
				result = c.WriteTransactionResult{Atomic: true, Status: "failed", Results: []c.WriteResult{}, Error: failure}
			}
			if _, txErr = tx.ExecContext(ctx, "RELEASE SAVEPOINT af_transaction_writes"); txErr != nil {
				return txErr
			}
			if txErr = h.saveTransactionReceipt(ctx, tx, p, body.IdempotencyKey, hash, saved); txErr != nil {
				return txErr
			}
			if result.Committed && progress != nil {
				return progress(ctx, tx)
			}
			return nil
		})
		if err == nil {
			return result, nil
		}
		// A commit error has an uncertain outcome; only failures reported by
		// the transaction body are eligible for a bounded whole-tx retry.
		if attempt < 2 && callbackErr != nil && ctx.Err() == nil && retryMutation(callbackErr, "transaction", h.platformPostgres()) {
			continue
		}
		h.logNoticeFailure(ctx, p, err)
		if callbackErr != nil && h.platformPostgres() {
			err = platformWriteError(err)
		}
		return c.WriteTransactionResult{}, err
	}
	return c.WriteTransactionResult{}, problem(409, "transaction_conflict", "并发操作冲突，请核对后重试")
}

// The same claim lock protects execution and deterministic preflight failures.
// A failed preflight can wait for an earlier execution, but cannot overwrite
// its committed result or interpret a competing transaction as rolled back.
func (h *handler) lockTransactionReceipt(ctx context.Context, tx *sql.Tx, p c.Principal, key, hash string, claim bool) (string, bool, error) {
	owner := "pending:" + c.NewID()
	if claim {
		stmt := "INSERT INTO af_data_transaction_receipts (tenant_id,subject_id,request_key,request_hash,response) VALUES (?,?,?,?,?)"
		if h.platformPostgres() {
			stmt += " ON CONFLICT (tenant_id,subject_id,request_key) DO NOTHING"
		} else {
			stmt += " ON DUPLICATE KEY UPDATE request_key=request_key"
		}
		if _, err := tx.ExecContext(ctx, h.platformBind(stmt), p.TenantID, p.Subject, key, hash, owner); err != nil {
			return "", false, err
		}
	}
	var storedHash, raw string
	err := tx.QueryRowContext(ctx, h.platformBind("SELECT request_hash,response FROM af_data_transaction_receipts WHERE tenant_id=? AND subject_id=? AND request_key=? FOR UPDATE"), p.TenantID, p.Subject, key).Scan(&storedHash, &raw)
	if errors.Is(err, sql.ErrNoRows) && !claim {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if storedHash != hash {
		return "", false, problem(409, "idempotency_conflict", "同一幂等键不能代表不同意图")
	}
	return raw, !claim || raw != owner, nil
}

func (h *handler) saveTransactionReceipt(ctx context.Context, tx *sql.Tx, p c.Principal, key, hash string, saved transactionSaved) error {
	encoded, err := encodeBudgetedJSON(saved)
	if err != nil {
		return err
	}
	const update = "UPDATE af_data_transaction_receipts SET response=? WHERE tenant_id=? AND subject_id=? AND request_key=? AND request_hash=?"
	result, err := tx.ExecContext(ctx, h.platformBind(update), string(encoded), p.TenantID, p.Subject, key, hash)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return problem(500, "idempotency_corrupt", "无法确认事务幂等回执")
	}
	return nil
}

func (h *handler) recoverRejectedWriteTransaction(ctx context.Context, p c.Principal, body c.WriteTransactionRequest, failure *c.Error, cause error, lookup bool) (c.WriteTransactionResult, error) {
	if h.cfg.Engine == nil {
		return c.WriteTransactionResult{}, problem(503, "storage_unavailable", "数据存储未配置")
	}
	result := c.WriteTransactionResult{Atomic: true, Status: "failed", Results: []c.WriteResult{}, Error: failure}
	err := h.cfg.Engine.WithTx(ctx, func(tx *sql.Tx) error {
		hash := digest(body)
		raw, found, err := h.lockTransactionReceipt(ctx, tx, p, body.IdempotencyKey, hash, !lookup)
		if err != nil {
			return err
		}
		if lookup && !found {
			return cause
		}
		if found {
			var saved transactionSaved
			if json.Unmarshal([]byte(raw), &saved) != nil {
				return problem(500, "idempotency_corrupt", "无法核对原事务结果")
			}
			if saved.Status == "committed" {
				// The caller currently failed authorization/validation. Preserve
				// the success receipt and return that rejection, with no old data.
				return cause
			}
			if saved.Status != "failed" || saved.Error == nil || len(saved.Items) != 0 || len(saved.Links) != 0 || len(saved.LinkDeletes) != 0 {
				return problem(500, "idempotency_corrupt", "无法核对原事务结果")
			}
			result.Error, result.Replayed = saved.Error, true
			return nil
		}
		return h.saveTransactionReceipt(ctx, tx, p, body.IdempotencyKey, hash, transactionSaved{Status: "failed", Error: failure})
	})
	if err != nil {
		return c.WriteTransactionResult{}, err
	}
	return result, nil
}

func (h *handler) prepareWriteTransaction(ctx context.Context, p c.Principal, body c.WriteTransactionRequest) ([]preparedTransactionOperation, []c.CurrentDefinition, error) {
	operations := make([]preparedTransactionOperation, 0, len(body.Operations))
	schemaMap := map[string]c.CurrentDefinition{}
	clients, targets := map[string]bool{}, map[string]bool{}
	prior := map[string]string{}
	state := ""
	for _, item := range body.Operations {
		if !validWriteKey(item.ClientKey) || clients[item.ClientKey] {
			return nil, nil, problem(422, "invalid_client_key", "clientKey 须为事务内唯一的 1..128 字节标识")
		}
		clients[item.ClientKey] = true
		if !uuidPattern.MatchString(item.SchemaID) || item.Operation != "create" && item.Operation != "update" && item.Operation != "delete" && item.Operation != "upsert" {
			return nil, nil, problem(422, "invalid_transaction_operation", "事务仅接受稳定 Schema ID 及 create/update/delete/upsert")
		}
		policy, err := writePolicy(item.ConflictPolicy)
		if err == nil && item.Operation != "upsert" && item.ConflictPolicy != "" {
			err = problem(422, "invalid_conflict_policy", "只有 upsert 可声明并发策略")
		}
		if err != nil {
			return nil, nil, err
		}
		current, found := schemaMap[item.SchemaID]
		if !found {
			current, err = h.current(ctx, p.TenantID, item.SchemaID)
			if err != nil {
				return nil, nil, err
			}
			if current.Definition.ID != item.SchemaID || current.Definition.TenantID != p.TenantID {
				return nil, nil, problem(404, "not_found", "Schema 不存在或不可访问")
			}
		}
		decisions, err := h.mutationDecisions(ctx, p, item.SchemaID, item.Operation, policy)
		if err != nil {
			return nil, nil, err
		}
		if item.SchemaETag != "" && item.SchemaETag != current.ETag {
			return nil, nil, problem(409, "definition_changed", "目标 Schema 已改变，请重新预检")
		}
		if !found {
			// Storage readiness must not reveal an inaccessible object's mode.
			if current.Definition.Schema != nil && current.Definition.Schema.StorageBinding != nil {
				return nil, nil, problem(422, "transaction_storage_unsupported", "事务首批仅支持默认平台存储，不支持映射或跨来源 Schema")
			}
			if err = validateSchema(current.Definition); err != nil {
				return nil, nil, err
			}
			schemaMap[item.SchemaID] = current
		}
		for _, decision := range decisions {
			if state != "" && state != decision.State {
				return nil, nil, problem(409, "authorization_changed", "授权已改变，请重新提交")
			}
			state = decision.State
		}
		values, err := transactionReferenceValues(current.Definition.Schema, item, prior)
		if err != nil {
			return nil, nil, err
		}
		command, err := normalizeMutationCommand(current, decisions, item.Operation, policy, c.BulkWriteItem{ClientKey: item.ClientKey, ID: item.ID, IfMatch: item.IfMatch, Match: item.Match, Values: values})
		if err != nil {
			return nil, nil, err
		}
		key := item.SchemaID + ":" + mutationKey(command.Match)
		if targets[key] {
			return nil, nil, problem(422, "duplicate_target", "同一事务不能重复匹配同一目标")
		}
		targets[key] = true
		operations = append(operations, preparedTransactionOperation{current: current, request: mutationRequest{Operation: item.Operation, ConflictPolicy: policy}, decisions: decisions, command: command, valueRefs: item.ValueRefs})
		prior[item.ClientKey] = item.Operation
	}
	schemas := make([]c.CurrentDefinition, 0, len(schemaMap))
	contextTargets := map[string]bool{}
	for id := range schemaMap {
		contextTargets[id] = true
	}
	for _, item := range operations {
		if err := validateWriteContext(item.current, mutationContextDecisions(item.decisions), contextTargets); err != nil {
			return nil, nil, err
		}
	}
	for _, current := range schemaMap {
		schemas = append(schemas, current)
	}
	sort.Slice(schemas, func(i, j int) bool { return schemas[i].Definition.ID < schemas[j].Definition.ID })
	return operations, schemas, nil
}

func (h *handler) recheckWriteTransaction(ctx context.Context, p c.Principal, operations []preparedTransactionOperation, guard func(context.Context) error) error {
	checked := map[string]bool{}
	for _, item := range operations {
		if err := h.recheckMutations(ctx, p, item.current, item.decisions); err != nil {
			return err
		}
		id := item.current.Definition.ID
		if !checked[id] {
			current, err := h.current(ctx, p.TenantID, id)
			if err != nil {
				return err
			}
			if current.ETag != item.current.ETag {
				return problem(409, "definition_changed", "Schema 已改变，请重新提交")
			}
			checked[id] = true
		}
	}
	if guard != nil {
		return guard(ctx)
	}
	return nil
}

func transactionOperationOrder(operations []preparedTransactionOperation) ([]int, error) {
	order := make([]int, len(operations))
	for i := range order {
		order[i] = i
	}
	sort.Slice(order, func(i, j int) bool {
		left, right := operations[order[i]], operations[order[j]]
		if left.current.Definition.ID != right.current.Definition.ID {
			return left.current.Definition.ID < right.current.Definition.ID
		}
		return mutationKey(left.command.Match) < mutationKey(right.command.Match)
	})
	// Gates are already locked in Schema ID order. Among eligible operations,
	// retain the old target order while honoring validated backward references.
	resolved := map[string]bool{}
	ordered := make([]int, 0, len(order))
	for len(order) > 0 {
		progress := false
		for position, index := range order {
			ready := true
			for _, ref := range operations[index].valueRefs {
				ready = ready && resolved[ref.ClientKey]
			}
			if ready {
				ordered = append(ordered, index)
				resolved[operations[index].command.ClientKey] = true
				order = append(order[:position], order[position+1:]...)
				progress = true
				break
			}
		}
		if !progress {
			return nil, problem(500, "transaction_reference_unresolved", "无法核对事务内结果引用")
		}
	}
	return ordered, nil
}

func (h *handler) applyWriteTransaction(ctx context.Context, tx *sql.Tx, p c.Principal, operations []preparedTransactionOperation, saved *transactionSaved) (c.WriteTransactionResult, error) {
	order, err := transactionOperationOrder(operations)
	if err != nil {
		return c.WriteTransactionResult{}, err
	}
	result := c.WriteTransactionResult{Atomic: true, Committed: true, Status: "committed", Results: make([]c.WriteResult, len(operations))}
	seen := map[string]map[string]bool{}
	completed := map[string]mutationSavedItem{}
	for _, i := range order {
		item := operations[i]
		id := item.current.Definition.ID
		if seen[id] == nil {
			seen[id] = map[string]bool{}
		}
		store := &platformMutationStore{h: h, tx: tx, p: p, current: item.current, deferOwnerCheck: true}
		command, err := resolveTransactionReferences(item, completed)
		if err != nil {
			return c.WriteTransactionResult{}, err
		}
		out, err := applyMutation(ctx, store, item.current, item.request, item.decisions, command, seen[id])
		if err != nil {
			var detail *apiError
			if errors.As(err, &detail) && detail.fieldID != "" {
				return c.WriteTransactionResult{}, &transactionFieldError{cause: err, clientKey: command.ClientKey}
			}
			return c.WriteTransactionResult{}, err
		}
		completed[out.ClientKey] = out
		authorization := map[string]string{}
		authorization["enumContext"] = c.EnumContextDigest(item.current.Definition)
		for name, decision := range item.decisions {
			authorization[name] = digest(decision)
		}
		saved.Items[i] = mutationSaved{Items: []mutationSavedItem{out}, Authorization: authorization}
		budget := jsonBudget{remaining: c.MaxDataResponseBytes - 1}
		if err = budget.add(saved); err != nil {
			return c.WriteTransactionResult{}, err
		}
		result.Results[i] = mutationResult(item.current.Definition.Schema, out, item.decisions)
	}
	if _, err := encodeBudgetedJSON(result); err != nil {
		return c.WriteTransactionResult{}, err
	}
	return result, nil
}

func (h *handler) replayWriteTransaction(ctx context.Context, tx *sql.Tx, p c.Principal, operations []preparedTransactionOperation, saved transactionSaved) (c.WriteTransactionResult, error) {
	result := c.WriteTransactionResult{Atomic: true, Replayed: true, Status: saved.Status, Results: []c.WriteResult{}}
	if saved.Status == "failed" && saved.Error != nil && len(saved.Items) == 0 && len(saved.Links) == 0 && len(saved.LinkDeletes) == 0 {
		result.Error = saved.Error
		return result, nil
	}
	if saved.Status != "committed" || saved.Error != nil || len(saved.Items) != len(operations) {
		return c.WriteTransactionResult{}, problem(500, "idempotency_corrupt", "无法核对原事务结果")
	}
	result.Committed, result.Results = true, make([]c.WriteResult, len(operations))
	order, err := transactionOperationOrder(operations)
	if err != nil {
		return c.WriteTransactionResult{}, err
	}
	for _, i := range order {
		operation, historical := operations[i], saved.Items[i]
		if len(historical.Items) != 1 || historical.Items[0].ClientKey != operation.command.ClientKey || historical.Items[0].Instance.SchemaID != operation.current.Definition.ID {
			return c.WriteTransactionResult{}, problem(500, "idempotency_corrupt", "无法核对原事务结果")
		}
		store := &platformMutationStore{h: h, tx: tx, p: p, current: operation.current}
		out, err := replayMutation(ctx, store, operation.current, operation.request, operation.decisions, historical.Items[0], historical.Authorization)
		if err != nil {
			return c.WriteTransactionResult{}, err
		}
		result.Results[i] = out
	}
	if _, err := encodeBudgetedJSON(result); err != nil {
		return c.WriteTransactionResult{}, err
	}
	return result, nil
}

type transactionFieldError struct {
	cause     error
	clientKey string
}

func (e *transactionFieldError) Error() string { return e.cause.Error() }
func (e *transactionFieldError) Unwrap() error { return e.cause }

func transactionFailure(err error) (*c.Error, bool) {
	var api *apiError
	if errors.As(err, &api) && api.status >= 400 && api.status < 500 {
		result := &c.Error{Code: api.code, Message: api.message}
		var field *transactionFieldError
		if errors.As(err, &field) {
			result.FieldID, result.ClientKey = api.fieldID, field.clientKey
		}
		return result, true
	}
	var db *mysql.MySQLError
	if errors.As(err, &db) {
		switch db.Number {
		case 1062:
			return &c.Error{Code: "constraint_conflict", Message: "写入与当前唯一约束冲突"}, true
		case 1451:
			return &c.Error{Code: "link_restrict", Message: "对象仍有关联关系，需先移除关系再删除"}, true
		case 1452:
			return &c.Error{Code: "link_endpoint_conflict", Message: "关系端点已改变或不存在，请重新读取"}, true
		}
	}
	return nil, false
}
