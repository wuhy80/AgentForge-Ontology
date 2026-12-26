//go:build crosslinksbench

package data

import (
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestDataCrossSourceLinksLatency(t *testing.T) {
	for _, platform := range []string{"mysql", "postgresql"} {
		// Keep navigation MySQL -> PostgreSQL and vary only the junction location.
		for edgeOwner, name := range []string{"source_edges", "target_edges"} {
			t.Run(platform+"/"+name, func(t *testing.T) {
				f := newMappedPlatformSourcePair(t, platform, "mysql", os.Getenv("MYSQL_SOURCE_TEST_DSN"), "postgresql", os.Getenv("POSTGRES_SOURCE_TEST_DSN"))
				suffix := strings.ReplaceAll(c.NewID(), "-", "")[:12]
				endpoint := func(index int, table string) c.Definition {
					id := f.sources[index].ID
					f.createTable(index, table, "tenant VARCHAR(128) NOT NULL,id BIGINT NOT NULL,label VARCHAR(255) NOT NULL,owner VARCHAR(255) NOT NULL,PRIMARY KEY(tenant,id)")
					d := c.Definition{ID: c.NewID(), TenantID: f.tenant, CategoryID: c.NewID(), GroupID: c.NewID(), Kind: c.KindSchema, Name: table,
						Schema: &c.Schema{Mode: "db_2_schema", StorageLayout: "single",
							StorageBinding: &c.StorageBinding{DataSourceID: id, Table: table, IDColumn: "id", TenantColumn: "tenant"},
							Properties: []c.Property{
								{ID: c.NewID(), Name: "名称", DataType: "string", Required: true, Mapping: &c.PropertyMapping{DataSourceID: id, Column: "label"}},
								{ID: c.NewID(), Name: "归属", DataType: "string", Required: true, Mapping: &c.PropertyMapping{DataSourceID: id, Column: "owner"}},
							}}}
					publishRowDefinition(t, f, d)
					return d
				}
				src, dst := endpoint(0, "cl_src_"+suffix), endpoint(1, "cl_dst_"+suffix)
				table := "cl_edge_" + suffix
				f.createTable(edgeOwner, table, "tenant VARCHAR(128) NOT NULL,src BIGINT NOT NULL,dst BIGINT NOT NULL,PRIMARY KEY(tenant,src,dst)")
				edges := f.qualified(edgeOwner, table)
				f.exec(edgeOwner, "CREATE INDEX cl_reverse_"+suffix+" ON "+edges+" (tenant,dst,src)")
				link := pgDDLTestLink("N:M")
				link.TenantID, link.CategoryID, link.GroupID, link.Name = f.tenant, src.CategoryID, src.GroupID, "关联目标"
				link.Link.SourceSchemaID, link.Link.TargetSchemaID = src.ID, dst.ID
				link.Link.ForwardName, link.Link.ReverseName = "指向", "来自"
				link.Link.StorageBinding = &c.LinkStorageBinding{Mode: "junction", DataSourceID: f.sources[edgeOwner].ID, Table: table, SourceColumn: "src", TargetColumn: "dst", TenantColumn: "tenant"}
				publishRowDefinition(t, f, link)

				f.exec(0, "INSERT INTO "+f.qualified(0, src.Schema.StorageBinding.Table)+" (tenant,id,label,owner) VALUES (?,1,'root','visible')", f.tenant)
				targets := f.qualified(1, dst.Schema.StorageBinding.Table)
				// Match the same-source workload: 40 visible, 40 foreign-tenant edges, 40 hidden targets.
				for i := 1; i <= 120; i++ {
					owner, tenant := "visible", f.tenant
					if i%3 == 0 {
						owner = "hidden"
					} else if i%3 == 2 {
						tenant += "-other"
					}
					f.exec(1, "INSERT INTO "+targets+" (tenant,id,label,owner) VALUES (?,?,?,?)", f.tenant, i, "item"+strconv.Itoa(i), owner)
					f.exec(edgeOwner, "INSERT INTO "+edges+" (tenant,src,dst) VALUES (?,1,?)", tenant, i)
				}
				col := dst.Schema.Properties[0].ID
				f.authorize = func(r c.AuthorizationRequest) c.Decision {
					decision := f.decision
					if r.ResourceID == dst.ID && r.Operation == "instance.query" {
						decision.ReadFields = []string{col}
						decision.RowFilter = &c.Expression{Op: "eq", Field: dst.Schema.Properties[1].ID, Value: raw("visible")}
					}
					return decision
				}
				q := c.QuerySpec{From: c.Source{SchemaID: dst.ID}, Via: &c.LinkTraversal{LinkID: link.ID, Direction: "out", InstanceID: "1"}, Select: []string{col}, Page: c.Page{Limit: 25}}
				sample := func() time.Duration {
					start := time.Now()
					result := f.query(q, 200)
					elapsed := time.Since(start)
					if len(result.Data) != q.Page.Limit || !result.HasMore || result.NextCursor == "" {
						t.Fatal("incomplete cross-source Link page")
					}
					if len(result.Fields) != 1 || result.Fields[0].ID != col {
						t.Fatal("unexpected cross-source Link projection")
					}
					for i, row := range result.Data {
						want := strconv.Itoa(i*3 + 1)
						if row.SchemaID != dst.ID || row.ID != want || len(row.Values) != 1 || string(row.Values[col]) != strconv.Quote("item"+want) {
							t.Fatalf("unexpected order, fields or unauthorized neighbor at row %d", i+1)
						}
					}
					return elapsed
				}
				for range 10 {
					sample()
				}
				samples := make([]time.Duration, 100)
				for i := range samples {
					samples[i] = sample()
				}
				slices.Sort(samples)
				t.Logf("samples=100 edges=120 page=25 p50_ns=%d p95_ns=%d p99_ns=%d", samples[49], samples[94], samples[98])
			})
		}
	}
}
