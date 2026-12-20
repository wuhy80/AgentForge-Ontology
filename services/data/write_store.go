package data

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

// mutationStore owns exactly one local SQL transaction. Authorization, type
// validation and request semantics are shared by all storage implementations.
type mutationMatch struct {
	ID     string
	Index  *c.Index
	Values map[string]json.RawMessage
}

type mutationStore interface {
	Tx() *sql.Tx
	Lookup(context.Context, mutationMatch) (c.Instance, bool, error)
	Insert(context.Context, c.Instance) error
	Update(context.Context, c.Instance, c.Instance, []string) error
	Delete(context.Context, c.Instance) error
	Receipt(context.Context, string, string) (string, string, bool, error)
	SaveReceipt(context.Context, string, string, string, string) error
	Emit(context.Context, string, c.Instance) error
}

type platformMutationStore struct {
	h               *handler
	tx              *sql.Tx
	p               c.Principal
	current         c.CurrentDefinition
	deferOwnerCheck bool // Only the mixed transaction checks after creating all edges.
	createClaim     string
}

func (s *platformMutationStore) Tx() *sql.Tx { return s.tx }

func (h *handler) withMutationStore(ctx context.Context, p c.Principal, current c.CurrentDefinition, fn func(mutationStore) error) error {
	return h.withMutationAdmission(ctx, p, current, false, fn)
}

func (h *handler) withMutationAdmission(ctx context.Context, p c.Principal, current c.CurrentDefinition, singleCreate bool, fn func(mutationStore) error) error {
	if current.Definition.Schema.StorageBinding != nil {
		return h.withMappedMutationStore(ctx, p, current, fn)
	}
	timing := createTiming(ctx)
	var commitCall *time.Duration
	if timing != nil {
		commitCall = &timing.stages[createCommitCall]
		timing.attempts++
	}
	// WithTx owns BeginTx and Commit. Measure time to callback entry and
	// time after callback return separately, including errors and retries.
	end := timing.stage(createTxBegin)
	err := h.cfg.Engine.WithTxCommitTiming(ctx, func(tx *sql.Tx) (callbackErr error) {
		end()
		if timing != nil {
			defer func() {
				if callbackErr == nil && ctx.Err() == nil {
					end = timing.stage(createCommitTail)
				} else {
					end = timing.stage(createRollbackTail)
				}
			}()
		}
		if err := h.checkGate(ctx, tx, p, current, singleCreate); err != nil {
			return err
		}
		return fn(&platformMutationStore{h: h, tx: tx, p: p, current: current})
	}, commitCall)
	end()
	return err
}

func (s *platformMutationStore) Lookup(ctx context.Context, match mutationMatch) (c.Instance, bool, error) {
	defer createTiming(ctx).stage(createLookup)()
	id := match.ID
	if match.Index != nil {
		conditions := []string{"`tenant_id`=?"}
		args := []any{s.p.TenantID}
		for _, fieldID := range match.Index.FieldIDs {
			property, _ := findProperty(s.current.Definition.Schema, fieldID)
			value, err := typedValue(property, match.Values[fieldID])
			if err != nil {
				return c.Instance{}, false, err
			}
			conditions = append(conditions, quote(columnName(fieldID))+" = "+parameter(property))
			args = append(args, value)
		}
		// Use the selected real unique key only. A conflict on another unique
		// index must never choose a different target as an upsert side effect.
		err := s.tx.QueryRowContext(ctx, "SELECT id FROM "+quote(tableName(s.current.Definition.ID))+" WHERE "+strings.Join(conditions, " AND ")+" FOR UPDATE", args...).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return c.Instance{}, false, nil
		}
		if err != nil {
			return c.Instance{}, false, err
		}
	}
	out, err := selectInstance(ctx, s.tx, s.current.Definition, s.p.TenantID, id, nil, true)
	var api *apiError
	if errors.As(err, &api) && api.status == 404 {
		return c.Instance{}, false, nil
	}
	return out, err == nil, err
}

func (s *platformMutationStore) Insert(ctx context.Context, out c.Instance) error {
	if !s.deferOwnerCheck {
		if err := preventOrphan(ctx, s.tx, s.p.TenantID, out.SchemaID); err != nil {
			return err
		}
	}
	cols := []string{"`tenant_id`", "`id`", "`etag`"}
	marks := []string{"?", "?", "?"}
	args := []any{s.p.TenantID, out.ID, out.ETag}
	for _, property := range storedProperties(s.current.Definition.Schema.Properties) {
		value, err := typedValue(property, out.Values[property.ID])
		if err != nil {
			return err
		}
		cols = append(cols, quote(columnName(property.ID)))
		marks = append(marks, "?")
		args = append(args, value)
	}
	timing := createTiming(ctx)
	endInsert := timing.stage(createInsert)
	_, err := s.tx.ExecContext(ctx, "INSERT INTO "+quote(tableName(out.SchemaID))+" ("+strings.Join(cols, ",")+") VALUES ("+strings.Join(marks, ",")+")", args...)
	endInsert()
	if err != nil {
		return err
	}
	if lifecycle := s.current.Definition.Schema.Lifecycle; lifecycle != nil {
		_, err = s.tx.ExecContext(ctx, "INSERT INTO af_data_record_lifecycles (tenant_id,schema_id,entity_id,stage_id,updated_at,updated_by) VALUES (?,?,?,?,UTC_TIMESTAMP(6),?)",
			s.p.TenantID, out.SchemaID, out.ID, lifecycle.InitialStageID, s.p.Subject)
	}
	if err != nil {
		return err
	}
	defer timing.stage(createHistory)()
	return saveRecordRevision(ctx, s.tx, s.p, s.current, c.RecordHistoryCreate, nil, &out)
}

