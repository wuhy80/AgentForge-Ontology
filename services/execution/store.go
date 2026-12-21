package execution

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/go-sql-driver/mysql"
	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

// Record is private execution evidence, never an HTTP response. Code, caller
// input and exact definitions remain inside this service's store.
type Record struct {
	Job         *jobAdmission `json:"job,omitempty"`
	Invocation  c.Invocation  `json:"invocation"`
	TenantID    string        `json:"tenantId"`
	SubjectID   string        `json:"subjectId"`
	RequestKey  string        `json:"requestKey"`
	RequestHash string        `json:"requestHash"`
	Root        c.Definition  `json:"root"`
	// Keep the original JSON key so existing persisted Function/Action records
	// remain readable. The definition retains its real Action or Function kind.
	Implementation          c.Definition               `json:"function"`
	Input                   map[string]json.RawMessage `json:"input"`
	ImageID                 string                     `json:"imageId"`
	DeadlineAt              time.Time                  `json:"deadlineAt"`
	Transaction             *c.WriteTransactionRequest `json:"transaction,omitempty"`
	PreparedOutput          map[string]json.RawMessage `json:"preparedOutput,omitempty"`
	RecordReadDigest        string                     `json:"recordReadDigest,omitempty"`
	RecordReadETag          string                     `json:"recordReadEtag,omitempty"`
	RecordReadAuthorization string                     `json:"recordReadAuthorization,omitempty"`
}

type Store interface {
	Ping(context.Context) error
	FindKey(context.Context, string, string, string) (Record, error)
	FindID(context.Context, string, string, string) (Record, error)
	Claim(context.Context, Record) (bool, error)
	Finish(context.Context, Record) (bool, error)
}

type SQLStore struct {
	DB       *sql.DB
	postgres bool
}

// hasUnfinishedDefinitionInvocation includes both the requested callable and
// the implementation captured by a bound Action. Expired attempts still
// count until their durable state is resolved.
func (s *SQLStore) hasUnfinishedDefinitionInvocation(ctx context.Context, tenant, id string) (bool, error) {
	var pending, unknown bool
	err := s.DB.QueryRowContext(ctx, s.bind(`SELECT
		EXISTS(SELECT 1 FROM af_execution_invocations WHERE tenant_id=? AND pending_target=?) OR
		EXISTS(SELECT 1 FROM af_execution_invocations WHERE tenant_id=? AND pending_implementation=?),
		EXISTS(SELECT 1 FROM af_execution_invocations WHERE tenant_id=? AND pending_target='') OR
		EXISTS(SELECT 1 FROM af_execution_invocations WHERE tenant_id=? AND pending_implementation='')`),
		tenant, id, tenant, id, tenant, tenant).Scan(&pending, &unknown)
	if err == nil && !pending && unknown {
		return false, problem(503, "execution_impact_unavailable", "未完成调用的定义引用无法确认")
	}
	return pending, err
}

