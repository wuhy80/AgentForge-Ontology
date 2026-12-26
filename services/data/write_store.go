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

func (s *platformMutationStore) bind(statement string) string {
	return managedSQL(statement, s.postgres())
}

// Some transaction paths construct a store directly, outside admission.
func (s *platformMutationStore) checkLifecycle() error {
	if s.postgres() {
		return validatePostgresLifecycle(s.current.Definition.Schema)
	}
	return nil
}

func (h *handler) withMutationStore(ctx context.Context, p c.Principal, current c.CurrentDefinition, fn func(mutationStore) error) error {
	return h.withMutationAdmission(ctx, p, current, false, fn)
}

func (h *handler) withMutationAdmission(ctx context.Context, p c.Principal, current c.CurrentDefinition, singleCreate bool, fn func(mutationStore) error) error {
	if h.platformPostgres() && (current.Definition.Schema == nil || current.Definition.Schema.StorageBinding == nil) {
		if err := validatePostgresMutation(current.Definition); err != nil {
			return err
		}
	}
	if current.Definition.Schema.StorageBinding != nil {
		return h.withMappedMutationStore(ctx, p, current, fn)
	}
	store := &platformMutationStore{h: h, p: p, current: current}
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
		store.tx = tx
		return fn(store)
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
			value, err := managedFieldValue(property, match.Values[fieldID], s.postgres())
			if err != nil {
				return c.Instance{}, false, err
			}
			conditions = append(conditions, quote(columnName(fieldID))+" = "+parameter(property))
			args = append(args, value)
		}
		// Use the selected real unique key only. A conflict on another unique
		// index must never choose a different target as an upsert side effect.
		lookup := "SELECT id FROM " + quote(tableName(s.current.Definition.ID)) + " WHERE " + strings.Join(conditions, " AND ") + " FOR UPDATE"
		err := s.tx.QueryRowContext(ctx, s.bind(lookup), args...).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return c.Instance{}, false, nil
		}
		if err != nil {
			return c.Instance{}, false, err
		}
	}
	d := s.current.Definition
	out, err := selectManagedFields(ctx, s.tx, d, storedProperties(d.Schema.Properties), s.p.TenantID, id, nil, true, s.postgres())
	var api *apiError
	if errors.As(err, &api) && api.status == 404 {
		return c.Instance{}, false, nil
	}
	return out, err == nil, err
}

// PostgreSQL rejects U+0000 in text. Report it as a field error before SQL
// so a transaction can persist an editable failure with the row's client key.
func managedFieldValue(property c.Property, raw json.RawMessage, postgres bool) (any, error) {
	value, err := typedValue(property, raw)
	if text, ok := value.(string); ok && postgres && strings.IndexByte(text, 0) >= 0 {
		return nil, fieldProblem(property.ID, problem(422, "invalid_value", "PostgreSQL 文本不能包含空字符"))
	}
	return value, err
}

func (s *platformMutationStore) checkInsertOwner(ctx context.Context, model string) error {
	if s.deferOwnerCheck {
		return nil
	}
	return preventPlatformOrphan(ctx, s.tx, s.p.TenantID, model, s.postgres())
}

