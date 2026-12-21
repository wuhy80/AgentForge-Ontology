package metadata

import "github.com/wuhy80/AgentForge-Ontology/libs/storage"

// PostgreSQLMigrations creates the final definition schema of MySQL migrations 001–008.
// Use VARCHAR for digests so an empty digest round-trips without CHAR padding.
var PostgreSQLMigrations = []storage.Migration{
	{ID: "meta_001_organizations", SQL: `CREATE TABLE public.af_meta_organizations (
		id VARCHAR(36) COLLATE "C" NOT NULL PRIMARY KEY,
		tenant_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(tenant_id) <= 128),
		kind VARCHAR(16) COLLATE "C" NOT NULL,
		parent_id VARCHAR(36) COLLATE "C" NOT NULL DEFAULT '',
		name VARCHAR(128) NOT NULL,
		name_key BYTEA NOT NULL CHECK (octet_length(name_key) <= 512),
		CONSTRAINT uq_organization_name UNIQUE (tenant_id,kind,parent_id,name_key)
	)`},
	{ID: "meta_002_organization_tenant", SQL: `CREATE INDEX ix_organization_tenant
		ON public.af_meta_organizations (tenant_id,kind,parent_id)`},
	{ID: "meta_003_definitions", SQL: `CREATE TABLE public.af_meta_definitions (
		id VARCHAR(36) COLLATE "C" NOT NULL PRIMARY KEY,
		tenant_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(tenant_id) <= 128),
		category_id VARCHAR(36) COLLATE "C" NOT NULL,
		group_id VARCHAR(36) COLLATE "C" NOT NULL,
		kind VARCHAR(16) COLLATE "C" NOT NULL,
		name VARCHAR(128) NOT NULL,
		name_key BYTEA NOT NULL CHECK (octet_length(name_key) <= 512),
		current_json TEXT,
		current_digest VARCHAR(64) COLLATE "C" NOT NULL DEFAULT '',
		draft_json TEXT,
		draft_digest VARCHAR(64) COLLATE "C" NOT NULL DEFAULT '',
		status VARCHAR(16) COLLATE "C" NOT NULL DEFAULT 'draft',
		CONSTRAINT uq_definition_name UNIQUE (tenant_id,category_id,name_key)
	)`},
	{ID: "meta_004_definition_tenant", SQL: `CREATE INDEX ix_definition_tenant
		ON public.af_meta_definitions (tenant_id,category_id,kind)`},
	{ID: "meta_005_publications", SQL: `CREATE TABLE public.af_meta_publications (
		id VARCHAR(36) COLLATE "C" NOT NULL PRIMARY KEY,
		tenant_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(tenant_id) <= 128),
		definition_id VARCHAR(36) COLLATE "C" NOT NULL,
		candidate_json TEXT NOT NULL,
		candidate_digest VARCHAR(64) COLLATE "C" NOT NULL,
		previous_digest VARCHAR(64) COLLATE "C" NOT NULL,
		status VARCHAR(32) COLLATE "C" NOT NULL,
		error_text TEXT NOT NULL
	)`},
	{ID: "meta_006_publication_tenant", SQL: `CREATE INDEX ix_publication_tenant
		ON public.af_meta_publications (tenant_id,status)`},
	// MySQL 007 allows reusing a publication intent after an earlier attempt.
	{ID: "meta_007_publication_intent", SQL: `CREATE INDEX ix_publication_intent
		ON public.af_meta_publications (tenant_id,definition_id,candidate_digest)`},
	{ID: "meta_008_tenant_guards", SQL: `CREATE TABLE public.af_meta_tenant_guards (
		tenant_id TEXT COLLATE "C" NOT NULL PRIMARY KEY CHECK (octet_length(tenant_id) <= 128),
		publication_id VARCHAR(36) COLLATE "C" NOT NULL DEFAULT ''
	)`},
	{ID: "meta_009_dependencies", SQL: `CREATE TABLE public.af_meta_dependencies (
		tenant_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(tenant_id) <= 128),
		source_id VARCHAR(36) COLLATE "C" NOT NULL,
		target_id VARCHAR(36) COLLATE "C" NOT NULL,
		PRIMARY KEY (tenant_id,source_id,target_id)
	)`},
	{ID: "meta_010_dependency_target", SQL: `CREATE INDEX ix_dependency_target
		ON public.af_meta_dependencies (tenant_id,target_id)`},
	{ID: "meta_011_outbox", SQL: `CREATE TABLE public.af_meta_outbox (
		id VARCHAR(36) COLLATE "C" NOT NULL PRIMARY KEY,
		tenant_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(tenant_id) <= 128),
		event_type VARCHAR(64) COLLATE "C" NOT NULL,
		object_id VARCHAR(36) COLLATE "C" NOT NULL,
		payload TEXT NOT NULL,
		created_at TIMESTAMPTZ(6) NOT NULL DEFAULT statement_timestamp()
	)`},
	{ID: "meta_012_outbox_tenant", SQL: `CREATE INDEX ix_outbox_tenant
		ON public.af_meta_outbox (tenant_id,created_at)`},
	{ID: "meta_013_schema_family_publications", SQL: `CREATE TABLE public.af_meta_schema_family_publications (
		tenant_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(tenant_id) <= 128),
		operation_id VARCHAR(36) COLLATE "C" NOT NULL,
		root_id VARCHAR(36) COLLATE "C" NOT NULL,
		plan_etag VARCHAR(64) COLLATE "C" NOT NULL,
		root_draft_digest VARCHAR(64) COLLATE "C" NOT NULL,
		manifest_json TEXT NOT NULL,
		ancestors_json TEXT NOT NULL,
		actor TEXT COLLATE "C" NOT NULL CHECK (octet_length(actor) <= 255),
		PRIMARY KEY (tenant_id,operation_id)
	)`},
	{ID: "meta_014_family_root", SQL: `CREATE INDEX ix_family_root
		ON public.af_meta_schema_family_publications (tenant_id,root_id,plan_etag)`},
}
