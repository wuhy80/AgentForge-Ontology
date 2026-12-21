package data

import "github.com/wuhy80/AgentForge-Ontology/libs/storage"

// Fresh PostgreSQL tables retain the original creation numbers. Saved query
// sharing (030) and CSV changes (031–033) are part of the initial table shapes.
var postgresRecordMigrations = []storage.Migration{
	{ID: "data_011_saved_query_owners", SQL: `CREATE TABLE public.af_data_saved_query_owners (
		tenant_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(tenant_id) <= 128),
		user_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(user_id) <= 255),
		PRIMARY KEY (tenant_id,user_id)
	)`},
	{ID: "data_012_saved_queries", SQL: `CREATE TABLE public.af_data_saved_queries (
		tenant_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(tenant_id) <= 128),
		user_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(user_id) <= 255),
		id VARCHAR(36) COLLATE "C" NOT NULL,
		name VARCHAR(128) NOT NULL,
		name_key BYTEA NOT NULL CHECK (octet_length(name_key) <= 512),
		template_json TEXT NOT NULL CHECK (octet_length(template_json) <= 16777215),
		etag VARCHAR(64) COLLATE "C" NOT NULL,
		created_at TIMESTAMPTZ(6) NOT NULL,
		updated_at TIMESTAMPTZ(6) NOT NULL,
		share_group_id VARCHAR(36) COLLATE "C",
		PRIMARY KEY (tenant_id,user_id,id),
		CONSTRAINT uq_data_saved_query_name UNIQUE (tenant_id,user_id,name_key)
	)`},
	{ID: "data_012_saved_queries_share_group", SQL: `CREATE INDEX ix_data_saved_queries_share_group
		ON public.af_data_saved_queries (tenant_id,share_group_id,id)`},
	{ID: "data_026_csv_import_owners", SQL: `CREATE TABLE public.af_data_csv_import_owners (
		tenant_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(tenant_id) <= 128),
		subject_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(subject_id) <= 255),
		PRIMARY KEY (tenant_id,subject_id)
	)`},
	{ID: "data_027_csv_imports", SQL: `CREATE TABLE public.af_data_csv_imports (
		tenant_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(tenant_id) <= 128),
		subject_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(subject_id) <= 255),
		id VARCHAR(36) COLLATE "C" NOT NULL,
		schema_id VARCHAR(36) COLLATE "C" NOT NULL,
		schema_etag VARCHAR(128) COLLATE "C" NOT NULL,
		request_hash VARCHAR(64) COLLATE "C" NOT NULL,
		fingerprint VARCHAR(64) COLLATE "C" NOT NULL,
		status VARCHAR(16) COLLATE "C" NOT NULL DEFAULT 'queued',
		chunk_data BYTEA CHECK (octet_length(chunk_data) <= 16777215),
		error_json JSON,
		next_chunk INTEGER NOT NULL DEFAULT 0,
		total_chunks INTEGER NOT NULL,
		revision INTEGER NOT NULL DEFAULT 0,
		retry_at TIMESTAMPTZ(6) NOT NULL DEFAULT statement_timestamp(),
		expires_at TIMESTAMPTZ(6) NOT NULL,
		skipped_rows JSON,
		mapped_target JSON,
		mapped_pending VARCHAR(64) COLLATE "C" NOT NULL DEFAULT '',
		control_revision BIGINT NOT NULL DEFAULT 0,
		PRIMARY KEY (tenant_id,subject_id,id)
	)`},
	{ID: "data_027_csv_imports_worker_queue", SQL: `CREATE INDEX ix_data_csv_imports_worker_queue
		ON public.af_data_csv_imports (status,retry_at,id)`},
	{ID: "data_027_csv_imports_expiration", SQL: `CREATE INDEX ix_data_csv_imports_expiration
		ON public.af_data_csv_imports (status,expires_at)`},
	{ID: "data_035_saved_query_snapshots", SQL: `CREATE TABLE public.af_data_saved_query_snapshots (
		tenant_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(tenant_id) <= 128),
		user_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(user_id) <= 255),
		template_owner TEXT COLLATE "C" NOT NULL CHECK (octet_length(template_owner) <= 255),
		template_id VARCHAR(36) COLLATE "C" NOT NULL,
		template_etag VARCHAR(64) COLLATE "C" NOT NULL,
		config_id VARCHAR(36) COLLATE "C" NOT NULL,
		fingerprint VARCHAR(64) COLLATE "C" NOT NULL,
		params BYTEA NOT NULL CHECK (octet_length(params) <= 65535),
		interval_minutes INTEGER NOT NULL,
		payload BYTEA NOT NULL CHECK (octet_length(payload) <= 16777215),
		result_revision BIGINT NOT NULL DEFAULT 1,
		checked_at TIMESTAMPTZ(6) NOT NULL,
		due_at TIMESTAMPTZ(6),
		lease_id VARCHAR(36) COLLATE "C",
		expires_at TIMESTAMPTZ(6) NOT NULL,
		failed BOOLEAN NOT NULL DEFAULT FALSE,
		PRIMARY KEY (tenant_id,user_id,template_id),
		FOREIGN KEY (tenant_id,template_owner,template_id)
			REFERENCES public.af_data_saved_queries (tenant_id,user_id,id) ON DELETE CASCADE
	)`},
	{ID: "data_035_saved_query_snapshots_due", SQL: `CREATE INDEX ix_data_saved_query_snapshots_due
		ON public.af_data_saved_query_snapshots (due_at)`},
	{ID: "data_035_saved_query_snapshots_expiry", SQL: `CREATE INDEX ix_data_saved_query_snapshots_expiry
		ON public.af_data_saved_query_snapshots (expires_at)`},
	{ID: "data_035_saved_query_snapshots_template", SQL: `CREATE INDEX ix_data_saved_query_snapshots_template
		ON public.af_data_saved_query_snapshots (tenant_id,template_owner,template_id)`},
	// History uses the full uint64 range, including ordinals above MaxInt64.
	{ID: "data_042_record_history", SQL: `CREATE TABLE public.af_data_record_history (
		tenant_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(tenant_id) <= 128),
		schema_id VARCHAR(36) COLLATE "C" NOT NULL,
		entity_id VARCHAR(36) COLLATE "C" NOT NULL,
		id VARCHAR(36) COLLATE "C" NOT NULL,
		ordinal NUMERIC(20,0) NOT NULL CHECK (ordinal BETWEEN 0 AND 18446744073709551615),
		operation VARCHAR(16) COLLATE "C" NOT NULL,
		actor_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(actor_id) <= 255),
		schema_digest VARCHAR(64) COLLATE "C" NOT NULL,
		before_json TEXT,
		after_json TEXT,
		restored_from VARCHAR(36) COLLATE "C",
		created_at TIMESTAMPTZ(6) NOT NULL,
		PRIMARY KEY (tenant_id,schema_id,entity_id,id),
		CONSTRAINT uq_data_record_history_revision_order UNIQUE (tenant_id,schema_id,entity_id,ordinal)
	)`},
	{ID: "data_043_schema_families", SQL: `CREATE TABLE public.af_data_schema_families (
		tenant_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(tenant_id) <= 128),
		operation_id VARCHAR(36) COLLATE "C" NOT NULL,
		root_id VARCHAR(36) COLLATE "C" NOT NULL,
		manifest_digest VARCHAR(64) COLLATE "C" NOT NULL,
		manifest_json TEXT NOT NULL,
		status VARCHAR(20) COLLATE "C" NOT NULL,
		PRIMARY KEY (tenant_id,operation_id)
	)`},
	{ID: "data_044_schema_family_members", SQL: `CREATE TABLE public.af_data_schema_family_members (
		tenant_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(tenant_id) <= 128),
		definition_id VARCHAR(36) COLLATE "C" NOT NULL,
		family_operation_id VARCHAR(36) COLLATE "C" NOT NULL,
		member_operation_id VARCHAR(36) COLLATE "C" NOT NULL,
		PRIMARY KEY (tenant_id,definition_id),
		CONSTRAINT uq_data_schema_family_member_operation UNIQUE (tenant_id,member_operation_id),
		FOREIGN KEY (tenant_id,family_operation_id)
			REFERENCES public.af_data_schema_families (tenant_id,operation_id)
	)`},
	{ID: "data_044_schema_family_members_family", SQL: `CREATE INDEX ix_data_schema_family_members_family
		ON public.af_data_schema_family_members (tenant_id,family_operation_id)`},
	{ID: "data_045_semantic_vectors", SQL: `CREATE TABLE public.af_data_semantic_vectors (
		tenant_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(tenant_id) <= 128),
		schema_id VARCHAR(36) COLLATE "C" NOT NULL,
		entity_id VARCHAR(36) COLLATE "C" NOT NULL,
		field_id VARCHAR(36) COLLATE "C" NOT NULL,
		chunk_index INTEGER NOT NULL,
		provider_key VARCHAR(64) COLLATE "C" NOT NULL,
		content_hash VARCHAR(64) COLLATE "C" NOT NULL,
		vector_json TEXT NOT NULL CHECK (octet_length(vector_json) <= 16777215),
		updated_at TIMESTAMPTZ(6) NOT NULL DEFAULT statement_timestamp(),
		PRIMARY KEY (tenant_id,schema_id,entity_id,field_id,chunk_index,provider_key)
	)`},
	{ID: "data_046_composition_locks", SQL: `CREATE TABLE public.af_data_composition_locks (
		tenant_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(tenant_id) <= 128),
		PRIMARY KEY (tenant_id)
	)`},
	{ID: "data_047_composition_owners", SQL: `CREATE TABLE public.af_data_composition_owners (
		tenant_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(tenant_id) <= 128),
		part_schema VARCHAR(36) COLLATE "C" NOT NULL,
		part_id VARCHAR(36) COLLATE "C" NOT NULL,
		whole_schema VARCHAR(36) COLLATE "C" NOT NULL,
		whole_id VARCHAR(36) COLLATE "C" NOT NULL,
		link_id VARCHAR(36) COLLATE "C" NOT NULL,
		edge_id VARCHAR(36) COLLATE "C" NOT NULL,
		PRIMARY KEY (tenant_id,part_schema,part_id),
		CONSTRAINT uq_data_composition_edge UNIQUE (tenant_id,link_id,edge_id)
	)`},
}
