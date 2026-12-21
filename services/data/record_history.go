package data

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

const recordHistoryScope = "tenant_id=? AND schema_id=? AND entity_id=?"
const recordHistoryColumns = "id,ordinal,operation,actor_id,created_at,restored_from,before_json,after_json"
const recordHistoryScanLimit = 200

type recordHistorySnapshot struct {
	entry         c.RecordHistoryEntry
	ordinal       uint64
	before, after *c.Instance
}

type recordHistoryState struct {
	current *c.Instance
	latest  *recordHistorySnapshot
}

func (h *handler) registerRecordHistory(mux *http.ServeMux) {
	base := "/data/schemas/{schemaId}/instances/{entityId}/history"
	mux.HandleFunc("GET "+base, h.recordHistoryList)
	mux.HandleFunc("GET "+base+"/{revisionId}", h.recordHistoryDetail)
	mux.HandleFunc("POST "+base+"/{revisionId}/restore", h.restoreRecordHistory)
}

func historyUnavailable() error {
	return problem(404, "history_not_found", "记录或历史不存在，或当前无权访问")
}

func (h *handler) historyModel(r *http.Request) (c.Principal, c.CurrentDefinition, c.Decision, error) {
	p, err := h.principal(r)
	if err != nil {
		return p, c.CurrentDefinition{}, c.Decision{}, err
	}
	current, err := h.current(r.Context(), p.TenantID, r.PathValue("schemaId"))
	if err != nil {
		return p, current, c.Decision{}, err
	}
	if current.Definition.Schema == nil || current.Definition.Schema.StorageBinding != nil {
		return p, current, c.Decision{}, problem(422, "history_unsupported", "当前仅支持平台托管记录的变更历史")
	}
	if err := validateSchema(current.Definition); err != nil {
		return p, current, c.Decision{}, err
	}
	if !uuidPattern.MatchString(r.PathValue("entityId")) {
		return p, current, c.Decision{}, historyUnavailable()
	}
	read, err := h.authorize(r.Context(), p, "instance.read", current.Definition.ID)
	if err == nil {
		err = validateOntologySQLDecision(current.Definition, read)
	}
	return p, current, read, err
}

func historyDecodeSnapshot(raw sql.NullString, model c.CurrentDefinition, id string, remaining *int) (*c.Instance, error) {
	if !raw.Valid {
		return nil, nil
	}
	*remaining -= len(raw.String)
	if *remaining < 0 {
		return nil, problem(422, "history_read_budget", "历史读取超过32MiB，请缩小分页后重试")
	}
	var instance c.Instance
	if json.Unmarshal([]byte(raw.String), &instance) != nil || instance.SchemaID != model.Definition.ID || instance.ID != id || instance.ETag == "" || instance.Values == nil {
		return nil, problem(500, "history_corrupt", "历史快照不可用")
	}
	return &instance, nil
}

func scanRecordHistory(row interface{ Scan(...any) error }, model c.CurrentDefinition, recordID string, remaining *int, cached ...*recordHistorySnapshot) (recordHistorySnapshot, error) {
	var out recordHistorySnapshot
	var at time.Time
	var restored, before, after sql.NullString
	err := row.Scan(&out.entry.ID, &out.ordinal, &out.entry.Operation, &out.entry.ActorID, &at, &restored, &before, &after)
	if err != nil {
		return out, err
	}
	if len(cached) > 0 && cached[0] != nil && out.entry.ID == cached[0].entry.ID {
		return *cached[0], nil
	}
	out.entry.CreatedAt, out.entry.RestoredFrom = at.UTC().Format(time.RFC3339Nano), restored.String
	out.before, err = historyDecodeSnapshot(before, model, recordID, remaining)
	if err == nil {
		out.after, err = historyDecodeSnapshot(after, model, recordID, remaining)
	}
	if err == nil && out.before == nil && out.after == nil {
		err = problem(500, "history_corrupt", "历史快照不可用")
	}
	if err == nil {
		valid := uuidPattern.MatchString(out.entry.ID) && out.ordinal > 0 && out.entry.ActorID != "" && !at.IsZero()
		switch out.entry.Operation {
		case c.RecordHistoryCreate:
			valid = valid && out.before == nil && out.after != nil && !restored.Valid
		case c.RecordHistoryUpdate:
			valid = valid && out.before != nil && out.after != nil && !restored.Valid
		case c.RecordHistoryDelete:
			valid = valid && out.before != nil && out.after == nil && !restored.Valid
		case c.RecordHistoryRestore:
			valid = valid && out.after != nil && uuidPattern.MatchString(restored.String)
		default:
			valid = false
		}
		if !valid {
			err = problem(500, "history_corrupt", "历史快照不可用")
		}
	}
	return out, err
}