func (s *SQLStore) hasActiveDefinitionSchedule(ctx context.Context, tenant, id string, final bool) (bool, error) {
	query := s.DB.QueryContext
	if final {
		tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
		if err != nil {
			return false, err
		}
		defer tx.Rollback()
		// Registration may already hold this row and be waiting for the
		// Metadata lock held by the caller. Let it finish before retrying.
		var guard string
		err = tx.QueryRowContext(ctx, s.bind("SELECT tenant_id FROM af_execution_job_admissions WHERE tenant_id=? FOR SHARE NOWAIT"), tenant).Scan(&guard)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			var conflict *mysql.MySQLError
			if (errors.As(err, &conflict) && conflict.Number == 3572) || (s.postgres && postgresLockConflict(err)) {
				return false, problem(409, "execution_admission_busy", "执行请求正在登记，请稍后重试")
			}
			return false, err
		}
		query = tx.QueryContext
	}
	rows, err := query(ctx, s.bind(s.pick(`SELECT IF(JSON_TYPE(target)='STRING' AND OCTET_LENGTH(JSON_UNQUOTE(target))<=128,JSON_UNQUOTE(target),'')
		FROM (SELECT IF(OCTET_LENGTH(schedule_json)<=? AND JSON_VALID(schedule_json),JSON_EXTRACT(schedule_json,'$.definitionId'),NULL) AS target
		  FROM af_execution_schedules WHERE tenant_id=? AND stopped=FALSE AND expires_at>UNIX_TIMESTAMP()) rules`,
		`SELECT CASE WHEN octet_length(schedule_json)<=? THEN schedule_json ELSE '' END
        FROM af_execution_schedules WHERE tenant_id=? AND stopped=FALSE AND expires_at>UNIX_TIMESTAMP()`)), maxStoredScheduleBytes, tenant)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	var unknown bool
	for rows.Next() {
		var target string
		if err := rows.Scan(&target); err != nil {
			return false, err
		}
		if s.postgres {
			// Invalid or oversize schedules must block deletion even if
			// PostgreSQL cannot cast the stored text to a JSON object.
			var rule map[string]json.RawMessage
			var ref string
			if json.Unmarshal([]byte(target), &rule) != nil || json.Unmarshal(rule["definitionId"], &ref) != nil {
				unknown = true
				continue
			}
			target = ref
		}
		if target == id {
			return true, nil
		}
		if !validID(target) {
			unknown = true
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	if unknown {
		return false, problem(503, "execution_impact_unavailable", "无法确认有效周期规则的目标")
	}
	return false, nil
}

// PreparingStore persists a validated write plan before any Data request.
// A restart resumes this exact plan and never re-executes user code.
type PreparingStore interface {
	Prepare(context.Context, Record) (bool, error)
}

func (s *SQLStore) Prepare(ctx context.Context, record Record) (bool, error) {
	if record.Invocation.Status != "committing" || record.Transaction == nil {
		return false, errors.New("invalid transaction preparation")
	}
	raw, err := json.Marshal(record)
	if err != nil {
		return false, err
	}
	result, err := s.DB.ExecContext(ctx, s.bind("UPDATE af_execution_invocations SET status='committing',record_json=? WHERE tenant_id=? AND subject_id=? AND id=? AND status='running'"), string(raw), record.TenantID, record.SubjectID, record.Invocation.ID)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

func (s *SQLStore) Ping(ctx context.Context) error {
	if err := s.DB.PingContext(ctx); err != nil {
		return err
	}
	rows, err := s.DB.QueryContext(ctx, "SELECT id FROM af_execution_invocations LIMIT 0")
	if err != nil {
		return err
	}
	return rows.Close()
}

func scanRecord(row *sql.Row) (Record, error) {
	var out Record
	var raw string
	if err := row.Scan(&raw); err != nil {
		return out, err
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return Record{}, errors.New("invalid stored execution record")
	}
	return out, nil
}

func (s *SQLStore) FindKey(ctx context.Context, tenant, subject, key string) (Record, error) {
	return scanRecord(s.DB.QueryRowContext(ctx, s.bind("SELECT record_json FROM af_execution_invocations WHERE tenant_id=? AND subject_id=? AND request_key=? AND "+retainedJob), tenant, subject, key))
}

func (s *SQLStore) FindID(ctx context.Context, tenant, subject, id string) (Record, error) {
	return scanRecord(s.DB.QueryRowContext(ctx, s.bind("SELECT record_json FROM af_execution_invocations WHERE tenant_id=? AND subject_id=? AND id=? AND "+retainedJob), tenant, subject, id))
}

func (s *SQLStore) Claim(ctx context.Context, record Record) (bool, error) {
	return s.claimRecord(ctx, s.DB, record)
}

func (s *SQLStore) claimRecord(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, record Record) (bool, error) {
	raw, err := json.Marshal(record)
	if err != nil {
		return false, err
	}
	// Reuse expired keys even if the background retention sweep is delayed.
	// The expiry predicate also protects a new concurrent claim of this key.
	if _, err := db.ExecContext(ctx, s.bind("DELETE FROM af_execution_invocations WHERE tenant_id=? AND subject_id=? AND request_key=? AND job_purge_at<=UTC_TIMESTAMP(6)"),
		record.TenantID, record.SubjectID, record.RequestKey); err != nil {
		return false, err
	}
	result, err := db.ExecContext(ctx, s.bind(`INSERT INTO af_execution_invocations
        (tenant_id,subject_id,request_key,request_hash,id,status,deadline_at,record_json)
        VALUES (?,?,?,?,?,?,CASE WHEN ?='queued' THEN UTC_TIMESTAMP(6) ELSE ? END,?)`+s.pick("", " ON CONFLICT DO NOTHING")),
		record.TenantID, record.SubjectID, record.RequestKey, record.RequestHash, record.Invocation.ID, record.Invocation.Status, record.Invocation.Status, record.DeadlineAt.UTC(), string(raw))
	var duplicate *mysql.MySQLError
	if errors.As(err, &duplicate) && duplicate.Number == 1062 {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

// A terminal record is immutable. A late process cannot overwrite an already
// interrupted outcome, and an ambiguous database write never triggers a rerun.
func (s *SQLStore) Finish(ctx context.Context, record Record) (bool, error) {
	raw, err := json.Marshal(record)
	if err != nil {
		return false, err
	}
	from := "running"
	if record.Transaction != nil {
		from = "committing"
	}
	if record.Job != nil && record.Transaction != nil {
		result, err := s.DB.ExecContext(ctx, s.bind(`UPDATE af_execution_invocations SET status=?,record_json=?,
			job_purge_at=UTC_TIMESTAMP(6)+INTERVAL 30 DAY
			WHERE tenant_id=? AND subject_id=? AND id=? AND status='committing' AND job_created IS NOT NULL`),
			record.Invocation.Status, string(raw), record.TenantID, record.SubjectID, record.Invocation.ID)
		if err != nil {
			return false, err
		}
		n, err := result.RowsAffected()
		return n == 1, err
	}
	result, err := s.DB.ExecContext(ctx, s.bind("UPDATE af_execution_invocations SET status=?,record_json=? WHERE tenant_id=? AND subject_id=? AND id=? AND status=?"), record.Invocation.Status, string(raw), record.TenantID, record.SubjectID, record.Invocation.ID, from)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}
