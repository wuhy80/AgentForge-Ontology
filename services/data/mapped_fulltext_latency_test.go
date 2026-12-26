//go:build mappedfulltextbench

package data

import (
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

// Keep the external MySQL workload fixed across platform stores and mapping
// directions. Only publication and fixture setup differ between directions.
func TestDataMappedFulltextLatency(t *testing.T) {
	dsn := os.Getenv("MYSQL_SOURCE_TEST_DSN")
	for _, platform := range []string{"mysql", "postgresql"} {
		for _, direction := range []string{"forward", "reverse"} {
			t.Run(platform+"/"+direction, func(t *testing.T) {
				f := newMappedPlatformSourcePair(t, platform, "mysql", dsn, "mysql", dsn)
				source := f.sources[0].ID
				table := "mapped_ft_" + strings.ReplaceAll(c.NewID(), "-", "")[:16]
				mode := "schema_2_db"
				if direction == "forward" {
					f.dropOnCleanup(0, table)
				} else {
					// Reverse publication only binds indexes already present on the source.
					mode = "db_2_schema"
					f.createTable(0, table, "tenant VARCHAR(128) NOT NULL,id CHAR(36) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,title VARCHAR(255) NOT NULL,body LONGTEXT NULL,secret TEXT NULL,PRIMARY KEY(tenant,id)")
					conn, restore, err := openSearchConnection(f.ctx, f.dbs[0])
					if err != nil {
						t.Fatal(err)
					}
					for _, column := range []string{"body", "secret"} {
						if _, err = conn.ExecContext(f.ctx, "ALTER TABLE "+f.qualified(0, table)+" ADD FULLTEXT INDEX "+column+"_search ("+column+") WITH PARSER ngram"); err != nil {
							break
						}
					}
					restore()
					if err != nil {
						t.Fatal(err)
					}
				}
				titleID, bodyID, privateID := c.NewID(), c.NewID(), c.NewID()
				d := c.Definition{ID: c.NewID(), TenantID: f.tenant, CategoryID: c.NewID(), GroupID: c.NewID(), Kind: c.KindSchema, Name: "知识条目",
					Schema: &c.Schema{Mode: mode, StorageLayout: "single",
						StorageBinding: &c.StorageBinding{DataSourceID: source, Table: table, IDColumn: "id", TenantColumn: "tenant"},
						Properties: []c.Property{
							{ID: titleID, Name: "标题", DataType: "string", Required: true, Mapping: &c.PropertyMapping{DataSourceID: source, Column: "title"}},
							{ID: bodyID, Name: "正文", DataType: "longtext", Nullable: true, Mapping: &c.PropertyMapping{DataSourceID: source, Column: "body"}},
							{ID: privateID, Name: "备注", DataType: "text", Nullable: true, Mapping: &c.PropertyMapping{DataSourceID: source, Column: "secret"}},
						},
						Indexes: []c.Index{
							{ID: c.NewID(), Name: "正文全文", Type: "fulltext", FieldIDs: []string{bodyID}},
							{ID: c.NewID(), Name: "备注全文", Type: "fulltext", FieldIDs: []string{privateID}},
						}}}
				publishRowDefinition(t, f, d)

				const term = "知识图谱"
				var visible []string
				for i := 0; i < 120; i++ {
					id, title, body := c.NewID(), "公开", "知识图谱的应用"
					switch i % 4 {
					case 2:
						title = "隐藏"
					case 3:
						body = "普通内容"
					}
					f.exec(0, "INSERT INTO "+f.qualified(0, table)+" (tenant,id,title,body,secret) VALUES (?,?,?,?,?)", f.tenant, id, title, body, "知识图谱私有资料")
					if i%4 < 2 {
						visible = append(visible, id)
					}
				}
				slices.Sort(visible)
				f.authorize = func(r c.AuthorizationRequest) c.Decision {
					decision := f.decision
					if r.ResourceID == d.ID && r.Operation == "instance.query" {
						decision.ReadFields = []string{bodyID}
						decision.RowFilter = &c.Expression{Op: "ne", Field: titleID, Value: raw("隐藏")}
					}
					return decision
				}
				req := c.SearchRequest{CategoryID: d.CategoryID, SchemaIDs: []string{d.ID}, Text: term, Limit: 25}
				sample := func() time.Duration {
					start := time.Now()
					response := f.request("POST", "/data/search", req, false)
					if response.Code != 200 {
						t.Fatalf("mapped search status=%d body=%s", response.Code, response.Body)
					}
					result := mutationDecode[c.SearchResult](t, response)
					elapsed := time.Since(start)
					if response.Header().Get("Cache-Control") != "no-store" || len(result.Data) != req.Limit || !result.HasMore || result.NextCursor == "" {
						t.Fatal("cacheable or incomplete mapped search page")
					}
					for i, hit := range result.Data {
						if hit.ID != visible[i] || hit.SchemaID != d.ID || hit.SchemaName != d.Name || len(hit.Fields) != 1 || hit.Fields[0].FieldID != bodyID || hit.Fields[0].Name != "正文" {
							t.Fatalf("unexpected mapped search result or authorization at row %d", i)
						}
						parts := hit.Fields[0].Fragments
						if len(parts) != 2 || !parts[0].Match || parts[0].Text != term || parts[1].Match || parts[1].Text != "的应用" {
							t.Fatalf("unexpected mapped search fragments at row %d", i)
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
				t.Logf("samples=100 rows=120 page=25 p50_ns=%d p95_ns=%d p99_ns=%d", samples[49], samples[94], samples[98])
			})
		}
	}
}
