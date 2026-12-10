package execution

import (
	"fmt"

	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
)

// Only an explicit -migrate command or an opted-in integration test applies
// this service's tables. Normal requests and startup never create tables.
var Migrations = []storage.Migration{
	{ID: "001_execution_invocations", SQL: `CREATE TABLE af_execution_invocations (
		tenant_id varbinary(128) NOT NULL,
		subject_id varbinary(255) NOT NULL,
		request_key varbinary(128) NOT NULL,
		request_hash char(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
		id char(36) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
		status varchar(24) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
		deadline_at datetime(6) NOT NULL,
		record_json longtext NOT NULL,
		PRIMARY KEY (tenant_id,subject_id,request_key),
		UNIQUE KEY invocation_id (tenant_id,id)
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin`},
	{ID: "002_execution_job_leases", SQL: `ALTER TABLE af_execution_invocations
		ADD COLUMN job_attempt INT NOT NULL DEFAULT 0,
		ADD KEY job_claim (status,deadline_at,id),
		ADD KEY job_pending (tenant_id,status)`},
	{ID: "003_execution_job_admissions", SQL: `CREATE TABLE af_execution_job_admissions (
		tenant_id VARBINARY(128) NOT NULL PRIMARY KEY
	) ENGINE=InnoDB`},
	{ID: "004_execution_job_history", SQL: `ALTER TABLE af_execution_invocations
		ADD COLUMN job_created VARCHAR(40) CHARACTER SET ascii COLLATE ascii_bin
			GENERATED ALWAYS AS (IF(JSON_EXTRACT(record_json,'$.job') IS NULL,NULL,
				CONCAT(LEFT(JSON_UNQUOTE(JSON_EXTRACT(record_json,'$.invocation.createdAt')),19),'.',
				RPAD(SUBSTRING(REPLACE(JSON_UNQUOTE(JSON_EXTRACT(record_json,'$.invocation.createdAt')),'Z',''),21),9,'0'),'Z'))) STORED,
		ADD COLUMN job_purge_at DATETIME(6) NULL,
		ADD KEY job_history (tenant_id,subject_id,job_created,id),
		ADD KEY job_retention (job_purge_at)`},
	{ID: "005_execution_existing_job_retention", SQL: `UPDATE af_execution_invocations
		SET job_purge_at=UTC_TIMESTAMP(6)+INTERVAL 30 DAY
		WHERE job_created IS NOT NULL AND status NOT IN ('queued','job_running') AND job_purge_at IS NULL`},
	{ID: "006_execution_schedules", SQL: `CREATE TABLE af_execution_schedules (
		tenant_id VARBINARY(128) NOT NULL,
		subject_id VARBINARY(255) NOT NULL,
		id CHAR(36) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
		next_at BIGINT NOT NULL,
		expires_at BIGINT NOT NULL,
		schedule_json LONGTEXT NOT NULL,
		PRIMARY KEY (tenant_id,subject_id,id),
		KEY schedule_due (next_at,id)
	) ENGINE=InnoDB`},
	{ID: "007_execution_schedule_requests", SQL: `ALTER TABLE af_execution_schedules
		ADD COLUMN request_identity BINARY(32) NULL,
		ADD COLUMN stopped BOOLEAN NOT NULL DEFAULT FALSE,
		ADD UNIQUE KEY schedule_request (tenant_id,subject_id,request_identity),
		ADD KEY schedule_expiration (expires_at)`},
	{ID: "008_execution_draft_deadlines", SQL: `ALTER TABLE af_execution_invocations
		ADD COLUMN draft_deadline DATETIME(6) GENERATED ALWAYS AS (CASE
			WHEN status='running' AND job_created IS NULL
				AND JSON_UNQUOTE(JSON_EXTRACT(record_json,'$.invocation.mode'))='draft'
				AND JSON_EXTRACT(record_json,'$.transaction') IS NULL
				AND COALESCE(JSON_UNQUOTE(JSON_EXTRACT(record_json,'$.root.action.sideEffects')),
					JSON_UNQUOTE(JSON_EXTRACT(record_json,'$.root.function.sideEffects')),'') IN ('','none')
			THEN deadline_at END) VIRTUAL,
		ADD KEY draft_expiry (draft_deadline)`},
	{ID: "009_execution_impact_indexes", SQL: `ALTER TABLE af_execution_invocations
		` + impactColumn009("pending_target", "$.invocation.definitionId", `JSON_EXTRACT(record_json,'$.root.id')`) + `,
		` + impactColumn009("pending_implementation", "$.function.id", `COALESCE(JSON_EXTRACT(record_json,'$.root.action.functionId'),JSON_EXTRACT(record_json,'$.root.id'))`) + `,
		ADD KEY impact_target (tenant_id,pending_target),
		ADD KEY impact_implementation (tenant_id,pending_implementation)`},
	{ID: "010_execution_schedule_triggers", SQL: `ALTER TABLE af_execution_schedules
		ADD COLUMN last_due_at BIGINT NOT NULL DEFAULT 0,
		ADD COLUMN last_outcome VARCHAR(16) CHARACTER SET ascii NOT NULL DEFAULT '',
		ADD COLUMN last_job_id CHAR(36) CHARACTER SET ascii NOT NULL DEFAULT '',
		ADD COLUMN retry_at BIGINT NOT NULL DEFAULT 0,
		ADD COLUMN ready_at BIGINT GENERATED ALWAYS AS (GREATEST(next_at,retry_at)) VIRTUAL,
		ADD KEY schedule_ready (stopped,ready_at,id)`},
}

// Freeze the two projections with the migration. NULL marks a terminal row
// and the empty string marks a reference that cannot establish absence.
func impactColumn009(name, path, expected string) string {
	ref := "JSON_EXTRACT(record_json,'" + path + "')"
	id := "JSON_UNQUOTE(" + ref + ")"
	return fmt.Sprintf(`ADD COLUMN %s VARBINARY(128) GENERATED ALWAYS AS (CASE
		WHEN status IN ('succeeded','failed','timed_out','canceled','interrupted') THEN NULL
		WHEN JSON_TYPE(%s)='STRING' AND %s=%s
			AND OCTET_LENGTH(%s) BETWEEN 1 AND 128 AND %s<>'*'
			AND LOCATE(CHAR(92),%s)=0 AND NOT REGEXP_LIKE(%s,'^[[:space:]]|[[:space:]]$|[[:cntrl:]?/#]')
		THEN %s ELSE '' END) VIRTUAL`, name, ref, ref, expected, id, id, id, id, id)
}
