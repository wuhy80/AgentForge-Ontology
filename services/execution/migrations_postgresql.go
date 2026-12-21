package execution

import (
	"fmt"
	"strings"

	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
)

// PostgreSQLMigrations is the fresh-database equivalent of MySQL 001–010.
// There are no pre-existing jobs to backfill (005). The storage adapter sets
// UTC. Schedule times remain Unix seconds and schedule_json stays opaque.
var PostgreSQLMigrations = []storage.Migration{
	{ID: "001_execution_invocations", SQL: postgresqlInvocations001()},
	{ID: "002_execution_job_claim", SQL: `CREATE INDEX job_claim
		ON public.af_execution_invocations (status,deadline_at,id)`},
	{ID: "003_execution_job_pending", SQL: `CREATE INDEX job_pending
		ON public.af_execution_invocations (tenant_id,status)`},
	{ID: "004_execution_job_admissions", SQL: `CREATE TABLE public.af_execution_job_admissions (
		tenant_id TEXT COLLATE "C" PRIMARY KEY CHECK (octet_length(tenant_id) <= 128)
	)`},
	{ID: "005_execution_job_history", SQL: `CREATE INDEX job_history
		ON public.af_execution_invocations (tenant_id,subject_id,job_created,id)`},
	{ID: "006_execution_job_retention", SQL: `CREATE INDEX job_retention
		ON public.af_execution_invocations (job_purge_at)`},
	{ID: "007_execution_draft_expiry", SQL: `CREATE INDEX draft_expiry
		ON public.af_execution_invocations (draft_deadline)`},
	{ID: "008_execution_impact_target", SQL: `CREATE INDEX impact_target
		ON public.af_execution_invocations (tenant_id,pending_target)`},
	{ID: "009_execution_impact_implementation", SQL: `CREATE INDEX impact_implementation
		ON public.af_execution_invocations (tenant_id,pending_implementation)`},
	{ID: "010_execution_schedules", SQL: `CREATE TABLE public.af_execution_schedules (
		tenant_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(tenant_id) <= 128),
		subject_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(subject_id) <= 255),
		id TEXT COLLATE "C" NOT NULL CHECK (octet_length(id) <= 36),
		next_at BIGINT NOT NULL,
		expires_at BIGINT NOT NULL,
		schedule_json TEXT NOT NULL,
		request_identity BYTEA CHECK (octet_length(request_identity) = 32),
		stopped BOOLEAN NOT NULL DEFAULT FALSE,
		last_due_at BIGINT NOT NULL DEFAULT 0,
		last_outcome VARCHAR(16) COLLATE "C" NOT NULL DEFAULT '',
		last_job_id TEXT COLLATE "C" NOT NULL DEFAULT '' CHECK (octet_length(last_job_id) <= 36),
		retry_at BIGINT NOT NULL DEFAULT 0,
		ready_at BIGINT GENERATED ALWAYS AS (GREATEST(next_at,retry_at)) STORED,
		PRIMARY KEY (tenant_id,subject_id,id),
		CONSTRAINT schedule_request UNIQUE (tenant_id,subject_id,request_identity)
	)`},
	{ID: "011_execution_schedule_due", SQL: `CREATE INDEX schedule_due
		ON public.af_execution_schedules (next_at,id)`},
	{ID: "012_execution_schedule_expiration", SQL: `CREATE INDEX schedule_expiration
		ON public.af_execution_schedules (expires_at)`},
	{ID: "013_execution_schedule_ready", SQL: `CREATE INDEX schedule_ready
		ON public.af_execution_schedules (stopped,ready_at,id)`},
}

// JSON extraction can decode NUL even in unrelated input or source code.
// In the projection only, encode each escaped backslash as \u005c first
// so literal \\u0000 survives. Map actual NUL escapes to a control that
// fails ID validation. Keep the original text and avoid jsonb numeric casts.
const postgresqlRecordJSON001 = `replace(replace(record_json, '\\', '\u005c'), '\u0000', '\u0001')::json`

func postgresqlInvocations001() string {
	// PostgreSQL 17 cannot chain generated columns. Test job presence directly
	// for draft expiry and pad UTC history keys without losing nanoseconds.
	ddl := `CREATE TABLE public.af_execution_invocations (
		tenant_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(tenant_id) <= 128),
		subject_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(subject_id) <= 255),
		request_key TEXT COLLATE "C" NOT NULL CHECK (octet_length(request_key) <= 128),
		request_hash TEXT COLLATE "C" NOT NULL CHECK (octet_length(request_hash) <= 64),
		id TEXT COLLATE "C" NOT NULL CHECK (octet_length(id) <= 36),
		status VARCHAR(24) COLLATE "C" NOT NULL,
		deadline_at TIMESTAMPTZ NOT NULL,
		record_json TEXT NOT NULL,
		job_attempt INTEGER NOT NULL DEFAULT 0,
		job_created VARCHAR(40) COLLATE "C" GENERATED ALWAYS AS (CASE
			WHEN (@record -> 'job') IS NOT NULL THEN
				left(@record #>> '{invocation,createdAt}',19) || '.' ||
				rpad(substr(rtrim(@record #>> '{invocation,createdAt}','Z'),21),9,'0') || 'Z'
			END) STORED,
		job_purge_at TIMESTAMPTZ,
		draft_deadline TIMESTAMPTZ GENERATED ALWAYS AS (CASE
			WHEN status='running' AND (@record -> 'job') IS NULL
				AND (@record #>> '{invocation,mode}') COLLATE "C" = 'draft'
				AND (@record -> 'transaction') IS NULL
				AND (COALESCE(@record #> '{root,action,sideEffects}',
					@record #> '{root,function,sideEffects}', '""'::json) #>> '{}') COLLATE "C" IN ('','none')
			THEN deadline_at END) STORED,
		` + postgresqlImpactColumn001("pending_target", `@record #> '{invocation,definitionId}'`, `@record #> '{root,id}'`) + `,
		` + postgresqlImpactColumn001("pending_implementation", `@record #> '{function,id}'`,
		`COALESCE(@record #> '{root,action,functionId}', @record #> '{root,id}')`) + `,
		PRIMARY KEY (tenant_id,subject_id,request_key),
		CONSTRAINT invocation_id UNIQUE (tenant_id,id)
	)`
	return strings.ReplaceAll(ddl, "@record", postgresqlRecordJSON001)
}

// Only terminal rows project NULL. A missing, mistyped, inconsistent or
// invalid reference projects the empty string independently of the other reference.
func postgresqlImpactColumn001(name, ref, expected string) string {
	// Match validID under C collation, including Unicode whitespace at either
	// end and the C0/C1 controls that locale-dependent classes can miss.
	id := `((` + ref + `) #>> '{}') COLLATE "C"`
	return fmt.Sprintf(`%[1]s TEXT COLLATE "C" GENERATED ALWAYS AS (CASE
			WHEN status IN ('succeeded','failed','timed_out','canceled','interrupted') THEN NULL
			WHEN json_typeof(%[2]s)='string' AND json_typeof(%[3]s)='string'
				AND %[4]s = ((%[3]s) #>> '{}')
				AND octet_length(%[4]s) BETWEEN 1 AND 128 AND %[4]s <> '*'
				AND strpos(%[4]s,chr(92))=0
				AND %[4]s !~ U&'^[ \00A0\1680\2000-\200A\2028\2029\202F\205F\3000]|[ \00A0\1680\2000-\200A\2028\2029\202F\205F\3000]$|[\0001-\001F\007F-\009F?/#]'
			THEN %[4]s ELSE '' END) STORED`, name, ref, expected, id)
}
