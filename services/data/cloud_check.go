package data

import (
	"context"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
)

// CloudCheck contains no server-supplied text or connection parameters. Grants
// are hints, never authorization for a subsequent operation.
type CloudCheck struct {
	Code, Driver, VersionLine              string
	Connected, Compatible                  bool
	Create, Select, Insert, Update, Delete bool
}

// CheckCloudSource is an operator-only, read-only preflight. Use the same
// policy, TLS connector and per-session certification as external sources.
func CheckCloudSource(ctx context.Context, input c.DataSourceInput, policy *SourceNetworkPolicy) CloudCheck {
	result := CloudCheck{Code: "invalid_source"}
	if input.Password == nil || *input.Password == "" || input.TLSMode != "verify-full" {
		return result
	}
	s, err := sourceConfig(input)
	if err != nil {
		return result
	}
	result.Driver = s.Driver
	db, observed, err := connectSource(ctx, s, *input.Password, policy)
	result.Connected, result.VersionLine = observed.Connected, observed.VersionLine
	if err != nil {
		result.Code = observed.Code
		return result
	}
	defer db.Close()
	result.Compatible = true
	if err := result.inspectGrants(ctx, db); err != nil {
		result.Code = "source_grants_unavailable"
		return result
	}
	result.Code = "ok"
	return result
}

func addSourceGrants(ctx context.Context, db storage.QueryRower, driver string, response *c.DataSourceTestResult) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	check := CloudCheck{Driver: driver}
	if check.inspectGrants(ctx, db) != nil {
		response.GrantsUnavailable = true
		return
	}
	response.Grants = &c.SourceGrants{
		Create: check.Create, Select: check.Select, Insert: check.Insert, Update: check.Update, Delete: check.Delete,
	}
}

func (r *CloudCheck) inspectGrants(ctx context.Context, db storage.QueryRower) error {
	// A PostgreSQL grant on a table does not suffice without schema USAGE.
	// Each operation is considered independently and may refer to a different table.
	query := `SELECT pg_catalog.has_schema_privilege(n.oid,'CREATE'),
		p.usage_grant AND p.can_select, p.usage_grant AND p.can_insert,
		p.usage_grant AND p.can_update, p.usage_grant AND p.can_delete
	FROM pg_catalog.pg_namespace n CROSS JOIN LATERAL (
		SELECT pg_catalog.has_schema_privilege(n.oid,'USAGE') AS usage_grant,
			COALESCE(bool_or(pg_catalog.has_table_privilege(t.oid,'SELECT')),false) AS can_select,
			COALESCE(bool_or(pg_catalog.has_table_privilege(t.oid,'INSERT')),false) AS can_insert,
			COALESCE(bool_or(pg_catalog.has_table_privilege(t.oid,'UPDATE')),false) AS can_update,
			COALESCE(bool_or(pg_catalog.has_table_privilege(t.oid,'DELETE')),false) AS can_delete
		FROM pg_catalog.pg_class t WHERE t.relnamespace=n.oid AND t.relkind IN ('r','p')
	) p WHERE n.nspname='public'`
	if r.Driver == "mysql" {
		// Only grants directly assigned at database scope. Do not infer
		// effective privileges from other users' grants or read business rows.
		query = `SELECT COUNT(CASE WHEN PRIVILEGE_TYPE='CREATE' THEN 1 END)>0,
			COUNT(CASE WHEN PRIVILEGE_TYPE='SELECT' THEN 1 END)>0,
			COUNT(CASE WHEN PRIVILEGE_TYPE='INSERT' THEN 1 END)>0,
			COUNT(CASE WHEN PRIVILEGE_TYPE='UPDATE' THEN 1 END)>0,
			COUNT(CASE WHEN PRIVILEGE_TYPE='DELETE' THEN 1 END)>0
		FROM information_schema.SCHEMA_PRIVILEGES
		WHERE CAST(TABLE_SCHEMA AS BINARY)=CAST(DATABASE() AS BINARY)
		AND CAST(GRANTEE AS BINARY)=CAST(CONCAT(
			QUOTE(LEFT(CURRENT_USER(),CHAR_LENGTH(CURRENT_USER())-CHAR_LENGTH(SUBSTRING_INDEX(CURRENT_USER(),'@',-1))-1)),
			'@', QUOTE(SUBSTRING_INDEX(CURRENT_USER(),'@',-1))
		) AS BINARY)`
	}
	return db.QueryRowContext(ctx, query).Scan(&r.Create, &r.Select, &r.Insert, &r.Update, &r.Delete)
}
