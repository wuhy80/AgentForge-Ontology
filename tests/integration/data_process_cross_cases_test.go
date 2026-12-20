package integration_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/go-sql-driver/mysql"
	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

type processQuerySources struct {
	mysql, postgres c.DataSourceInput
	env             []string
}

// Open the exact same endpoint for seeding and the mapped Data requests.
// Never let pgx URL options override the checked host, port or database.
func matrixPostgresURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.User != nil && u.User.Username() != "" && u.Hostname() == "127.0.0.1" && u.Port() != "" &&
		(u.Scheme == "postgres" || u.Scheme == "postgresql") && u.RawQuery == "sslmode=disable" &&
		regexp.MustCompile(`^/security_data_process_[a-zA-Z0-9_]+$`).MatchString(u.Path) && u.Fragment == ""
}

func newProcessQuerySources(t *testing.T, ddsn, pgDSN string) *processQuerySources {
	t.Helper()
	if !matrixPostgresURL(pgDSN) || checkDataProcessDSN(ddsn) != nil {
		t.Fatal("query matrix requires isolated loopback MySQL and PostgreSQL databases")
	}
	pg := crossLinkPostgresSource(t, pgDSN)
	cfg, err := mysql.ParseDSN(ddsn)
	if err != nil {
		t.Fatal("invalid MySQL source")
	}
	host, p, _ := net.SplitHostPort(cfg.Addr)
	port, err := strconv.Atoi(p)
	if err != nil || port < 1 || port > 65535 || port == pg.Port {
		t.Fatal("invalid MySQL source port")
	}
	return &processQuerySources{
		mysql:    c.DataSourceInput{Name: "跨源压测根库", Driver: "mysql", Host: host, Port: port, Database: cfg.DBName, Username: cfg.User, Password: &cfg.Passwd, TLSMode: "disable", TenantIsolation: "column", Enabled: true},
		postgres: *pg,
		env:      []string{"ONTOLOGY_DATA_SOURCE_KEY=" + rand.Text() + rand.Text(), fmt.Sprintf(`ONTOLOGY_SOURCE_NETWORK_RULES=[{"cidr":"127.0.0.1/32","ports":[%d,%d],"allowInsecureTLS":true}]`, port, pg.Port)},
	}
}

