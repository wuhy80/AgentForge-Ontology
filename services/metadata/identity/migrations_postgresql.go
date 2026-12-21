package identity

import "github.com/wuhy80/AgentForge-Ontology/libs/storage"

// PostgreSQLMigrations contains only the identity DDL for Metadata.
// The OAuth registration guard and login budget key are seeded separately.
var PostgreSQLMigrations = []storage.Migration{
	{ID: "identity_001_tenants", SQL: `CREATE TABLE public.af_identity_tenants (
		tenant_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(tenant_id) <= 128) PRIMARY KEY,
		authorization_state VARCHAR(64) COLLATE "C" NOT NULL,
		current_policy TEXT NOT NULL,
		draft_policy TEXT NULL,
		policy_etag VARCHAR(64) COLLATE "C" NOT NULL
	)`},
	{ID: "identity_002_users", SQL: `CREATE TABLE public.af_identity_users (
		id VARCHAR(36) COLLATE "C" NOT NULL PRIMARY KEY,
		tenant_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(tenant_id) <= 128),
		username VARCHAR(128) NOT NULL,
		username_key BYTEA NOT NULL CHECK (octet_length(username_key) <= 512),
		display_name VARCHAR(128) NOT NULL,
		password_hash VARCHAR(100) COLLATE "C" NOT NULL,
		enabled BOOLEAN NOT NULL,
		administrator BOOLEAN NOT NULL,
		role_ids TEXT NOT NULL,
		etag VARCHAR(64) COLLATE "C" NOT NULL,
		CONSTRAINT uq_identity_username UNIQUE (tenant_id,username_key)
	)`},
	{ID: "identity_003_users_tenant", SQL: `CREATE INDEX ix_identity_users_tenant
		ON public.af_identity_users (tenant_id,id)`},
	{ID: "identity_004_roles", SQL: `CREATE TABLE public.af_identity_roles (
		id VARCHAR(36) COLLATE "C" NOT NULL PRIMARY KEY,
		tenant_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(tenant_id) <= 128),
		name VARCHAR(128) NOT NULL,
		name_key BYTEA NOT NULL CHECK (octet_length(name_key) <= 512),
		description TEXT NOT NULL,
		etag VARCHAR(64) COLLATE "C" NOT NULL,
		CONSTRAINT uq_identity_role_name UNIQUE (tenant_id,name_key)
	)`},
	{ID: "identity_005_roles_tenant", SQL: `CREATE INDEX ix_identity_roles_tenant
		ON public.af_identity_roles (tenant_id,id)`},
	{ID: "identity_006_sessions", SQL: `CREATE TABLE public.af_identity_sessions (
		token_hash VARCHAR(64) COLLATE "C" NOT NULL PRIMARY KEY,
		tenant_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(tenant_id) <= 128),
		user_id VARCHAR(36) COLLATE "C" NOT NULL,
		csrf_token VARCHAR(64) COLLATE "C" NOT NULL,
		expires_at BIGINT NOT NULL
	)`},
	{ID: "identity_007_sessions_user", SQL: `CREATE INDEX ix_identity_sessions_user
		ON public.af_identity_sessions (tenant_id,user_id)`},
	{ID: "identity_008_sessions_expiry", SQL: `CREATE INDEX ix_identity_sessions_expiry
		ON public.af_identity_sessions (expires_at)`},
	{ID: "identity_009_audit", SQL: `CREATE TABLE public.af_identity_audit (
		id VARCHAR(36) COLLATE "C" NOT NULL PRIMARY KEY,
		tenant_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(tenant_id) <= 128),
		actor_id VARCHAR(36) COLLATE "C" NOT NULL,
		operation VARCHAR(64) NOT NULL,
		target_id VARCHAR(128) COLLATE "C" NOT NULL,
		created_at TIMESTAMPTZ(6) NOT NULL DEFAULT statement_timestamp()
	)`},
	{ID: "identity_010_audit_tenant", SQL: `CREATE INDEX ix_identity_audit_tenant
		ON public.af_identity_audit (tenant_id,created_at,id)`},
	{ID: "identity_011_user_groups", SQL: `CREATE TABLE public.af_identity_user_groups (
		id VARCHAR(36) COLLATE "C" NOT NULL PRIMARY KEY,
		tenant_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(tenant_id) <= 128),
		name VARCHAR(128) NOT NULL,
		name_key BYTEA NOT NULL CHECK (octet_length(name_key) <= 512),
		description TEXT NOT NULL,
		enabled BOOLEAN NOT NULL,
		role_ids TEXT NOT NULL,
		etag VARCHAR(64) COLLATE "C" NOT NULL,
		CONSTRAINT uq_identity_user_group_name UNIQUE (tenant_id,name_key)
	)`},
	{ID: "identity_012_user_groups_tenant", SQL: `CREATE INDEX ix_identity_user_groups_tenant
		ON public.af_identity_user_groups (tenant_id,id)`},
	{ID: "identity_013_user_group_members", SQL: `CREATE TABLE public.af_identity_user_group_members (
		tenant_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(tenant_id) <= 128),
		group_id VARCHAR(36) COLLATE "C" NOT NULL,
		user_id VARCHAR(36) COLLATE "C" NOT NULL,
		PRIMARY KEY (tenant_id,group_id,user_id)
	)`},
	{ID: "identity_014_user_group_members_user", SQL: `CREATE INDEX ix_identity_user_group_members_user
		ON public.af_identity_user_group_members (tenant_id,user_id,group_id)`},
	{ID: "identity_015_access_connections", SQL: `CREATE TABLE public.af_identity_access_connections (
		id VARCHAR(36) COLLATE "C" NOT NULL PRIMARY KEY,
		tenant_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(tenant_id) <= 128),
		user_id VARCHAR(36) COLLATE "C" NOT NULL,
		name VARCHAR(128) NOT NULL,
		token_hash VARCHAR(64) COLLATE "C" NOT NULL,
		scopes TEXT NOT NULL,
		resource VARCHAR(1024) NOT NULL,
		kind VARCHAR(16) COLLATE "C" NOT NULL,
		client_id VARCHAR(128) COLLATE "C" NOT NULL,
		user_etag VARCHAR(64) COLLATE "C" NOT NULL,
		role_hash VARCHAR(64) COLLATE "C" NOT NULL,
		created_at BIGINT NOT NULL,
		expires_at BIGINT NOT NULL,
		revoked_at BIGINT NOT NULL DEFAULT 0,
		CONSTRAINT uq_identity_access_hash UNIQUE (token_hash)
	)`},
	{ID: "identity_016_access_owner", SQL: `CREATE INDEX ix_identity_access_owner
		ON public.af_identity_access_connections (tenant_id,user_id,created_at)`},
	{ID: "identity_017_oauth_clients", SQL: `CREATE TABLE public.af_identity_oauth_clients (
		id VARCHAR(36) COLLATE "C" NOT NULL PRIMARY KEY,
		name VARCHAR(128) NOT NULL,
		redirect_uris TEXT NOT NULL,
		created_at BIGINT NOT NULL,
		expires_at BIGINT NOT NULL
	)`},
	{ID: "identity_018_oauth_clients_expiry", SQL: `CREATE INDEX ix_identity_oauth_clients_expiry
		ON public.af_identity_oauth_clients (expires_at)`},
	{ID: "identity_019_oauth_codes", SQL: `CREATE TABLE public.af_identity_oauth_codes (
		code_hash VARCHAR(64) COLLATE "C" NOT NULL PRIMARY KEY,
		tenant_id TEXT COLLATE "C" NOT NULL CHECK (octet_length(tenant_id) <= 128),
		user_id VARCHAR(36) COLLATE "C" NOT NULL,
		user_etag VARCHAR(64) COLLATE "C" NOT NULL,
		role_hash VARCHAR(64) COLLATE "C" NOT NULL,
		client_id VARCHAR(36) COLLATE "C" NOT NULL,
		redirect_uri VARCHAR(2048) NOT NULL,
		code_challenge VARCHAR(43) COLLATE "C" NOT NULL,
		scopes TEXT NOT NULL,
		resource VARCHAR(1024) NOT NULL,
		expires_at BIGINT NOT NULL,
		consumed_at BIGINT NOT NULL DEFAULT 0
	)`},
	{ID: "identity_020_oauth_codes_owner", SQL: `CREATE INDEX ix_identity_oauth_codes_owner
		ON public.af_identity_oauth_codes (tenant_id,user_id,expires_at)`},
	{ID: "identity_021_oauth_codes_expiry", SQL: `CREATE INDEX ix_identity_oauth_codes_expiry
		ON public.af_identity_oauth_codes (expires_at)`},
	{ID: "identity_022_oauth_registration_guard", SQL: `CREATE TABLE public.af_identity_oauth_registration_guard (
		id SMALLINT NOT NULL PRIMARY KEY CHECK (id BETWEEN -128 AND 127)
	)`},
	{ID: "identity_023_login_budget_key", SQL: `CREATE TABLE public.af_identity_login_budget_key (
		id SMALLINT NOT NULL PRIMARY KEY,
		secret BYTEA NOT NULL CHECK (octet_length(secret) = 32),
		CONSTRAINT ck_identity_login_key_id CHECK (id = 1)
	)`},
	// The initial bucket insert omits generation. Match the zero-padded BINARY(16) default.
	{ID: "identity_024_login_budgets", SQL: `CREATE TABLE public.af_identity_login_budgets (
		bucket_id INTEGER NOT NULL PRIMARY KEY,
		key_hash BYTEA NOT NULL CHECK (octet_length(key_hash) = 32),
		generation BYTEA NOT NULL DEFAULT decode(repeat('00',16),'hex') CHECK (octet_length(generation) = 16),
		attempt_count INTEGER NOT NULL CHECK (attempt_count BETWEEN 0 AND 65535),
		expires_at BIGINT NOT NULL,
		CONSTRAINT ck_identity_login_budget_bucket CHECK (bucket_id >= 0 AND bucket_id < 131072)
	)`},
}