func (s *platformMutationStore) Update(ctx context.Context, old, next c.Instance, changed []string) error {
	sets := []string{"`etag`=?"}
	args := []any{next.ETag}
	for _, fieldID := range changed {
		property, _ := findProperty(s.current.Definition.Schema, fieldID)
		value, err := typedValue(property, next.Values[fieldID])
		if err != nil {
			return err
		}
		sets = append(sets, quote(columnName(fieldID))+"=?")
		args = append(args, value)
	}
	args = append(args, s.p.TenantID, old.ID, old.ETag)
	result, err := s.tx.ExecContext(ctx, "UPDATE "+quote(tableName(next.SchemaID))+" SET "+strings.Join(sets, ",")+" WHERE tenant_id=? AND id=? AND etag=?", args...)
	if err != nil {
		return err
	}
	if err = mutationAffected(result); err != nil {
		return err
	}
	return saveRecordRevision(ctx, s.tx, s.p, s.current, c.RecordHistoryUpdate, &old, &next)
}

func mutationAffected(result sql.Result) error {
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return problem(412, "precondition_failed", "实例已被修改，请重新读取")
	}
	return nil
}

func (s *platformMutationStore) Delete(ctx context.Context, old c.Instance) error {
	result, err := s.tx.ExecContext(ctx, "DELETE FROM "+quote(tableName(old.SchemaID))+" WHERE tenant_id=? AND id=? AND etag=?", s.p.TenantID, old.ID, old.ETag)
	if err != nil {
		return err
	}
	if err := mutationAffected(result); err != nil {
		return err
	}
	if _, err := s.tx.ExecContext(ctx, "DELETE FROM af_data_comment_reply_reads WHERE "+commentScope, s.p.TenantID, old.SchemaID, old.ID); err != nil {
		return err
	}
	if _, err := s.tx.ExecContext(ctx, "DELETE FROM af_data_record_comments WHERE "+commentScope, s.p.TenantID, old.SchemaID, old.ID); err != nil {
		return err
	}
	for _, table := range []string{"af_data_record_follows", "af_data_record_notices", "af_data_record_approvals", "af_data_record_lifecycles", "af_data_record_lifecycle_runs"} {
		if _, err := s.tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE "+commentScope, s.p.TenantID, old.SchemaID, old.ID); err != nil {
			return err
		}
	}
	for _, property := range s.current.Definition.Schema.Properties {
		if property.FileKind != "" {
			_, err = s.tx.ExecContext(ctx, "DELETE FROM af_data_property_files WHERE tenant_id=? AND schema_id=? AND entity_id=?", s.p.TenantID, old.SchemaID, old.ID)
			if err != nil {
				return err
			}
			break
		}
	}
	return saveRecordRevision(ctx, s.tx, s.p, s.current, c.RecordHistoryDelete, &old, nil)
}

func (s *platformMutationStore) Receipt(ctx context.Context, operation, key string) (hash, raw string, found bool, err error) {
	if operation == "create" {
		// At READ COMMITTED a missing key cannot be reserved by SELECT FOR
		// UPDATE. Claim it before touching business uniqueness constraints.
		// A concurrent retry waits here for the first commit or rollback.
		owner := "pending:" + c.NewID()
		timing := createTiming(ctx)
		endClaim := timing.stage(createClaim)
		_, err = s.tx.ExecContext(ctx, "INSERT INTO af_data_idempotency (tenant_id,schema_id,subject_id,request_key,request_hash,entity_id,response) VALUES (?,?,?,?,'','',?) ON DUPLICATE KEY UPDATE request_key=request_key", s.p.TenantID, s.current.Definition.ID, s.p.Subject, key, owner)
		endClaim()
		if err != nil {
			return "", "", false, err
		}
		endRead := timing.stage(createReceiptRead)
		err = s.tx.QueryRowContext(ctx, "SELECT request_hash,response FROM af_data_idempotency WHERE tenant_id=? AND schema_id=? AND subject_id=? AND request_key=? FOR UPDATE", s.p.TenantID, s.current.Definition.ID, s.p.Subject, key).Scan(&hash, &raw)
		endRead()
		if err != nil {
			return "", "", false, err
		}
		if raw == owner {
			s.createClaim = owner
			return "", "", false, nil
		}
		// Issued receipts keep their original single-instance wire format.
		var instance c.Instance
		if json.Unmarshal([]byte(raw), &instance) != nil {
			return "", "", false, problem(500, "idempotency_corrupt", "无法核对原创建结果")
		}
		encoded, e := json.Marshal(mutationSaved{Items: []mutationSavedItem{{Instance: instance, Outcome: "created", Operation: "instance.create"}}})
		return hash, string(encoded), true, e
	} else {
		err = s.tx.QueryRowContext(ctx, "SELECT request_hash,response FROM af_data_write_receipts WHERE tenant_id=? AND schema_id=? AND subject_id=? AND operation=? AND request_key=? FOR UPDATE", s.p.TenantID, s.current.Definition.ID, s.p.Subject, operation, key).Scan(&hash, &raw)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}
	return hash, raw, err == nil, err
}