func loadRecordHistory(ctx context.Context, store mutationStore, p c.Principal, model c.CurrentDefinition, recordID, revisionID string, remaining *int) (recordHistorySnapshot, error) {
	const detail = "SELECT " + recordHistoryColumns + " FROM af_data_record_history WHERE " + recordHistoryScope + " AND id=?"
	row := store.Tx().QueryRowContext(ctx, managedSQL(detail, postgresMutation(store)), p.TenantID, model.Definition.ID, recordID, revisionID)
	out, err := scanRecordHistory(row, model, recordID, remaining)
	if errors.Is(err, sql.ErrNoRows) {
		err = historyUnavailable()
	}
	return out, err
}

// Evaluate only the fields the current policy actually reads. A newly-added
// unrelated column cannot invalidate an old snapshot, while missing policy
// inputs fail closed instead of receiving a fabricated NULL or default.
func historyRowAllowed(ctx context.Context, store mutationStore, schema *c.Schema, instance *c.Instance, filter *c.Expression) error {
	if instance == nil || filter == nil {
		return nil
	}
	needed := map[string]bool{}
	var walk func(*c.Expression) error
	walk = func(e *c.Expression) error {
		if e == nil {
			return nil
		}
		if e.Field != "" {
			field, found := findProperty(schema, e.Field)
			if !found || field.Calculation != nil {
				return historyUnavailable()
			}
			if _, present := instance.Values[field.ID]; !present {
				return historyUnavailable()
			}
			needed[field.ID] = true
		}
		for i := range e.Args {
			if err := walk(&e.Args[i]); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(filter); err != nil {
		return err
	}
	minimal := *schema
	minimal.Properties = nil
	for _, field := range schema.Properties {
		if needed[field.ID] {
			minimal.Properties = append(minimal.Properties, field)
		}
	}
	err := checkMutationRow(ctx, store, &minimal, instance.Values, filter)
	var failure *apiError
	if errors.As(err, &failure) && failure.status < 500 {
		return historyUnavailable()
	}
	return err
}

func historySnapshotAllowed(ctx context.Context, store mutationStore, model c.CurrentDefinition, read c.Decision, item recordHistorySnapshot) error {
	for _, instance := range []*c.Instance{item.before, item.after} {
		if err := historyRowAllowed(ctx, store, model.Definition.Schema, instance, read.RowFilter); err != nil {
			return err
		}
	}
	return nil
}

func loadRecordHistoryState(ctx context.Context, store mutationStore, p c.Principal, model c.CurrentDefinition, id string, read c.Decision, remaining *int) (recordHistoryState, error) {
	var state recordHistoryState
	current, found, err := store.Lookup(ctx, mutationMatch{ID: id})
	if err != nil {
		return state, err
	}
	if found {
		if err := historyRowAllowed(ctx, store, model.Definition.Schema, &current, read.RowFilter); err != nil {
			return state, err
		}
		state.current = &current
		return state, nil
	}
	const last = "SELECT " + recordHistoryColumns + " FROM af_data_record_history WHERE " + recordHistoryScope + " ORDER BY ordinal DESC LIMIT 1"
	row := store.Tx().QueryRowContext(ctx, managedSQL(last, postgresMutation(store)), p.TenantID, model.Definition.ID, id)
	latest, err := scanRecordHistory(row, model, id, remaining)
	if errors.Is(err, sql.ErrNoRows) {
		if !found {
			return state, historyUnavailable()
		}
		return state, nil
	}
	if err != nil {
		return state, err
	}
	state.latest = &latest
	if !found {
		if latest.after != nil || latest.before == nil || latest.entry.Operation != "delete" && latest.entry.Operation != "deleted" {
			return state, historyUnavailable()
		}
		if err := historySnapshotAllowed(ctx, store, model, read, latest); err != nil {
			return state, err
		}
	}
	return state, nil
}

func recordHistoryFields(model c.CurrentDefinition, read c.Decision) []c.Property {
	fields := []c.Property{}
	for _, field := range model.Definition.Schema.Properties {
		if !field.Deprecated && field.Calculation == nil && fieldAllowed(read.ReadFields, field.ID) {
			fields = append(fields, field)
		}
	}
	return fields
}

func historyValue(instance *c.Instance, fieldID string) json.RawMessage {
	if instance == nil {
		return nil
	}
	return instance.Values[fieldID]
}

func historyChanges(fields []c.Property, before, after *c.Instance) []c.RecordHistoryFieldChange {
	changes := []c.RecordHistoryFieldChange{}
	for _, field := range fields {
		old, next := historyValue(before, field.ID), historyValue(after, field.ID)
		if !bytes.Equal(bytes.TrimSpace(old), bytes.TrimSpace(next)) {
			changes = append(changes, c.RecordHistoryFieldChange{FieldID: field.ID, Before: old, After: next})
		}
	}
	return changes
}

// A no-op restore is still an auditable operation, but disclosing it must not
// reveal an event concerning fields the viewer cannot currently inspect.
func historyEntryVisible(fields []c.Property, item recordHistorySnapshot, changes []c.RecordHistoryFieldChange) bool {
	if len(changes) > 0 {
		return true
	}
	if item.entry.Operation != c.RecordHistoryRestore || item.before == nil || item.after == nil || len(fields) == 0 {
		return false
	}
	visible := make(map[string]bool, len(fields))
	for _, field := range fields {
		visible[field.ID] = true
	}
	if len(item.before.Values) != len(item.after.Values) {
		return false
	}
	for id, old := range item.before.Values {
		next, exists := item.after.Values[id]
		if !visible[id] || !exists || !bytes.Equal(bytes.TrimSpace(old), bytes.TrimSpace(next)) {
			return false
		}
	}
	return true
}

func historyAnchor(state recordHistoryState) string {
	if state.current != nil {
		return state.current.ETag
	}
	if state.latest != nil {
		return state.latest.entry.ID
	}
	return ""
}

func (h *handler) historyRecheck(ctx context.Context, p c.Principal, model c.CurrentDefinition, read c.Decision) error {
	if err := h.recheck(ctx, p, "instance.read", model.Definition.ID, read); err != nil {
		return err
	}
	latest, err := h.current(ctx, p.TenantID, model.Definition.ID)
	if err != nil {
		return err
	}
	if latest.ETag != model.ETag || c.EnumContextDigest(latest.Definition) != c.EnumContextDigest(model.Definition) {
		return problem(409, "definition_changed", "当前模型已改变，请重新读取历史")
	}
	return nil
}

func writeRecordHistoryJSON(w http.ResponseWriter, result any) {
	encoded, err := encodeBudgetedJSON(result)
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(200)
	_, _ = w.Write(encoded)
}

func (h *handler) recordHistoryList(w http.ResponseWriter, r *http.Request) {
	p, model, read, err := h.historyModel(r)
	if err != nil {
		writeError(w, err)
		return
	}
	id := strings.ToLower(r.PathValue("entityId"))
	limit := 10
	if value := r.URL.Query().Get("limit"); value != "" {
		limit, err = strconv.Atoi(value)
		if err != nil || limit < 1 || limit > c.MaxRecordHistoryPage {
			writeError(w, problem(422, "history_page", "历史每页须为1至20条"))
			return
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	result := c.RecordHistoryPage{Data: []c.RecordHistoryEntry{}}
	err = h.withMutationStore(ctx, p, model, func(store mutationStore) error {
		budget := c.MaxRecordHistoryReadBytes
		state, err := loadRecordHistoryState(ctx, store, p, model, id, read, &budget)
		if err != nil {
			return err
		}
		result.Deleted = state.current == nil
		if state.current != nil {
			result.CurrentETag = state.current.ETag
		}
		fingerprint := digest([]string{"record-history", model.Definition.ID, id, strconv.Itoa(limit)})
		authorization := digest([]any{read, historyAnchor(state), c.EnumContextDigest(model.Definition)})
		var beforeOrdinal uint64
		// An UNSIGNED cast lost the preceding ordinal at MaxUint64 on MySQL.
		// Compare exactly across the entire uint64 range on both drivers.
		const earlier = " AND ordinal<CAST(? AS DECIMAL(20,0))"
		if cursor := r.URL.Query().Get("cursor"); cursor != "" {
			bound, err := parseCursor(h.cfg.CursorSecret, cursor)
			if err != nil {
				return err
			}
			if bound.TenantID != p.TenantID || bound.Subject != p.Subject || bound.SchemaID != model.Definition.ID || bound.Digest != model.ETag || bound.Fingerprint != fingerprint || bound.Authorization != authorization {
				return problem(422, "invalid_cursor", "历史游标已失效，请重新读取")
			}
			const position = "SELECT ordinal FROM af_data_record_history WHERE " + recordHistoryScope + " AND id=?"
			if err := store.Tx().QueryRowContext(ctx, h.platformBind(position), p.TenantID, model.Definition.ID, id, bound.LastID).Scan(&beforeOrdinal); err != nil {
				return historyUnavailable()
			}
		}
		fields := recordHistoryFields(model, read)
		if len(fields) == 0 {
			return h.historyRecheck(ctx, p, model, read)
		}
		count := 0
		cursorID := ""
		for !result.HasMore {
			if count == recordHistoryScanLimit || len(result.Data) == limit {
				const hasMore = "SELECT EXISTS(SELECT 1 FROM af_data_record_history WHERE " + recordHistoryScope + earlier + ")"
				if err := store.Tx().QueryRowContext(ctx, h.platformBind(hasMore), p.TenantID, model.Definition.ID, id, strconv.FormatUint(beforeOrdinal, 10)).Scan(&result.HasMore); err != nil {
					return err
				}
				break
			}
			// Full snapshots are expensive. Do not decode a lookahead record once
			// the requested page is full; continuation only needs its existence.
			chunk := min(limit-len(result.Data), recordHistoryScanLimit-count)
			statement := "SELECT " + recordHistoryColumns + " FROM af_data_record_history WHERE " + recordHistoryScope
			args := []any{p.TenantID, model.Definition.ID, id}
			if beforeOrdinal != 0 {
				statement += earlier
				args = append(args, strconv.FormatUint(beforeOrdinal, 10))
			}
			statement += " ORDER BY ordinal DESC LIMIT ?"
			args = append(args, chunk)
			rows, err := store.Tx().QueryContext(ctx, h.platformBind(statement), args...)
			if err != nil {
				return err
			}
			var batch []recordHistorySnapshot
			budgetStopped := false
			for rows.Next() {
				item, err := scanRecordHistory(rows, model, id, &budget, state.latest)
				if err != nil {
					var failure *apiError
					if errors.As(err, &failure) && failure.code == "history_read_budget" && count+len(batch) > 0 {
						budgetStopped = true
						break
					}
					rows.Close()
					return err
				}
				batch = append(batch, item)
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return err
			}
			for _, item := range batch {
				count++
				beforeOrdinal = item.ordinal
				cursorID = item.entry.ID
				if err := historySnapshotAllowed(ctx, store, model, read, item); err != nil {
					var hidden *apiError
					if errors.As(err, &hidden) && hidden.status == 404 {
						continue
					}
					return err
				}
				changes := historyChanges(fields, item.before, item.after)
				if !historyEntryVisible(fields, item, changes) {
					continue
				}
				item.entry.ChangedFieldIDs = make([]string, 0, len(changes))
				for _, change := range changes {
					item.entry.ChangedFieldIDs = append(item.entry.ChangedFieldIDs, change.FieldID)
				}
				result.Data = append(result.Data, item.entry)
			}
			if budgetStopped {
				result.HasMore = true
				break
			}
			if len(batch) < chunk {
				break
			}
		}
		if result.HasMore {
			result.NextCursor, err = signCursor(h.cfg.CursorSecret, pageCursor{Fingerprint: fingerprint, TenantID: p.TenantID, Subject: p.Subject, SchemaID: model.Definition.ID, Digest: model.ETag, Authorization: authorization, LastID: cursorID, Expires: time.Now().Add(time.Hour).Unix()})
			if err != nil {
				return err
			}
		}
		if _, err := encodeBudgetedJSON(result); err != nil {
			return err
		}
		return h.historyRecheck(ctx, p, model, read)
	})
	if err != nil {
		writeError(w, err)
		return
	}
	writeRecordHistoryJSON(w, result)
}

func historyTarget(item recordHistorySnapshot) *c.Instance {
	if item.after != nil {
		return item.after
	}
	return item.before
}

func historyRestorable(field c.Property, raw json.RawMessage, read, write c.Decision) bool {
	if !write.Allow || field.Deprecated || field.ReadOnly || field.Calculation != nil || field.FileKind != "" || len(raw) == 0 || !fieldAllowed(read.ReadFields, field.ID) || !fieldAllowed(write.ReadFields, field.ID) || !fieldAllowed(write.WriteFields, field.ID) {
		return false
	}
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) && (!field.Nullable || field.Required) {
		return false
	}
	if _, err := typedValue(field, raw); err != nil {
		return false
	}
	return c.ValidateEnumValue(field, raw, false) == nil
}

func (h *handler) historyOptionalWrite(ctx context.Context, p c.Principal, model c.CurrentDefinition, deleted bool, read c.Decision) (c.Decision, error) {
	operation := "instance.patch"
	if deleted {
		operation = "instance.create"
	}
	write, err := h.authorize(ctx, p, operation, model.Definition.ID)
	var denied *apiError
	if errors.As(err, &denied) && denied.status == 403 {
		return c.Decision{}, nil
	}
	if err != nil {
		return write, err
	}
	if err := validateWriteContext(model, []c.Decision{read, write}, map[string]bool{model.Definition.ID: true}); err != nil {
		return c.Decision{}, nil
	}
	return write, nil
}

func (h *handler) recordHistoryDetail(w http.ResponseWriter, r *http.Request) {
	p, model, read, err := h.historyModel(r)
	if err != nil {
		writeError(w, err)
		return
	}
	id, revision := strings.ToLower(r.PathValue("entityId")), strings.ToLower(r.PathValue("revisionId"))
	if !uuidPattern.MatchString(revision) {
		writeError(w, historyUnavailable())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	var result c.RecordHistoryDetail
	err = h.withMutationStore(ctx, p, model, func(store mutationStore) error {
		budget := c.MaxRecordHistoryReadBytes
		state, err := loadRecordHistoryState(ctx, store, p, model, id, read, &budget)
		if err != nil {
			return err
		}
		item, err := loadRecordHistory(ctx, store, p, model, id, revision, &budget)
		if err != nil {
			return err
		}
		if err := historySnapshotAllowed(ctx, store, model, read, item); err != nil {
			return err
		}
		fields := recordHistoryFields(model, read)
		result.Entry, result.Deleted = item.entry, state.current == nil
		result.Entry.ChangedFieldIDs = []string{}
		result.Changes = historyChanges(fields, item.before, item.after)
		if !historyEntryVisible(fields, item, result.Changes) {
			return historyUnavailable()
		}
		result.Entry.ChangedFieldIDs = []string{}
		for _, change := range result.Changes {
			result.Entry.ChangedFieldIDs = append(result.Entry.ChangedFieldIDs, change.FieldID)
		}
		result.Fields = safeQueryProperties(fields)
		if state.current != nil {
			result.CurrentETag = state.current.ETag
		}
		write, err := h.historyOptionalWrite(ctx, p, model, result.Deleted, read)
		if err != nil {
			return err
		}
		target := historyTarget(item)
		result.RestoreChanges = historyChanges(fields, state.current, target)
		for i := range result.RestoreChanges {
			field, _ := findProperty(model.Definition.Schema, result.RestoreChanges[i].FieldID)
			result.RestoreChanges[i].Restorable = historyRestorable(field, result.RestoreChanges[i].After, read, write)
		}
		if write.Allow {
			operation := "instance.patch"
			if result.Deleted {
				operation = "instance.create"
			}
			if err := h.recheck(ctx, p, operation, model.Definition.ID, write); err != nil {
				return err
			}
		}
		if _, err := encodeBudgetedJSON(result); err != nil {
			return err
		}
		return h.historyRecheck(ctx, p, model, read)
	})
	if err != nil {
		writeError(w, err)
		return
	}
	writeRecordHistoryJSON(w, result)
}

type recordRestoreReceipt struct {
	Saved      mutationSaved `json:"saved"`
	RevisionID string        `json:"revisionId"`
	Recreated  bool          `json:"recreated"`
}

func (h *handler) restoreRecordHistory(w http.ResponseWriter, r *http.Request) {
	p, model, read, err := h.historyModel(r)
	if err != nil {
		writeError(w, err)
		return
	}
	id, revision := strings.ToLower(r.PathValue("entityId")), strings.ToLower(r.PathValue("revisionId"))
	if !uuidPattern.MatchString(revision) {
		writeError(w, historyUnavailable())
		return
	}
	var body c.RecordHistoryRestoreRequest
	if err := decode(w, r, &body); err != nil {
		writeError(w, err)
		return
	}
	if !validWriteKey(body.IdempotencyKey) || len(body.FieldIDs) < 1 || len(body.FieldIDs) > 100 {
		writeError(w, problem(422, "invalid_history_restore", "恢复需要1至100个明确属性及幂等键"))
		return
	}
	seen := map[string]bool{}
	for _, field := range body.FieldIDs {
		if seen[field] || field == "" {
			writeError(w, problem(422, "invalid_history_restore", "恢复属性不可重复或为空"))
			return
		}
		seen[field] = true
	}
	ifMatch, ifNone := r.Header.Get("If-Match"), r.Header.Get("If-None-Match")
	recreate := ifNone == "*"
	if len(r.Header.Values("If-Match")) > 1 || len(r.Header.Values("If-None-Match")) > 1 || ifMatch != "" && ifNone != "" {
		writeError(w, problem(428, "precondition_required", "恢复须使用单个强If-Match，重建已删除记录使用If-None-Match:*"))
		return
	}
	if !recreate {
		if _, err := mutationETag(ifMatch); err != nil {
			writeError(w, err)
			return
		}
	}
	if ifNone != "" && !recreate {
		writeError(w, problem(428, "precondition_required", "重建已删除记录须使用If-None-Match:*"))
		return
	}
	operation := "update"
	if recreate {
		operation = "create"
	}
	ctx, cancel := context.WithTimeout(withHistoryRestore(mutationContext(r), revision), 15*time.Second)
	defer cancel()
	decisions, err := h.mutationDecisions(ctx, p, model.Definition.ID, operation, "check")
	if err == nil {
		err = validateWriteContext(model, append(mutationContextDecisions(decisions), read), map[string]bool{model.Definition.ID: true})
	}
	if err != nil {
		writeError(w, err)
		return
	}
	hash := digest([]any{model.Definition.ID, id, revision, body, ifMatch, ifNone})
	request := mutationRequest{Operation: operation, ReceiptOp: "history_restore", IdempotencyKey: body.IdempotencyKey, Hash: hash, ConflictPolicy: "check"}
	var result c.RecordHistoryRestoreResult
	err = h.withMutationStore(ctx, p, model, func(store mutationStore) error {
		budget := c.MaxRecordHistoryReadBytes
		state, err := loadRecordHistoryState(ctx, store, p, model, id, read, &budget)
		if err != nil {
			return err
		}
		item, err := loadRecordHistory(ctx, store, p, model, id, revision, &budget)
		if err != nil {
			return err
		}
		if err := historySnapshotAllowed(ctx, store, model, read, item); err != nil {
			return err
		}
		history := historyTarget(item)
		write := decisions[mutationPermission(operation)]
		values := map[string]json.RawMessage{}
		for _, fieldID := range body.FieldIDs {
			field, found := findProperty(model.Definition.Schema, fieldID)
			if !found || field.ID != fieldID || field.Deprecated || field.ReadOnly || field.Calculation != nil || field.FileKind != "" {
				return fieldProblem(fieldID, problem(422, "history_field_unavailable", "此历史属性不可恢复"))
			}
			if !fieldAllowed(read.ReadFields, fieldID) || !fieldAllowed(write.ReadFields, fieldID) || !fieldAllowed(write.WriteFields, fieldID) {
				return problem(403, "forbidden_field", "无权读取或恢复所选历史属性")
			}
			value, exists := history.Values[fieldID]
			if !exists {
				return fieldProblem(fieldID, problem(422, "history_field_unavailable", "所选历史没有此属性"))
			}
			values[fieldID] = value
		}
		originalHash, encoded, found, err := store.Receipt(ctx, request.ReceiptOp, body.IdempotencyKey)
		if err != nil {
			return err
		}
		if found {
			if originalHash != hash {
				return problem(409, "idempotency_conflict", "同一恢复幂等键不能代表不同意图")
			}
			var receipt recordRestoreReceipt
			if json.Unmarshal([]byte(encoded), &receipt) != nil || len(receipt.Saved.Items) != 1 || receipt.RevisionID != revision || receipt.Recreated != recreate {
				return problem(500, "idempotency_corrupt", "无法核对原恢复结果")
			}
			projected, err := replayMutation(ctx, store, model, request, decisions, receipt.Saved.Items[0], receipt.Saved.Authorization)
			if err != nil {
				return err
			}
			result = c.RecordHistoryRestoreResult{Instance: c.Instance{SchemaID: projected.SchemaID, ID: projected.ID, ETag: projected.ETag, Values: historyProjectValues(model.Definition.Schema, projected.Values, read)}, RestoredRevisionID: revision, Recreated: recreate, Replayed: true}
		} else {
			if recreate && state.current != nil || !recreate && state.current == nil {
				return problem(412, "precondition_failed", "记录已改变，请重新读取后恢复")
			}
			command := mutationCommand{Match: mutationMatch{ID: id}, IfMatch: ifMatch, Values: values}
			applied, err := applyMutation(ctx, store, model, request, decisions, command, map[string]bool{})
			if err != nil {
				return err
			}
			actual, exists, err := store.Lookup(ctx, mutationMatch{ID: id})
			if err != nil {
				return err
			}
			if !exists {
				return historyUnavailable()
			}
			applied.Instance = actual
			if err := historyRowAllowed(ctx, store, model.Definition.Schema, &actual, read.RowFilter); err != nil {
				return err
			}
			authorization := map[string]string{"enumContext": c.EnumContextDigest(model.Definition)}
			for name, decision := range decisions {
				authorization[name] = digest(decision)
			}
			receipt := recordRestoreReceipt{Saved: mutationSaved{Items: []mutationSavedItem{applied}, Authorization: authorization}, RevisionID: revision, Recreated: recreate}
			encoded, err := json.Marshal(receipt)
			if err != nil {
				return err
			}
			projected := mutationResult(model.Definition.Schema, applied, decisions)
			result = c.RecordHistoryRestoreResult{Instance: c.Instance{SchemaID: actual.SchemaID, ID: actual.ID, ETag: actual.ETag, Values: historyProjectValues(model.Definition.Schema, projected.Values, read)}, RestoredRevisionID: revision, Recreated: recreate}
			if _, err := encodeBudgetedJSON(result); err != nil {
				return err
			}
			if err := store.SaveReceipt(ctx, request.ReceiptOp, body.IdempotencyKey, hash, string(encoded)); err != nil {
				return err
			}
		}
		if err := h.recheckMutations(ctx, p, model, decisions); err != nil {
			return err
		}
		return h.historyRecheck(ctx, p, model, read)
	})
	if err != nil {
		if h.platformPostgres() {
			err = managedMutationError(err)
		}
		writeError(w, err)
		return
	}
	w.Header().Set("ETag", strconv.Quote(result.Instance.ETag))
	writeRecordHistoryJSON(w, result)
}

func historyProjectValues(schema *c.Schema, values map[string]json.RawMessage, read c.Decision) map[string]json.RawMessage {
	out := map[string]json.RawMessage{}
	for field, value := range values {
		property, found := findProperty(schema, field)
		if found && !property.Deprecated && property.Calculation == nil && fieldAllowed(read.ReadFields, field) {
			out[field] = value
		}
	}
	return out
}
