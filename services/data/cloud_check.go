package data

import (
	"context"
	"errors"
	"strings"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
)

// Older clients do not send channelBinding. Preserve an existing strict
// policy on edits unless the administrator explicitly selects prefer.
func inheritSourceBinding(old c.DataSource, next *c.DataSource) error {
	if old.ChannelBinding == "require" && next.ChannelBinding == "" && next.Driver == "postgresql" {
		next.ChannelBinding = "require"
		if err := validateCloudEndpoint(*next); err != nil {
			return err
		}
	}
	return nil
}

func validateCloudEndpoint(s c.DataSource) error {
	host := sourceTLSHost(s.Host)
	neon := strings.HasSuffix(host, ".neon.tech")
	supabase := strings.HasSuffix(host, ".supabase.co")
	label, _, _ := strings.Cut(host, ".")
	switch {
	case strings.HasSuffix(host, ".tidbcloud.com"):
		return problem(422, "cloud_product_unsupported", "TiDB Cloud 暂未完成独立产品适配，不能作为 MySQL 数据源接入")
	case neon && strings.HasSuffix(label, "-pooler") || strings.HasSuffix(host, ".pooler.supabase.com") || supabase && s.Port == 6543:
		return problem(422, "cloud_pooler_unsupported", "请使用数据库直连地址，不支持连接池端点")
	case supabase && (!strings.HasPrefix(host, "db.") || strings.Count(host, ".") != 3 || strings.Contains(host, "..")):
		return problem(422, "cloud_direct_required", "请使用 Supabase Direct connection 中的数据库主机，不要填写项目 API 地址")
	case (neon || supabase) && s.Driver != "postgresql":
		return problem(422, "cloud_driver_mismatch", "Neon 和 Supabase 需要 PostgreSQL 驱动")
	case (neon || supabase || strings.HasSuffix(host, ".aivencloud.com")) && s.TLSMode != "verify-full":
		return problem(422, "cloud_tls_required", "云数据库必须校验证书和主机")
	case s.ChannelBinding != "" && (s.Driver != "postgresql" || s.TLSMode != "verify-full" || s.ChannelBinding != "require" && s.ChannelBinding != "prefer"):
		return problem(422, "cloud_channel_binding_invalid", "通道绑定仅支持严格 TLS 的 PostgreSQL，值须为 require 或 prefer")
	}
	return nil
}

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
		var api *apiError
		if errors.As(err, &api) && strings.HasPrefix(api.code, "cloud_") {
			result.Code = api.code
		}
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
