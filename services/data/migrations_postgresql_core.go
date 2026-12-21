package data

import "github.com/wuhy80/AgentForge-Ontology/libs/storage"

// These fresh-database tables include the file-list key (012) and the
// composition lookup (048). Only the projection parses the gate definition.
// Keep the cast inside the outer CASE so malformed text yields NULL. Compare
// the JSON token before unquoting to distinguish true from the string "true".
var postgresCoreMigrations = []storage.Migration{
	{ID: "data_001_gates", SQL: `CREATE TABLE public.af_data_gates (
		tenant_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(tenant_id) <= 128),
		definition_id VARCHAR(64) COLLATE "C" NOT NULL,
		digest VARCHAR(64) COLLATE "C" NOT NULL,
		previous_digest VARCHAR(64) COLLATE "C" NOT NULL,
		operation_id VARCHAR(64) COLLATE "C" NOT NULL,
		status VARCHAR(20) COLLATE "C" NOT NULL,
		definition TEXT NOT NULL,
		storage_signature VARCHAR(64) COLLATE "C" NOT NULL,
		composition_part VARCHAR(36) COLLATE "C" GENERATED ALWAYS AS (
			CASE WHEN definition IS JSON OBJECT THEN
				CASE WHEN (definition::json #> '{link,composition}')::text COLLATE "C" = 'true'
					THEN definition::json #>> '{link,targetSchemaId}'
				END
			END
		) STORED,
		PRIMARY KEY (tenant_id,definition_id),
		CONSTRAINT uq_data_operation_id UNIQUE (operation_id)
	)`},
	{ID: "data_001_gates_composition_target", SQL: `CREATE INDEX ix_data_composition_target
		ON public.af_data_gates (tenant_id,composition_part)`},
	{ID: "data_002_idempotency", SQL: `CREATE TABLE public.af_data_idempotency (
		tenant_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(tenant_id) <= 128),
		schema_id VARCHAR(64) COLLATE "C" NOT NULL,
		subject_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(subject_id) <= 255),
		request_key TEXT COLLATE "C" NOT NULL CHECK (octet_length(request_key) <= 128),
		request_hash VARCHAR(64) COLLATE "C" NOT NULL,
		entity_id VARCHAR(36) COLLATE "C" NOT NULL,
		response TEXT NOT NULL,
		PRIMARY KEY (tenant_id,schema_id,subject_id,request_key)
	)`},
	{ID: "data_003_outbox", SQL: `CREATE TABLE public.af_data_outbox (
		id VARCHAR(36) COLLATE "C" NOT NULL PRIMARY KEY,
		tenant_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(tenant_id) <= 128),
		schema_id VARCHAR(64) COLLATE "C" NOT NULL,
		entity_id VARCHAR(36) COLLATE "C" NOT NULL,
		event_type VARCHAR(40) COLLATE "C" NOT NULL,
		payload TEXT NOT NULL,
		created_at TIMESTAMPTZ(6) NOT NULL DEFAULT statement_timestamp()
	)`},
	{ID: "data_004_sources", SQL: `CREATE TABLE public.af_data_sources (
		tenant_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(tenant_id) <= 128),
		id VARCHAR(36) COLLATE "C" NOT NULL,
		name VARCHAR(128) NOT NULL,
		name_key BYTEA NOT NULL CHECK (octet_length(name_key) <= 512),
		config_json TEXT NOT NULL CHECK (octet_length(config_json) <= 65535),
		secret_cipher TEXT NOT NULL CHECK (octet_length(secret_cipher) <= 65535),
		endpoint_key VARCHAR(64) COLLATE "C" NOT NULL,
		tenant_isolation VARCHAR(16) COLLATE "C" NOT NULL,
		etag VARCHAR(64) COLLATE "C" NOT NULL,
		PRIMARY KEY (tenant_id,id),
		CONSTRAINT uq_data_source_name UNIQUE (tenant_id,name_key)
	)`},
	{ID: "data_004_sources_endpoint", SQL: `CREATE INDEX ix_data_source_endpoint
		ON public.af_data_sources (endpoint_key)`},
	{ID: "data_005_source_guards", SQL: `CREATE TABLE public.af_data_source_guards (
		endpoint_key VARCHAR(64) COLLATE "C" NOT NULL PRIMARY KEY
	)`},
	{ID: "data_006_mapped_steps", SQL: `CREATE TABLE public.af_data_mapped_steps (
		tenant_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(tenant_id) <= 128),
		operation_id VARCHAR(64) COLLATE "C" NOT NULL,
		table_key VARCHAR(64) COLLATE "C" NOT NULL,
		definition_id VARCHAR(64) COLLATE "C" NOT NULL,
		status VARCHAR(20) COLLATE "C" NOT NULL,
		PRIMARY KEY (tenant_id,operation_id,table_key)
	)`},
	{ID: "data_007_mapped_targets", SQL: `CREATE TABLE public.af_data_mapped_targets (
		target_key VARCHAR(64) COLLATE "C" NOT NULL PRIMARY KEY,
		tenant_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(tenant_id) <= 128),
		definition_id VARCHAR(64) COLLATE "C" NOT NULL
	)`},
	{ID: "data_008_write_receipts", SQL: `CREATE TABLE public.af_data_write_receipts (
		tenant_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(tenant_id) <= 128),
		schema_id VARCHAR(64) COLLATE "C" NOT NULL,
		subject_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(subject_id) <= 255),
		operation VARCHAR(32) COLLATE "C" NOT NULL,
		request_key TEXT COLLATE "C" NOT NULL CHECK (octet_length(request_key) <= 128),
		request_hash VARCHAR(64) COLLATE "C" NOT NULL,
		response TEXT NOT NULL,
		PRIMARY KEY (tenant_id,schema_id,subject_id,operation,request_key)
	)`},
	{ID: "data_009_transaction_receipts", SQL: `CREATE TABLE public.af_data_transaction_receipts (
		tenant_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(tenant_id) <= 128),
		subject_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(subject_id) <= 255),
		request_key TEXT COLLATE "C" NOT NULL CHECK (octet_length(request_key) <= 128),
		request_hash VARCHAR(64) COLLATE "C" NOT NULL,
		response TEXT NOT NULL,
		created_at TIMESTAMPTZ(6) NOT NULL DEFAULT statement_timestamp(),
		PRIMARY KEY (tenant_id,subject_id,request_key)
	)`},
	{ID: "data_010_schema_migrations", SQL: `CREATE TABLE public.af_data_schema_migrations (
		tenant_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(tenant_id) <= 128),
		operation_id VARCHAR(64) COLLATE "C" NOT NULL,
		definition_id VARCHAR(64) COLLATE "C" NOT NULL,
		previous_definition TEXT NOT NULL,
		target_digest VARCHAR(64) COLLATE "C" NOT NULL,
		backfilled BOOLEAN NOT NULL DEFAULT FALSE,
		status VARCHAR(20) COLLATE "C" NOT NULL,
		PRIMARY KEY (tenant_id,operation_id)
	)`},
	{ID: "data_011_property_files", SQL: `CREATE TABLE public.af_data_property_files (
		tenant_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(tenant_id) <= 128),
		schema_id VARCHAR(36) COLLATE "C" NOT NULL,
		entity_id VARCHAR(36) COLLATE "C" NOT NULL,
		field_id VARCHAR(36) COLLATE "C" NOT NULL,
		content BYTEA NOT NULL CHECK (octet_length(content) <= 16777215),
		file_id VARCHAR(36) COLLATE "C" NOT NULL DEFAULT '',
		PRIMARY KEY (tenant_id,schema_id,entity_id,field_id,file_id)
	)`},
}
