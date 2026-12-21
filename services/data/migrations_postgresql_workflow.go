package data

import "github.com/wuhy80/AgentForge-Ontology/libs/storage"

// postgresWorkflowMigrations folds later changes into the original tables.
// The lifecycle computation queue references the outbox created by data_003.
var postgresWorkflowMigrations = []storage.Migration{
	{ID: "data_013_record_comments", SQL: `CREATE TABLE public.af_data_record_comments (
		tenant_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(tenant_id) <= 128),
		schema_id VARCHAR(36) COLLATE "C" NOT NULL,
		entity_id VARCHAR(36) COLLATE "C" NOT NULL,
		id VARCHAR(36) COLLATE "C" NOT NULL,
		author TEXT COLLATE "C" NOT NULL CHECK (octet_length(author) <= 255),
		parent_id VARCHAR(36) COLLATE "C" NOT NULL,
		body TEXT NOT NULL CHECK (octet_length(body) <= 65535),
		created_at TIMESTAMPTZ(6) NOT NULL,
		etag VARCHAR(36) COLLATE "C" NOT NULL,
		PRIMARY KEY (tenant_id,schema_id,entity_id,id)
	)`},
	{ID: "data_013_record_comments_thread_order", SQL: `CREATE INDEX ix_data_record_comments_thread_order
		ON public.af_data_record_comments (tenant_id,schema_id,entity_id,created_at,id)`},
	{ID: "data_013_record_comments_author", SQL: `CREATE INDEX ix_data_record_comments_author
		ON public.af_data_record_comments (tenant_id,author)`},
	{ID: "data_013_record_comments_parent", SQL: `CREATE INDEX ix_data_record_comments_parent
		ON public.af_data_record_comments (tenant_id,schema_id,entity_id,parent_id)`},
	{ID: "data_014_comment_reply_reads", SQL: `CREATE TABLE public.af_data_comment_reply_reads (
		tenant_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(tenant_id) <= 128),
		schema_id VARCHAR(36) COLLATE "C" NOT NULL,
		entity_id VARCHAR(36) COLLATE "C" NOT NULL,
		reply_id VARCHAR(36) COLLATE "C" NOT NULL,
		subject_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(subject_id) <= 255),
		PRIMARY KEY (tenant_id,schema_id,entity_id,reply_id,subject_id)
	)`},
	{ID: "data_016_record_follows", SQL: `CREATE TABLE public.af_data_record_follows (
		tenant_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(tenant_id) <= 128),
		schema_id VARCHAR(36) COLLATE "C" NOT NULL,
		entity_id VARCHAR(36) COLLATE "C" NOT NULL,
		subject_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(subject_id) <= 255),
		PRIMARY KEY (tenant_id,schema_id,entity_id,subject_id)
	)`},
	{ID: "data_017_record_notices", SQL: `CREATE TABLE public.af_data_record_notices (
		tenant_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(tenant_id) <= 128),
		subject_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(subject_id) <= 255),
		id VARCHAR(36) COLLATE "C" NOT NULL,
		schema_id VARCHAR(36) COLLATE "C" NOT NULL,
		entity_id VARCHAR(36) COLLATE "C" NOT NULL,
		created_at TIMESTAMPTZ(6) NOT NULL,
		is_read BOOLEAN NOT NULL DEFAULT FALSE,
		kind VARCHAR(32) COLLATE "C" NOT NULL DEFAULT 'record_updated',
		field_id VARCHAR(36) COLLATE "C" NOT NULL DEFAULT '',
		failure_code VARCHAR(32) COLLATE "C" NOT NULL DEFAULT '',
		PRIMARY KEY (tenant_id,subject_id,id)
	)`},
	{ID: "data_017_record_notices_target", SQL: `CREATE INDEX ix_data_record_notices_target
		ON public.af_data_record_notices (tenant_id,schema_id,entity_id)`},
	{ID: "data_017_record_notices_inbox", SQL: `CREATE INDEX ix_data_record_notices_inbox
		ON public.af_data_record_notices (tenant_id,subject_id,created_at,id)`},
	{ID: "data_019_record_approvals", SQL: `CREATE TABLE public.af_data_record_approvals (
		tenant_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(tenant_id) <= 128),
		schema_id VARCHAR(36) COLLATE "C" NOT NULL,
		entity_id VARCHAR(36) COLLATE "C" NOT NULL,
		id VARCHAR(36) COLLATE "C" NOT NULL,
		assignee TEXT COLLATE "C" NOT NULL CHECK (octet_length(assignee) <= 255),
		submitted_by TEXT COLLATE "C" NOT NULL CHECK (octet_length(submitted_by) <= 255),
		submitted_at TIMESTAMPTZ(6) NOT NULL,
		decided_at TIMESTAMPTZ(6),
		state VARCHAR(16) COLLATE "C" NOT NULL,
		note TEXT NOT NULL CHECK (octet_length(note) <= 65535),
		lifecycle_binding JSON,
		revision BIGINT NOT NULL DEFAULT 0,
		PRIMARY KEY (tenant_id,schema_id,entity_id,id)
	)`},
	{ID: "data_019_record_approvals_pending", SQL: `CREATE INDEX ix_data_record_approvals_pending
		ON public.af_data_record_approvals (tenant_id,schema_id,entity_id,state)`},
	{ID: "data_021_record_lifecycles", SQL: `CREATE TABLE public.af_data_record_lifecycles (
		tenant_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(tenant_id) <= 128),
		schema_id VARCHAR(36) COLLATE "C" NOT NULL,
		entity_id VARCHAR(36) COLLATE "C" NOT NULL,
		stage_id VARCHAR(36) COLLATE "C" NOT NULL,
		updated_at TIMESTAMPTZ(6) NOT NULL,
		updated_by TEXT COLLATE "C" NOT NULL CHECK (octet_length(updated_by) <= 255),
		PRIMARY KEY (tenant_id,schema_id,entity_id)
	)`},
	{ID: "data_022_record_lifecycle_runs", SQL: `CREATE TABLE public.af_data_record_lifecycle_runs (
		tenant_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(tenant_id) <= 128),
		schema_id VARCHAR(36) COLLATE "C" NOT NULL,
		entity_id VARCHAR(36) COLLATE "C" NOT NULL,
		id VARCHAR(36) COLLATE "C" NOT NULL,
		transition_id VARCHAR(36) COLLATE "C" NOT NULL,
		from_stage_id VARCHAR(36) COLLATE "C" NOT NULL,
		to_stage_id VARCHAR(36) COLLATE "C" NOT NULL,
		actor TEXT COLLATE "C" NOT NULL CHECK (octet_length(actor) <= 255),
		note VARCHAR(2048) NOT NULL,
		created_at TIMESTAMPTZ(6) NOT NULL,
		notification_failed BOOLEAN NOT NULL DEFAULT FALSE,
		notification_failure_code VARCHAR(32) COLLATE "C" NOT NULL DEFAULT '',
		notification_retry_at TIMESTAMPTZ(6) NOT NULL DEFAULT '2000-01-01 00:00:00+00',
		event_type VARCHAR(40) COLLATE "C" NOT NULL DEFAULT 'record.lifecycle.transitioned',
		automatic BOOLEAN NOT NULL DEFAULT FALSE,
		PRIMARY KEY (tenant_id,schema_id,entity_id,id)
	)`},
	{ID: "data_022_record_lifecycle_runs_run_order", SQL: `CREATE INDEX ix_data_record_lifecycle_runs_run_order
		ON public.af_data_record_lifecycle_runs (tenant_id,schema_id,entity_id,created_at,id)`},
	{ID: "data_022_record_lifecycle_runs_notice_retry", SQL: `CREATE INDEX ix_data_record_lifecycle_runs_notice_retry
		ON public.af_data_record_lifecycle_runs (notification_failed,notification_retry_at)`},
	{ID: "data_028_lifecycle_computations", SQL: `CREATE TABLE public.af_data_lifecycle_computations (
		id VARCHAR(36) COLLATE "C" NOT NULL PRIMARY KEY,
		fingerprint VARCHAR(64) COLLATE "C" NOT NULL,
		expires_at TIMESTAMPTZ(6) NOT NULL,
		retry_at TIMESTAMPTZ(6) NOT NULL DEFAULT statement_timestamp(),
		status VARCHAR(16) COLLATE "C" NOT NULL,
		invocation_id VARCHAR(36) COLLATE "C" NOT NULL DEFAULT '',
		failure_code VARCHAR(64) COLLATE "C" NOT NULL DEFAULT '',
		revision INTEGER NOT NULL DEFAULT 0,
		retry_generation INTEGER NOT NULL DEFAULT 0,
		FOREIGN KEY (id) REFERENCES public.af_data_outbox (id) ON DELETE CASCADE
	)`},
	{ID: "data_028_lifecycle_computations_queue", SQL: `CREATE INDEX ix_data_lifecycle_computations_queue
		ON public.af_data_lifecycle_computations (status,retry_at,id)`},
	{ID: "data_037_approval_transfers", SQL: `CREATE TABLE public.af_data_approval_transfers (
		tenant_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(tenant_id) <= 128),
		schema_id VARCHAR(36) COLLATE "C" NOT NULL,
		entity_id VARCHAR(36) COLLATE "C" NOT NULL,
		approval_id VARCHAR(36) COLLATE "C" NOT NULL,
		id VARCHAR(36) COLLATE "C" NOT NULL,
		actor TEXT COLLATE "C" NOT NULL CHECK (octet_length(actor) <= 255),
		from_assignee TEXT COLLATE "C" NOT NULL CHECK (octet_length(from_assignee) <= 255),
		to_assignee TEXT COLLATE "C" NOT NULL CHECK (octet_length(to_assignee) <= 255),
		note VARCHAR(2048) NOT NULL,
		request_hash VARCHAR(64) COLLATE "C" NOT NULL,
		result_etag VARCHAR(64) COLLATE "C" NOT NULL,
		created_at TIMESTAMPTZ(6) NOT NULL,
		PRIMARY KEY (tenant_id,schema_id,entity_id,approval_id,id),
		FOREIGN KEY (tenant_id,schema_id,entity_id,approval_id)
			REFERENCES public.af_data_record_approvals (tenant_id,schema_id,entity_id,id) ON DELETE CASCADE
	)`},
	{ID: "data_037_approval_transfers_history", SQL: `CREATE INDEX ix_data_approval_transfers_history
		ON public.af_data_approval_transfers (tenant_id,schema_id,entity_id,approval_id,created_at,id)`},
	{ID: "data_038_approval_reminders", SQL: `CREATE TABLE public.af_data_approval_reminders (
		tenant_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(tenant_id) <= 128),
		schema_id VARCHAR(36) COLLATE "C" NOT NULL,
		entity_id VARCHAR(36) COLLATE "C" NOT NULL,
		approval_id VARCHAR(36) COLLATE "C" NOT NULL,
		id VARCHAR(36) COLLATE "C" NOT NULL,
		actor TEXT COLLATE "C" NOT NULL CHECK (octet_length(actor) <= 255),
		assignee TEXT COLLATE "C" NOT NULL CHECK (octet_length(assignee) <= 255),
		notice_id VARCHAR(36) COLLATE "C" NOT NULL,
		request_hash VARCHAR(64) COLLATE "C" NOT NULL,
		created_at TIMESTAMPTZ(6) NOT NULL,
		PRIMARY KEY (tenant_id,schema_id,entity_id,approval_id,id),
		FOREIGN KEY (tenant_id,schema_id,entity_id,approval_id)
			REFERENCES public.af_data_record_approvals (tenant_id,schema_id,entity_id,id) ON DELETE CASCADE
	)`},
	{ID: "data_038_approval_reminders_cooldown", SQL: `CREATE INDEX ix_data_approval_reminders_cooldown
		ON public.af_data_approval_reminders (tenant_id,schema_id,entity_id,approval_id,created_at)`},
	{ID: "data_039_approval_delegations", SQL: `CREATE TABLE public.af_data_approval_delegations (
		tenant_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(tenant_id) <= 128),
		schema_id VARCHAR(36) COLLATE "C" NOT NULL,
		entity_id VARCHAR(36) COLLATE "C" NOT NULL,
		approval_id VARCHAR(36) COLLATE "C" NOT NULL,
		id VARCHAR(36) COLLATE "C" NOT NULL,
		operation VARCHAR(16) COLLATE "C" NOT NULL,
		actor TEXT COLLATE "C" NOT NULL CHECK (octet_length(actor) <= 255),
		delegate_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(delegate_id) <= 255),
		expires_at TIMESTAMPTZ(6) NOT NULL,
		note VARCHAR(2048) NOT NULL,
		request_hash VARCHAR(64) COLLATE "C" NOT NULL,
		result_etag VARCHAR(64) COLLATE "C" NOT NULL,
		created_at TIMESTAMPTZ(6) NOT NULL,
		PRIMARY KEY (tenant_id,schema_id,entity_id,approval_id,id),
		FOREIGN KEY (tenant_id,schema_id,entity_id,approval_id)
			REFERENCES public.af_data_record_approvals (tenant_id,schema_id,entity_id,id) ON DELETE CASCADE
	)`},
	{ID: "data_039_approval_delegations_history", SQL: `CREATE INDEX ix_data_approval_delegations_history
		ON public.af_data_approval_delegations (tenant_id,schema_id,entity_id,approval_id,created_at,id)`},
	{ID: "data_040_approval_reminder_jobs", SQL: `CREATE TABLE public.af_data_approval_reminder_jobs (
		tenant_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(tenant_id) <= 128),
		schema_id VARCHAR(36) COLLATE "C" NOT NULL,
		entity_id VARCHAR(36) COLLATE "C" NOT NULL,
		approval_id VARCHAR(36) COLLATE "C" NOT NULL,
		request_key VARCHAR(36) COLLATE "C" NOT NULL,
		state VARCHAR(16) COLLATE "C" NOT NULL,
		next_at TIMESTAMPTZ(6) NOT NULL,
		ends_at TIMESTAMPTZ(6) NOT NULL,
		interval_minutes INTEGER NOT NULL,
		max_sends INTEGER NOT NULL,
		sent INTEGER NOT NULL DEFAULT 0,
		revision BIGINT NOT NULL DEFAULT 0,
		last_failure VARCHAR(40) COLLATE "C" NOT NULL DEFAULT '',
		PRIMARY KEY (tenant_id,schema_id,entity_id,approval_id),
		FOREIGN KEY (tenant_id,schema_id,entity_id,approval_id)
			REFERENCES public.af_data_record_approvals (tenant_id,schema_id,entity_id,id) ON DELETE CASCADE
	)`},
	{ID: "data_040_approval_reminder_jobs_due", SQL: `CREATE INDEX ix_data_approval_reminder_jobs_due
		ON public.af_data_approval_reminder_jobs (state,next_at)`},
}
