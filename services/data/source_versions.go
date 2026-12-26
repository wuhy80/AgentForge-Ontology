package data

import (
	"context"
	"crypto/tls"
	"database/sql"
	"database/sql/driver"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	mysql "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
)

// Include main tables, property-only projections and mapped links. Both
// admission reads (before probing the source and under lock) use this query.
func (h *handler) sourceReferenceCountSQL() string {
	if h.cfg.Engine.Capabilities().Driver == "postgresql" {
		return `SELECT COUNT(*) FROM af_data_gates WHERE tenant_id=$1 AND
 (definition::jsonb #>> '{schema,storageBinding,dataSourceId}'=$2 OR
 (definition::jsonb #> '{schema,properties}') @> jsonb_build_array(jsonb_build_object('mapping',jsonb_build_object('dataSourceId',$3::text))) OR
 definition::jsonb #>> '{link,storageBinding,dataSourceId}'=$4)`
	}
	return "SELECT COUNT(*) FROM af_data_gates WHERE tenant_id=? AND (JSON_UNQUOTE(JSON_EXTRACT(definition,'$.schema.storageBinding.dataSourceId'))=? OR JSON_SEARCH(definition,'one',?,NULL,'$.schema.properties[*].mapping.dataSourceId') IS NOT NULL OR JSON_UNQUOTE(JSON_EXTRACT(definition,'$.link.storageBinding.dataSourceId'))=?)"
}

func sourceVersionError(err error) error {
	var versionErr *storage.VersionError
	if errors.As(err, &versionErr) {
		return problem(422, versionErr.Code, versionErr.Message)
	}
	var apiErr *apiError
	if errors.As(err, &apiErr) {
		return err
	}
	var certErr *tls.CertificateVerificationError
	var timeout net.Error
	if errors.As(err, &certErr) {
		return problem(422, "source_tls_failed", "证书验证失败，请检查主机名、证书有效期及部署方配置的 CA")
	}
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &timeout) && timeout.Timeout()) {
		return problem(422, "source_connection_timeout", "连接或检查超时，云实例可能正在唤醒，请稍后重新测试")
	}
	return problem(422, "source_connection_failed", "无法连接数据源，请核对地址、凭据、TLS和数据库权限")
}

func (h *handler) sourceVersions(w http.ResponseWriter, r *http.Request) error {
	if _, err := h.sourceCatalogPrincipal(r); err != nil {
		return err
	}
	writeJSON(w, 200, map[string]any{"data": storage.DatabaseVersionOptions(), "hasMore": false})
	return nil
}

func sourceConnector(s c.DataSource, password string, policy *SourceNetworkPolicy) (driver.Connector, error) {
	timeout := 5 * time.Second
	host := sourceTLSHost(s.Host)
	if policy != nil && policy.hosts[host] != nil {
		timeout = 12 * time.Second
	}
	if s.Driver == "mysql" {
		cfg := mysql.NewConfig()
		cfg.User, cfg.Passwd, cfg.Net, cfg.Addr, cfg.DBName = s.Username, password, "ontology-source", net.JoinHostPort(s.Host, strconv.Itoa(s.Port)), s.Database
		cfg.ParseTime, cfg.Loc, cfg.Timeout, cfg.ReadTimeout, cfg.WriteTimeout = true, time.UTC, timeout, 10*time.Second, 10*time.Second
		cfg.Params = map[string]string{"charset": "utf8mb4"}
		switch s.TLSMode {
		case "require":
			cfg.TLSConfig = "skip-verify"
		case "verify-full":
			cfg.TLS = policy.verifiedTLS(host)
		}
		base, err := mysql.NewConnector(cfg)
		if err != nil {
			return nil, err
		}
		return sourcePolicyConnector{base, sourceDialScope{policy, s}}, nil
	}
	if s.Driver == "postgresql" {
		u := url.URL{Scheme: "postgres", User: url.UserPassword(s.Username, password), Host: net.JoinHostPort(s.Host, strconv.Itoa(s.Port)), Path: "/" + s.Database}
		u.RawQuery = (url.Values{"sslmode": {s.TLSMode}, "connect_timeout": {strconv.Itoa(int(timeout / time.Second))}, "timezone": {"UTC"}, "application_name": {"ontology-data"}, "client_encoding": {"UTF8"}}).Encode()
		cfg, err := pgx.ParseConfig(u.String())
		if err != nil {
			return nil, sourceVersionError(err)
		}
		if s.ChannelBinding != "" {
			cfg.ChannelBinding = s.ChannelBinding
		}
		if s.TLSMode == "verify-full" {
			cfg.TLSConfig = policy.verifiedTLS(host)
			cfg.Fallbacks = nil
		}
		// The policy owns DNS and validates the entire answer on every dial.
		cfg.LookupFunc = func(_ context.Context, host string) ([]string, error) { return []string{host}, nil }
		cfg.DialFunc = func(ctx context.Context, _, _ string) (net.Conn, error) { return policy.connect(ctx, s) }
		return stdlib.GetConnector(*cfg), nil
	}
	return nil, problem(422, "unsupported_driver", "不支持的数据源类型")
}

