//go:build projectionbench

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

// Keep the same physical source drivers and page shape on both platforms.
func TestDataProjectionLatency(t *testing.T) {
	for _, driver := range []string{"mysql", "postgresql"} {
		t.Run(driver, func(t *testing.T) {
			f := newMappedPlatformSourcePair(t, driver, "mysql", os.Getenv("MYSQL_SOURCE_TEST_DSN"), "postgresql", os.Getenv("POSTGRES_SOURCE_TEST_DSN"))
			suffix := strings.ReplaceAll(c.NewID(), "-", "")
			primary, secondary := "proj_m_"+suffix, "proj_s_"+suffix
			f.createTable(0, primary, "tenant VARCHAR(128) NOT NULL,id BIGINT NOT NULL,code VARCHAR(255) NOT NULL,department VARCHAR(255) NOT NULL,PRIMARY KEY(tenant,id)")
			f.createTable(1, secondary, "tenant VARCHAR(128) NOT NULL,equipment_id BIGINT NOT NULL,amount DECIMAL(20,4) NOT NULL,PRIMARY KEY(tenant,equipment_id)")
			for i := 1; i <= 120; i++ {
				f.exec(0, "INSERT INTO "+f.qualified(0, primary)+" (tenant,id,code,department) VALUES (?,?,?,?)", f.tenant, i, "item"+strconv.Itoa(i), "D1")
				tenant := f.tenant
				if i%3 == 0 {
					tenant += "-other"
				}
				f.exec(1, "INSERT INTO "+f.qualified(1, secondary)+" (tenant,equipment_id,amount) VALUES (?,?,?)", tenant, i, "9007199254740993.1234")
			}
			d := f.definition(primary, secondary, "db_2_schema")
			operation := c.NewID()
			if w := f.prepare(d, "", operation); w.Code != 200 {
				t.Fatalf("prepare: HTTP %d", w.Code)
			}
			f.activate(d, operation)
			code, price := d.Schema.Properties[0].ID, d.Schema.Properties[2].ID
			f.decision.RowFilter = &c.Expression{Op: "eq", Field: d.Schema.Properties[1].ID, Value: raw("D1")}
			q := c.QuerySpec{From: c.Source{SchemaID: d.ID}, Select: []string{code, price}, Page: c.Page{Limit: 50}}
			sample := func() time.Duration {
				start := time.Now()
				result := f.query(q, 200)
				took := time.Since(start)
				if len(result.Data) != 50 || !result.HasMore || result.NextCursor == "" {
					t.Fatal("incomplete first page")
				}
				for i, row := range result.Data {
					id := strconv.Itoa(i + 1)
					want := strconv.Quote("9007199254740993.1234")
					if (i+1)%3 == 0 {
						want = "null"
					}
					if row.ID != id || len(row.Values) != 2 || string(row.Values[code]) != strconv.Quote("item"+id) || string(row.Values[price]) != want {
						t.Fatal("incorrect projection or unexpected source row")
					}
				}
				return took
			}
			for range 10 {
				sample()
			}
			samples := make([]time.Duration, 100)
			for i := range samples {
				samples[i] = sample()
			}
			slices.Sort(samples)
			t.Logf("samples=100 rows=120 page=50 p50_ns=%d p95_ns=%d p99_ns=%d", samples[49], samples[94], samples[98])
		})
	}
}