func (s *platformMutationStore) Insert(ctx context.Context, out c.Instance) error {
	if err := s.checkLifecycle(); err != nil {
		return err
	}
	if err := s.checkInsertOwner(ctx, out.SchemaID); err != nil {
		return err
	}
	cols := []string{"`tenant_id`", "`id`", "`etag`"}
	marks := []string{"?", "?", "?"}
	args := []any{s.p.TenantID, out.ID, out.ETag}
	for _, property := range storedProperties(s.current.Definition.Schema.Properties) {
		value, err := managedFieldValue(property, out.Values[property.ID], s.postgres())
		if err != nil {
			return err
		}
		cols = append(cols, quote(columnName(property.ID)))
		marks = append(marks, "?")
		args = append(args, value)
	}
	timing := createTiming(ctx)
	endInsert := timing.stage(createInsert)
	insert := "INSERT INTO " + quote(tableName(out.SchemaID)) + " (" + strings.Join(cols, ",") + ") VALUES (" + strings.Join(marks, ",") + ")"
	_, err := s.tx.ExecContext(ctx, s.bind(insert), args...)
	endInsert()
	if err != nil {
		return err
	}
	if lifecycle := s.current.Definition.Schema.Lifecycle; lifecycle != nil {
		initStage := "INSERT INTO af_data_record_lifecycles (tenant_id,schema_id,entity_id,stage_id,updated_at,updated_by) VALUES (?,?,?,?," + managedNow(s.postgres()) + ",?)"
		_, err = s.tx.ExecContext(ctx, s.bind(initStage),
			s.p.TenantID, out.SchemaID, out.ID, lifecycle.InitialStageID, s.p.Subject)
	}
	if err != nil {
		return err
	}
	defer timing.stage(createHistory)()
	return savePlatformRevision(ctx, s.tx, s.p, s.current, c.RecordHistoryCreate, nil, &out, s.postgres())
}

func (s *platformMutationStore) Update(ctx context.Context, old, next c.Instance, changed []string) error {
	if err := s.checkLifecycle(); err != nil {
		return err
	}
	sets := []string{"`etag`=?"}
	args := []any{next.ETag}
	for _, fieldID := range changed {
		property, _ := findProperty(s.current.Definition.Schema, fieldID)
		value, err := managedFieldValue(property, next.Values[fieldID], s.postgres())
		if err != nil {
			return err
		}
		sets = append(sets, quote(columnName(fieldID))+"=?")
		args = append(args, value)
	}
	args = append(args, s.p.TenantID, old.ID, old.ETag)
	update := "UPDATE " + quote(tableName(next.SchemaID)) + " SET " + strings.Join(sets, ",") + " WHERE tenant_id=? AND id=? AND etag=?"
	result, err := s.tx.ExecContext(ctx, s.bind(update), args...)
	if err != nil {
		return err
	}
	if err = mutationAffected(result); err != nil {
		return err
	}
	return savePlatformRevision(ctx, s.tx, s.p, s.current, c.RecordHistoryUpdate, &old, &next, s.postgres())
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
	if err := s.checkLifecycle(); err != nil {
		return err
	}
	remove := "DELETE FROM " + quote(tableName(old.SchemaID)) + " WHERE tenant_id=? AND id=? AND etag=?"
	result, err := s.tx.ExecContext(ctx, s.bind(remove), s.p.TenantID, old.ID, old.ETag)
	if err != nil {
		return err
	}
	if err := mutationAffected(result); err != nil {
		return err
	}
	tables := []string{
		"af_data_comment_reply_reads", "af_data_record_comments", "af_data_record_follows",
		"af_data_record_notices", "af_data_record_approvals", "af_data_record_lifecycles", "af_data_record_lifecycle_runs",
	}
	for _, property := range s.current.Definition.Schema.Properties {
		if property.FileKind != "" {
			tables = append(tables, "af_data_property_files")
			break
		}
	}
	for _, table := range tables {
		if _, err := s.tx.ExecContext(ctx, s.bind("DELETE FROM "+table+" WHERE "+commentScope), s.p.TenantID, old.SchemaID, old.ID); err != nil {
			return err
		}
	}
	return savePlatformRevision(ctx, s.tx, s.p, s.current, c.RecordHistoryDelete, &old, nil, s.postgres())
}

