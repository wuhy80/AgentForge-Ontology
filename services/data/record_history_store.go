package data

import (
	"context"
	"database/sql"
	"encoding/json"
	"math"
	"strconv"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

type historyRestoreKey struct{}

func withHistoryRestore(ctx context.Context, revisionID string) context.Context {
	return context.WithValue(ctx, historyRestoreKey{}, revisionID)
}

// savePlatformRevision runs inside the same transaction and Schema gate as its
// mutation. Existing-object writes hold the exclusive gate. A single create
// owns the new object row before allocating its first history ordinal.
// A revision is evidence, not a replacement for the event outbox or receipt.
func savePlatformRevision(ctx context.Context, tx *sql.Tx, p c.Principal, current c.CurrentDefinition, operation string, before, after *c.Instance, postgres bool) error {
	if current.Definition.Schema == nil || current.Definition.Schema.StorageBinding != nil ||
		current.Definition.TenantID != p.TenantID || p.Subject == "" || current.ETag == "" {
		return problem(500, "history_context_invalid", "无法保存记录变更证据")
	}
	if operation != c.RecordHistoryCreate && operation != c.RecordHistoryUpdate && operation != c.RecordHistoryDelete ||
		operation == c.RecordHistoryCreate && (before != nil || after == nil) ||
		operation == c.RecordHistoryUpdate && (before == nil || after == nil) ||
		operation == c.RecordHistoryDelete && (before == nil || after != nil) {
		return problem(500, "history_context_invalid", "记录变更证据的操作或快照不合法")
	}
	recordID := ""
	for _, row := range []*c.Instance{before, after} {
		if row == nil {
			continue
		}
		if row.SchemaID != current.Definition.ID || !uuidPattern.MatchString(row.ID) || row.ETag == "" || recordID != "" && row.ID != recordID {
			return problem(500, "history_context_invalid", "记录变更证据的标识不一致")
		}
		recordID = row.ID
	}
	// Stored values may be normalized by the database (for example DECIMAL padding).
	// Capture the authoritative row while the writer still owns its lock.
	if after != nil {
		actual, err := selectManagedFields(ctx, tx, current.Definition, storedProperties(current.Definition.Schema.Properties), p.TenantID, recordID, nil, false, postgres)
		if err != nil {
			return err
		}
		if actual.ETag != after.ETag {
			return problem(500, "history_context_invalid", "记录写入结果与变更证据不一致")
		}
		after = &actual
	}
	beforeRaw, beforeBytes, err := encodeHistorySnapshot(current, before)
	if err != nil {
		return err
	}
	afterRaw, afterBytes, err := encodeHistorySnapshot(current, after)
	if err != nil {
		return err
	}
	if beforeBytes+afterBytes > c.MaxRecordHistoryReadBytes {
		return problem(422, "history_snapshot_budget", "记录变更证据超过大小预算")
	}
	var restoredFrom any
	if id, ok := ctx.Value(historyRestoreKey{}).(string); ok {
		if !uuidPattern.MatchString(id) || operation == c.RecordHistoryDelete {
			return problem(500, "history_context_invalid", "恢复记录证据的来源不合法")
		}
		operation, restoredFrom = c.RecordHistoryRestore, id
	}
	var ordinal uint64
	if err := tx.QueryRowContext(ctx, managedSQL("SELECT COALESCE(MAX(ordinal),0) FROM af_data_record_history WHERE tenant_id=? AND schema_id=? AND entity_id=?", postgres), p.TenantID, current.Definition.ID, recordID).Scan(&ordinal); err != nil {
		return err
	}
	if ordinal == math.MaxUint64 {
		return problem(422, "history_revision_budget", "记录变更次数超过可支持范围")
	}
	insert := `INSERT INTO af_data_record_history
(tenant_id,schema_id,entity_id,id,ordinal,operation,actor_id,schema_digest,before_json,after_json,restored_from,created_at)
VALUES (?,?,?,?,?,?,?,?,?,?,?,` + managedNow(postgres) + `)`
	_, err = tx.ExecContext(ctx, managedSQL(insert, postgres), p.TenantID, current.Definition.ID, recordID, c.NewID(), strconv.FormatUint(ordinal+1, 10),
		operation, p.Subject, current.ETag, beforeRaw, afterRaw, restoredFrom)
	return err
}

func encodeHistorySnapshot(current c.CurrentDefinition, row *c.Instance) (any, int, error) {
	if row == nil {
		return nil, 0, nil
	}
	copy := c.Instance{ID: row.ID, SchemaID: row.SchemaID, ETag: row.ETag, Values: make(map[string]json.RawMessage)}
	for _, field := range storedProperties(current.Definition.Schema.Properties) {
		if value, exists := row.Values[field.ID]; exists {
			copy.Values[field.ID] = value
		}
	}
	encoded, err := json.Marshal(copy)
	if err != nil {
		return nil, 0, err
	}
	return string(encoded), len(encoded), nil
}