func (s *processQuerySources) cases(t *testing.T, ctx context.Context, db *sql.DB, f *dataProcessFixture, base string, publish func(c.Definition) c.CurrentDefinition) []processQueryCase {
	t.Helper()
	pgURL := url.URL{Scheme: "postgres", Host: net.JoinHostPort(s.postgres.Host, strconv.Itoa(s.postgres.Port)), User: url.UserPassword(s.postgres.Username, *s.postgres.Password), Path: "/" + s.postgres.Database, RawQuery: "sslmode=disable"}
	pg, err := sql.Open("pgx", pgURL.String())
	if err != nil {
		t.Fatal("open isolated PostgreSQL source")
	}
	t.Cleanup(func() { _ = pg.Close() })
	t.Cleanup(func() {
		if _, err := db.Exec("DELETE FROM af_data_sources WHERE tenant_id=?", f.tenant); err != nil {
			t.Error("cleanup isolated sources")
		}
	})
	var left, right c.DataSource
	f.admin.request("POST", base+"/data/sources", s.mysql, nil, 201, &left)
	f.admin.request("POST", base+"/data/sources", s.postgres, nil, 201, &right)
	suffix := strings.ReplaceAll(c.NewID(), "-", "")[:12]
	exec := func(conn *sql.DB, statement string, args ...any) {
		t.Helper()
		if _, err := conn.ExecContext(ctx, statement, args...); err != nil {
			t.Fatal("prepare isolated query matrix table")
		}
	}
	create := func(conn *sql.DB, name, columns string) {
		t.Helper()
		exec(conn, "CREATE TABLE "+name+" ("+columns+")")
		t.Cleanup(func() {
			if _, err := conn.Exec("DROP TABLE " + name); err != nil {
				t.Error("drop generated query matrix table")
			}
		})
	}
	model := func(source c.DataSource, conn *sql.DB, table, name string) c.Definition {
		create(conn, table, "tenant VARCHAR(128) NOT NULL,id BIGINT NOT NULL,amount DECIMAL(18,2) NOT NULL,PRIMARY KEY(tenant,id)")
		return publish(c.Definition{Kind: c.KindSchema, Name: name, Schema: &c.Schema{Mode: "db_2_schema", StorageLayout: "single",
			StorageBinding: &c.StorageBinding{DataSourceID: source.ID, Table: table, IDColumn: "id", TenantColumn: "tenant"},
			Properties:     []c.Property{{Name: "金额", DataType: "decimal", Precision: 18, Scale: 2, Required: true, Mapping: &c.PropertyMapping{DataSourceID: source.ID, Column: "amount"}}}}}).Definition
	}
	root, neighbor := "cap_root_"+suffix, "cap_target_"+suffix
	a, b := model(left, db, root, "容量根对象"), model(right, pg, neighbor, "容量关联对象")
	exec(db, "INSERT INTO "+root+" VALUES (?,1,0.00)", f.tenant)
	exec(pg, "INSERT INTO "+neighbor+" SELECT $1,i,CASE WHEN i<=1000 THEN 9007199254740993.01 ELSE 1.00 END FROM generate_series(1,100000) AS i", f.tenant)
	link := func(key, name string, n int) string {
		table := "cap_" + key + "_" + suffix
		create(pg, table, "tenant VARCHAR(128) NOT NULL,l BIGINT NOT NULL,r BIGINT NOT NULL,PRIMARY KEY(tenant,l,r)")
		exec(pg, "CREATE INDEX ON "+table+" (tenant,r,l)")
		exec(pg, "INSERT INTO "+table+" SELECT $1,1,i FROM generate_series(1,$2::integer) AS i", f.tenant, n)
		exec(pg, "ANALYZE "+table)
		return publish(c.Definition{Kind: c.KindLink, Name: name, Link: &c.Link{SourceSchemaID: a.ID, TargetSchemaID: b.ID, ForwardName: "正向" + name, ReverseName: "反向" + name, Cardinality: "N:M", OnDelete: "restrict",
			StorageBinding: &c.LinkStorageBinding{Mode: "junction", DataSourceID: right.ID, Table: table, TenantColumn: "tenant", SourceColumn: "l", TargetColumn: "r"}}}).Definition.ID
	}
	first, catalog, fan := link("first", "千条", 1000), link("catalog", "十万条", 100000), link("fan", "多路径", 64)
	field := "n1." + b.Schema.Properties[0].ID
	spec := func(out, in string, third bool) c.QuerySpec {
		plan := &c.RowQuery{Nodes: []c.RowQueryNode{{ID: "n0", SchemaID: a.ID, Alias: "根"}, {ID: "n1", SchemaID: b.ID, Alias: "邻居"}, {ID: "n2", SchemaID: a.ID, Alias: "返回"}},
			Joins: []c.RowQueryJoin{{From: "n0", To: "n1", LinkID: out, Direction: "out"}, {From: "n1", To: "n2", LinkID: in, Direction: "in"}}}
		if third {
			plan.Nodes = append(plan.Nodes, c.RowQueryNode{ID: "n3", SchemaID: b.ID, Alias: "末端"})
			plan.Joins = append(plan.Joins, c.RowQueryJoin{From: "n2", To: "n3", LinkID: out, Direction: "out"})
		}
		return c.QuerySpec{From: c.Source{SchemaID: a.ID}, Rows: plan, Page: c.Page{Limit: 50}, Aggregate: &c.AggregateQuery{Measures: []c.AggregateMeasure{{ID: "mCount", Op: "count"}, {ID: "mRoots", Op: "countDistinct", Field: "n2"}, {ID: "mSum", Op: "sum", Field: field}}}}
	}
	check := func(count, sum string) func(c.QueryResult) error {
		return func(result c.QueryResult) error {
			if !result.AggregateMode || len(result.AggregateRows) != 1 || result.HasMore || result.NextCursor != "" {
				return errors.New("invalid aggregate shape")
			}
			v := result.AggregateRows[0].Values
			if len(v) != 3 || string(v["mCount"]) != strconv.Quote(count) || string(v["mRoots"]) != `"1"` || string(v["mSum"]) != strconv.Quote(sum) {
				return errors.New("inaccurate aggregate")
			}
			return nil
		}
	}
	t.Log("query_matrix_sources mysql_root=1 postgres_targets=100000 first_edges=1000 second_edges=100000 fanout=64")
	return []processQueryCase{
		{"cross_large", spec(first, catalog, false), check("1000", "9007199254740993010.00")},
		{"cross_paths", spec(fan, fan, true), check("4096", "36893488147419107368.96")},
	}
}
