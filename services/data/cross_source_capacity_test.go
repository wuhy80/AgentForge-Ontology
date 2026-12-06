package data

import (
	"os"
	"strconv"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestCrossSourceRowCapacity(t *testing.T) {
	if os.Getenv("ONTOLOGY_TEST_CAPACITY") != "1" {
		t.Skip("set ONTOLOGY_TEST_CAPACITY=1 to measure bounded cross-source queries")
	}
	f := newMappedIntegrationFixture(t, "postgresql", os.Getenv("POSTGRES_SOURCE_TEST_DSN"))
	suffix := strings.ReplaceAll(c.NewID(), "-", "")[:10]
	names := []string{"cap_root_" + suffix, "cap_target_" + suffix}
	var models []c.Definition
	for i, name := range names {
		f.createTable(i, name, "tenant VARCHAR(128) NOT NULL,id BIGINT NOT NULL,amount DECIMAL(18,2) NOT NULL,PRIMARY KEY(tenant,id)")
		model := c.Definition{ID: c.NewID(), TenantID: f.tenant, CategoryID: c.NewID(), GroupID: c.NewID(), Kind: c.KindSchema, Name: name,
			Schema: &c.Schema{Mode: "db_2_schema", StorageLayout: "single", StorageBinding: &c.StorageBinding{DataSourceID: f.sources[i].ID, Table: name, IDColumn: "id", TenantColumn: "tenant"},
				Properties: []c.Property{{ID: c.NewID(), Name: "金额", DataType: "decimal", Precision: 18, Scale: 2, Required: true, Mapping: &c.PropertyMapping{DataSourceID: f.sources[i].ID, Column: "amount"}}}}}
		publishRowDefinition(t, f, model)
		models = append(models, model)
	}
	edgeName := "cap_edge_" + suffix
	f.createTable(1, edgeName, "tenant VARCHAR(128) NOT NULL,l BIGINT NOT NULL,r BIGINT NOT NULL,PRIMARY KEY(tenant,l,r)")
	edges := f.qualified(1, edgeName)
	f.exec(1, "CREATE INDEX cap_reverse_"+suffix+" ON "+edges+" (tenant,r,l)")
	link := c.Definition{ID: c.NewID(), TenantID: f.tenant, Kind: c.KindLink, Name: edgeName, Link: &c.Link{
		SourceSchemaID: models[0].ID, TargetSchemaID: models[1].ID, ForwardName: "正向", ReverseName: "反向", Cardinality: "N:M", OnDelete: "restrict",
		StorageBinding: &c.LinkStorageBinding{Mode: "junction", DataSourceID: f.sources[1].ID, Table: edgeName, TenantColumn: "tenant", SourceColumn: "l", TargetColumn: "r"}}}
	publishRowDefinition(t, f, link)
	// One hot root connects to exactly the edge budget. All target amounts
	// exceed the safe-integer boundary; a numeric conversion would lose cents.
	const fanout = 1000
	f.exec(0, "INSERT INTO "+f.qualified(0, names[0])+" VALUES (?,1,0.00)", f.tenant)
	f.exec(1, "INSERT INTO "+f.qualified(1, names[1])+" SELECT ?,i,9007199254740993.01 FROM generate_series(1,?) AS i", f.tenant, fanout)
	f.exec(1, "INSERT INTO "+edges+" SELECT ?,1,i FROM generate_series(1,?) AS i", f.tenant, fanout)
	field := "n1." + models[1].Schema.Properties[0].ID
	q := c.QuerySpec{From: c.Source{SchemaID: models[0].ID}, Rows: &c.RowQuery{
		Nodes: []c.RowQueryNode{{ID: "n0", SchemaID: models[0].ID, Alias: "根"}, {ID: "n1", SchemaID: models[1].ID, Alias: "邻居"}, {ID: "n2", SchemaID: models[0].ID, Alias: "返回"}},
		Joins: []c.RowQueryJoin{{From: "n0", To: "n1", LinkID: link.ID, Direction: "out"}, {From: "n1", To: "n2", LinkID: link.ID, Direction: "in"}}},
		Select: []string{field}, Page: c.Page{Limit: 50}}
	// Both are server-wide counters. Run this baseline with exclusive use of
	// the fixture databases; take the first sample after schema and data setup.
	counters := func() (connections, lockWaits uint64) {
		t.Helper()
		err := f.engine.DB().QueryRowContext(f.ctx, `SELECT
 MAX(CASE WHEN VARIABLE_NAME='Connections' THEN CAST(VARIABLE_VALUE AS UNSIGNED) END),
 MAX(CASE WHEN VARIABLE_NAME='Innodb_row_lock_waits' THEN CAST(VARIABLE_VALUE AS UNSIGNED) END)
 FROM performance_schema.global_status WHERE VARIABLE_NAME IN ('Connections','Innodb_row_lock_waits')`).Scan(&connections, &lockWaits)
		if err != nil {
			t.Fatal(err)
		}
		return connections, lockWaits
	}
	beforeConnections, beforeWaits := counters()
	first := f.query(q, 200)
	if first.NextCursor == "" {
		t.Fatal("capacity fixture requires a second page")
	}
	for _, continuation := range []bool{false, true} {
		spec, start, name := q, 1, "first_page"
		if continuation {
			spec.Page.Cursor, start, name = first.NextCursor, 51, "continuation"
		}
		t.Run(name, func(t *testing.T) {
			measureDataCapacity(t, 3, 30, func() {
				page := f.query(spec, 200)
				if !page.RowMode || len(page.Rows) != spec.Page.Limit || page.NextCursor == "" {
					t.Fatal("missing tuples or continuation")
				}
				for i, row := range page.Rows {
					if len(row.Entities) != 3 || row.Entities[1].InstanceID != strconv.Itoa(start+i) || string(row.Values[field]) != `"9007199254740993.01"` {
						t.Fatal("unexpected path, order or amount")
					}
				}
			})
		})
	}
	t.Run("aggregate", func(t *testing.T) {
		spec := q
		spec.Select = nil
		spec.Aggregate = &c.AggregateQuery{Measures: []c.AggregateMeasure{{ID: "mCount", Op: "count"}, {ID: "mRoots", Op: "countDistinct", Field: "n2"}, {ID: "mSum", Op: "sum", Field: field}}}
		measureDataCapacity(t, 3, 30, func() {
			page := f.query(spec, 200)
			if !page.AggregateMode || len(page.AggregateRows) != 1 {
				t.Fatal("missing aggregate")
			}
			values := page.AggregateRows[0].Values
			if string(values["mCount"]) != `"1000"` || string(values["mRoots"]) != `"1"` || string(values["mSum"]) != `"9007199254740993010.00"` {
				t.Fatal("inaccurate fanout aggregate")
			}
		})
	})
	t.Run("edge_budget", func(t *testing.T) {
		f.exec(1, "INSERT INTO "+edges+" VALUES (?,1,?)", f.tenant, fanout+1)
		measureDataCapacity(t, 3, 30, func() {
			response := f.request("POST", "/data/query", q, false)
			requireBudgetError(t, response, 422, "cross_source_link_budget")
		})
	})
	afterConnections, afterWaits := counters()
	t.Logf("mysql new connections=%d row lock waits=%d", afterConnections-beforeConnections, afterWaits-beforeWaits)
}
