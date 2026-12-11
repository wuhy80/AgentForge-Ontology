package data

import "github.com/wuhy80/AgentForge-Ontology/libs/storage"

// Registered in Migrations and applied only by the explicit migrate command.
// The owner guard serializes creation/counting so concurrent requests cannot
// exceed the private-query quota or observe another owner's templates.
var SavedQueryMigrations = []storage.Migration{
	{ID: "011_saved_query_owners", SQL: `CREATE TABLE af_data_saved_query_owners (
 tenant_id VARBINARY(128) NOT NULL,
 user_id VARBINARY(255) NOT NULL,
 PRIMARY KEY(tenant_id,user_id)
) ENGINE=InnoDB`},
	{ID: "012_saved_queries", SQL: `CREATE TABLE af_data_saved_queries (
 tenant_id VARBINARY(128) NOT NULL,
 user_id VARBINARY(255) NOT NULL,
 id CHAR(36) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 name VARCHAR(128) NOT NULL,
 name_key VARBINARY(512) NOT NULL,
 template_json MEDIUMTEXT NOT NULL,
 etag CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 created_at DATETIME(6) NOT NULL,
 updated_at DATETIME(6) NOT NULL,
 PRIMARY KEY(tenant_id,user_id,id),
 UNIQUE KEY saved_query_name(tenant_id,user_id,name_key)
) ENGINE=InnoDB`},
	{ID: "030_data_saved_query_sharing", SQL: `ALTER TABLE af_data_saved_queries
		ADD COLUMN share_group_id CHAR(36) CHARACTER SET ascii COLLATE ascii_bin NULL,
		ADD KEY saved_query_share_group (tenant_id,share_group_id,id)`},
	{ID: "035_data_saved_query_snapshots", SQL: `CREATE TABLE af_data_saved_query_snapshots (
 tenant_id VARBINARY(128) NOT NULL,
 user_id VARBINARY(255) NOT NULL,
 template_owner VARBINARY(255) NOT NULL,
 template_id CHAR(36) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 template_etag CHAR(64) NOT NULL,
 config_id CHAR(36) NOT NULL,
 fingerprint CHAR(64) NOT NULL,
 params BLOB NOT NULL,
 interval_minutes INT NOT NULL,
 payload MEDIUMBLOB NOT NULL,
 result_revision BIGINT NOT NULL DEFAULT 1,
 checked_at DATETIME(6) NOT NULL,
 due_at DATETIME(6) NULL,
 lease_id CHAR(36) NULL,
 expires_at DATETIME(6) NOT NULL,
 failed BOOLEAN NOT NULL DEFAULT FALSE,
 PRIMARY KEY (tenant_id,user_id,template_id),
 KEY snapshot_due(due_at), KEY snapshot_expiry(expires_at),
 FOREIGN KEY (tenant_id,template_owner,template_id) REFERENCES af_data_saved_queries(tenant_id,user_id,id) ON DELETE CASCADE
) ENGINE=InnoDB`},
}