func (s *platformMutationStore) SaveReceipt(ctx context.Context, operation, key, hash, raw string) error {
	if operation == "create" {
		defer createTiming(ctx).stage(createReceiptSave)()
		var saved mutationSaved
		if json.Unmarshal([]byte(raw), &saved) != nil || len(saved.Items) != 1 {
			return problem(500, "idempotency_corrupt", "无法保存创建结果")
		}
		instance := saved.Items[0].Instance
		body, err := json.Marshal(instance)
		if err != nil {
			return err
		}
		if s.createClaim == "" {
			return problem(500, "idempotency_corrupt", "创建幂等键尚未锁定")
		}
		updated, err := s.tx.ExecContext(ctx, "UPDATE af_data_idempotency SET request_hash=?,entity_id=?,response=? WHERE tenant_id=? AND schema_id=? AND subject_id=? AND request_key=? AND request_hash='' AND response=?", hash, instance.ID, string(body), s.p.TenantID, s.current.Definition.ID, s.p.Subject, key, s.createClaim)
		if err != nil {
			return err
		}
		count, err := updated.RowsAffected()
		if err != nil {
			return err
		}
		if count != 1 {
			return problem(500, "idempotency_corrupt", "无法确认创建幂等回执")
		}
		return nil
	}
	_, err := s.tx.ExecContext(ctx, "INSERT INTO af_data_write_receipts (tenant_id,schema_id,subject_id,operation,request_key,request_hash,response) VALUES (?,?,?,?,?,?,?)", s.p.TenantID, s.current.Definition.ID, s.p.Subject, operation, key, hash, raw)
	return err
}

func (s *platformMutationStore) Emit(ctx context.Context, event string, instance c.Instance) error {
	if err := emit(ctx, s.tx, s.p.TenantID, event, instance); err != nil {
		return err
	}
	var eventType string
	switch event {
	case "instance.created":
		eventType = c.LifecycleCreated
	case "instance.updated":
		eventType = c.LifecycleUpdated
	}
	if eventType != "" {
		if err := emitLifecycleMutation(ctx, s.tx, s.p, s.current, instance.ID, eventType, ""); err != nil {
			return err
		}
	}
	if event != "instance.updated" {
		return nil
	}
	return notifyRecordFollowers(ctx, s.tx, s.p, instance.SchemaID, instance.ID, c.NewID(), recordUpdateNoticeKind)
}

func emitLifecycleMutation(ctx context.Context, tx *sql.Tx, p c.Principal, model c.CurrentDefinition, recordID, eventType, linkID string) error {
	l := model.Definition.Schema.Lifecycle
	if l == nil {
		return nil
	}
	stageID := l.InitialStageID
	event := c.RecordTransitionEvent{ActorID: p.Subject, EventType: eventType, LinkID: linkID}
	if eventType != c.LifecycleCreated {
		if !slices.ContainsFunc(l.Stages, func(stage c.LifecycleStage) bool { return stage.ComputesOn(eventType) }) {
			return nil
		}
		// The writer holds the object lock. Read the latest stage, including
		// for records created before this lifecycle was published.
		err := tx.QueryRowContext(ctx, "SELECT stage_id FROM af_data_record_lifecycles WHERE "+lifecycleStageScope+" FOR UPDATE",
			p.TenantID, model.Definition.ID, recordID).Scan(&stageID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		event.FromStageID = stageID
	}
	for _, stage := range l.Stages {
		if stage.ID == stageID && stage.ComputesOn(event.EventType) {
			event.RunID, event.ToStageID = c.NewID(), stage.ID
			event.ComputeFunctionID, event.ComputeInputs = stage.ComputeFunctionID, stage.ComputeInputs
			fingerprint, _ := ctx.Value(mutationFingerprintKey{}).(string)
			return saveLifecycleRun(ctx, tx, p.TenantID, model.Definition.ID, recordID, event, "", fingerprint)
		}
	}
	return nil
}

func notifyRecordFollowers(ctx context.Context, tx *sql.Tx, p c.Principal, schemaID, recordID, eventID, kind string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO af_data_record_notices(tenant_id,subject_id,id,schema_id,entity_id,created_at,kind)
SELECT tenant_id,subject_id,?,schema_id,entity_id,UTC_TIMESTAMP(6),? FROM af_data_record_follows
WHERE tenant_id=? AND schema_id=? AND entity_id=? AND subject_id<>?`,
		eventID, kind, p.TenantID, schemaID, recordID, p.Subject)
	return err
}
