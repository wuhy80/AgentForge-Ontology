package execution

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

// PostgreSQL has no ordered UPDATE LIMIT. Keep the selected records locked
// while updating only the invocation, without converting arbitrary input,
// source text or exact numbers through jsonb.
func (s *SQLStore) interruptPostgres(ctx context.Context) error {
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT tenant_id,id,record_json FROM af_execution_invocations
 WHERE status='running' AND deadline_at<=statement_timestamp() AND job_created IS NULL
 AND (`+postgresqlRecordJSON001+` -> 'transaction') IS NULL
 AND (draft_deadline IS NOT NULL OR COALESCE(`+postgresqlRecordJSON001+` #>> '{invocation,mode}','') IN ('','current'))
 ORDER BY deadline_at,id LIMIT 32 FOR UPDATE SKIP LOCKED`)
	if err != nil {
		return err
	}
	defer rows.Close()
	type item struct{ tenant, id, raw string }
	var expired []item
	for rows.Next() {
		var row item
		if err := rows.Scan(&row.tenant, &row.id, &row.raw); err != nil {
			return err
		}
		expired = append(expired, row)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	finished := time.Now().UTC().Format(time.RFC3339Nano)
	for _, row := range expired {
		var data map[string]json.RawMessage
		if err := json.Unmarshal([]byte(row.raw), &data); err != nil {
			return err
		}
		var invocation c.Invocation
		if err := json.Unmarshal(data["invocation"], &invocation); err != nil {
			return err
		}
		invocation.Status = "interrupted"
		invocation.FinishedAt = finished
		invocation.Output = nil
		invocation.Error = &c.Error{Code: "execution_interrupted", Message: interruptedMessage}
		data["invocation"], err = json.Marshal(invocation)
		if err != nil {
			return err
		}
		raw, err := json.Marshal(data)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE af_execution_invocations SET status='interrupted',record_json=$1
 WHERE tenant_id=$2 AND id=$3 AND status='running'`, string(raw), row.tenant, row.id); err != nil {
			return err
		}
	}
	return tx.Commit()
}