func (s *platformMutationStore) Receipt(ctx context.Context, operation, key string) (hash, raw string, found bool, err error) {
	if operation == "create" {
		// At READ COMMITTED a missing key cannot be reserved by SELECT FOR
		// UPDATE. Claim it before touching business uniqueness constraints.
		// A concurrent retry waits here for the first commit or rollback.
		owner := "pending:" + c.NewID()
		claim := "INSERT INTO af_data_idempotency (tenant_id,schema_id,subject_id,request_key,request_hash,entity_id,response) VALUES (?,?,?,?,'','',?)"
		if s.postgres() {
			claim += " ON CONFLICT (tenant_id,schema_id,subject_id,request_key) DO NOTHING"
		} else {
			claim += " ON DUPLICATE KEY UPDATE request_key=request_key"
		}
		timing := createTiming(ctx)
		endClaim := timing.stage(createClaim)
		_, err = s.tx.ExecContext(ctx, s.bind(claim), s.p.TenantID, s.current.Definition.ID, s.p.Subject, key, owner)
		endClaim()
		if err != nil {
			return "", "", false, err
		}
		// Use a fresh statement snapshot after a conflicting PostgreSQL insert.
		const read = "SELECT request_hash,response FROM af_data_idempotency WHERE tenant_id=? AND schema_id=? AND subject_id=? AND request_key=? FOR UPDATE"
		endRead := timing.stage(createReceiptRead)
		err = s.tx.QueryRowContext(ctx, s.bind(read), s.p.TenantID, s.current.Definition.ID, s.p.Subject, key).Scan(&hash, &raw)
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
	}
	// Other operations hold the exclusive Schema gate until SaveReceipt.
	const read = "SELECT request_hash,response FROM af_data_write_receipts WHERE tenant_id=? AND schema_id=? AND subject_id=? AND operation=? AND request_key=? FOR UPDATE"
	err = s.tx.QueryRowContext(ctx, s.bind(read), s.p.TenantID, s.current.Definition.ID, s.p.Subject, operation, key).Scan(&hash, &raw)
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
		const save = "UPDATE af_data_idempotency SET request_hash=?,entity_id=?,response=? WHERE tenant_id=? AND schema_id=? AND subject_id=? AND request_key=? AND request_hash='' AND response=?"
		updated, err := s.tx.ExecContext(ctx, s.bind(save), hash, instance.ID, string(body), s.p.TenantID, s.current.Definition.ID, s.p.Subject, key, s.createClaim)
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
	const save = "INSERT INTO af_data_write_receipts (tenant_id,schema_id,subject_id,operation,request_key,request_hash,response) VALUES (?,?,?,?,?,?,?)"
	_, err := s.tx.ExecContext(ctx, s.bind(save), s.p.TenantID, s.current.Definition.ID, s.p.Subject, operation, key, hash, raw)
	return err
}

func (s *platformMutationStore) Emit(ctx context.Context, event string, instance c.Instance) error {
	if err := s.checkLifecycle(); err != nil {
		return err
	}
	if err := emitPlatformEvent(ctx, s.tx, s.p.TenantID, event, instance, s.postgres()); err != nil {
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
		if err := emitLifecycleMutation(ctx, s.tx, s.p, s.current, instance.ID, eventType, "", s.postgres()); err != nil {
			return err
		}
	}
	if event != "instance.updated" {
		return nil
	}
	return notifyRecordFollowers(ctx, s.tx, s.p, instance.SchemaID, instance.ID, c.NewID(), recordUpdateNoticeKind, s.postgres())
}

func emitLifecycleMutation(ctx context.Context, tx *sql.Tx, p c.Principal, model c.CurrentDefinition, recordID, eventType, linkID string, postgres bool) error {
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
		err := tx.QueryRowContext(ctx, managedSQL("SELECT stage_id FROM af_data_record_lifecycles WHERE "+lifecycleStageScope+" FOR UPDATE", postgres),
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
			return saveLifecycleRun(ctx, tx, p.TenantID, model.Definition.ID, recordID, event, "", fingerprint, postgres)
		}
	}
	return nil
}

func notifyRecordFollowers(ctx context.Context, tx *sql.Tx, p c.Principal, schemaID, recordID, eventID, kind string, postgres bool) error {
	insert := `INSERT INTO af_data_record_notices(tenant_id,subject_id,id,schema_id,entity_id,created_at,kind)
SELECT tenant_id,subject_id,?,schema_id,entity_id,` + managedNow(postgres) + `,? FROM af_data_record_follows
WHERE tenant_id=? AND schema_id=? AND entity_id=? AND subject_id<>?`
	_, err := tx.ExecContext(ctx, managedSQL(insert, postgres),
		eventID, kind, p.TenantID, schemaID, recordID, p.Subject)
	return err
}