// Retry only initial connection establishment on a named endpoint. No SQL
// statement, transaction or version inspection is replayed by this wrapper.
type wakingConnector struct{ driver.Connector }

func (w wakingConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := w.Connector.Connect(ctx)
	if err == nil || ctx.Err() != nil {
		return conn, err
	}
	var pg *pgconn.PgError
	var timeout net.Error
	if !(errors.As(err, &pg) && pg.Code == "57P03") && !(errors.As(err, &timeout) && timeout.Timeout()) {
		return nil, err
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(350 * time.Millisecond):
		return w.Connector.Connect(ctx)
	}
}

// Every physical connection is inspected before being handed to database/sql.
// All connections in one request must have the same server/configuration stamp,
// including connections created later by the pool or by a retry.
type checkedSourceConnector struct {
	base      driver.Connector
	source    c.DataSource
	mu        sync.Mutex
	baseline  string
	observed  storage.DatabaseVersion
	connected bool
}

func (c *checkedSourceConnector) Driver() driver.Driver { return c.base.Driver() }
func (c *checkedSourceConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.base.Connect(ctx)
	if err != nil {
		return nil, sourceVersionError(err)
	}
	probe := sql.OpenDB(borrowedSourceConnector{conn: conn, base: c.base.Driver()})
	probe.SetMaxOpenConns(1)
	version, err := storage.InspectDatabaseVersion(ctx, probe, c.source.Driver, c.source.VersionPolicy, c.source.ExpectedVersionLine)
	_ = probe.Close()
	c.mu.Lock()
	c.connected, c.observed = true, version
	if err == nil && c.baseline != "" && c.baseline != version.Signature {
		err = problem(422, "source_version_changed", "数据源连接的产品、版本或配置已改变，请重新检查后重试")
	}
	if err == nil {
		c.baseline = version.Signature
	}
	c.mu.Unlock()
	if err != nil {
		_ = conn.Close()
		return nil, sourceVersionError(err)
	}
	return conn, nil
}

// Inspection borrows exactly the new connection without closing it. Ordinary
// execution receives the original driver.Conn and retains its optional APIs.
type borrowedSourceConnector struct {
	conn driver.Conn
	base driver.Driver
}
type borrowedSourceConn struct{ driver.Conn }

func (b borrowedSourceConnector) Driver() driver.Driver { return b.base }
func (b borrowedSourceConnector) Connect(context.Context) (driver.Conn, error) {
	return borrowedSourceConn{b.conn}, nil
}
func (b borrowedSourceConn) Close() error { return nil }

func connectSource(ctx context.Context, s c.DataSource, password string, policy *SourceNetworkPolicy) (*sql.DB, *c.SourceCompatibility, error) {
	observed := &c.SourceCompatibility{CompatibilityStatus: "failed", Capabilities: []string{}, CheckedAt: time.Now().UTC().Format(time.RFC3339Nano)}
	if err := validateCloudEndpoint(s); err != nil {
		var api *apiError
		if errors.As(err, &api) {
			observed.Code, observed.Message = api.code, api.message
		}
		return nil, observed, err
	}
	if _, err := policy.addresses(ctx, s); err != nil {
		observed.Code, observed.Message = "source_network_denied", "数据源连接不在部署方允许范围"
		return nil, observed, err
	}
	base, err := sourceConnector(s, password, policy)
	if err != nil {
		observed.Code, observed.Message = "invalid_source", "数据源连接配置不合法"
		return nil, observed, sourceVersionError(err)
	}
	named := policy.hosts[sourceTLSHost(s.Host)] != nil
	if named {
		base = wakingConnector{base}
	}
	connector := &checkedSourceConnector{base: base, source: s}
	db := sql.OpenDB(connector)
	db.SetMaxOpenConns(3)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(time.Minute)
	db.SetConnMaxIdleTime(15 * time.Second)
	budget := 5 * time.Second
	if named {
		db.SetMaxOpenConns(2)
		budget = 15 * time.Second
	}
	probe, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	err = db.PingContext(probe)
	connector.mu.Lock()
	v := connector.observed
	observed.Connected = connector.connected
	connector.mu.Unlock()
	observed.DetectedProduct, observed.ServerVersion, observed.VersionLine = v.Product, v.ServerVersion, v.VersionLine
	observed.CapabilityProfile, observed.Signature = v.CapabilityProfile, v.Signature
	if v.Capabilities != nil {
		observed.Capabilities = v.Capabilities
	}
	if err == nil {
		observed.CompatibilityStatus = "supported"
		return db, observed, nil
	}
	err = sourceVersionError(err)
	var failure *apiError
	if errors.As(err, &failure) {
		observed.Code, observed.Message = failure.code, failure.message
		if failure.code == "database_version_mismatch" {
			observed.CompatibilityStatus = "mismatch"
		} else if observed.Connected {
			observed.CompatibilityStatus = "unsupported"
		}
	}
	_ = db.Close()
	return nil, observed, err
}

func sourceVersionSignature(s c.DataSource) string {
	if s.Compatibility == nil {
		return ""
	}
	return s.Compatibility.Signature
}
