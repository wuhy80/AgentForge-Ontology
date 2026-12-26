//go:build subtypebench

package data

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

func TestDataSubtypeLatency(t *testing.T) {
	for _, driver := range []string{"mysql", "postgresql"} {
		t.Run(driver, func(t *testing.T) {
			f := newPlatformSubtypeFixture(t, driver)
			prices := [...]string{"9007199254740993.001", "2.002", "5.003"}
			if len(f.children) != len(prices) {
				t.Fatalf("expected three concrete subtypes, got %d", len(f.children))
			}
			const perChild = 40
			var ids [perChild * len(prices)]string
			for i, child := range f.children {
				insert := "INSERT INTO " + quote(tableName(child.Definition.ID)) + " (tenant_id,id,etag," + quote(columnName(testFieldCode)) + "," + quote(columnName(testFieldDept)) + "," + quote(columnName(testFieldPrice)) + ") VALUES "
				var rows []string
				var args []any
				for j := range perChild {
					// Interleave all three tables in global code order.
					index := j*len(prices) + i
					ids[index] = c.NewID()
					code := fmt.Sprintf("%03d", index+1)
					args = append(args, f.p.TenantID, ids[index], c.NewID(), code, "D", prices[i])
					rows = append(rows, "(?,?,?,?,?,?)")
				}
				if _, err := f.engine.DB().ExecContext(t.Context(), f.core.managedSQL(insert+strings.Join(rows, ",")), args...); err != nil {
					t.Fatalf("seed subtype %d: %T", i, err)
				}
			}

			from := c.Source{SchemaID: f.root.Definition.ID}
			t.Run("page", func(t *testing.T) {
				q := c.QuerySpec{
					From: from, IncludeSubtypes: true,
					Select:  []string{testFieldCode, testFieldPrice},
					OrderBy: []c.Order{{Field: testFieldCode, Direction: "asc"}},
					Page:    c.Page{Limit: 50},
				}
				measureSubtypeLatency(t, f, q, func(result c.QueryResult) {
					if result.AggregateMode || len(result.Data) != q.Page.Limit || !result.HasMore || result.NextCursor == "" {
						t.Fatal("unexpected subtype first page or continuation")
					}
					for index, row := range result.Data {
						i := index % len(prices)
						if row.SchemaID != f.children[i].Definition.ID || row.ID != ids[index] ||
							string(row.Values[testFieldCode]) != fmt.Sprintf(`"%03d"`, index+1) ||
							string(row.Values[testFieldPrice]) != string(raw(prices[i])) {
							t.Fatalf("unexpected subtype row at position %d", index+1)
						}
					}
				})
			})
			t.Run("aggregate", func(t *testing.T) {
				q := c.QuerySpec{
					From: from, IncludeSubtypes: true,
					Aggregate: &c.AggregateQuery{Measures: []c.AggregateMeasure{
						{ID: "mCount", Op: "count"},
						{ID: "mSum", Op: "sum", Field: testFieldPrice},
					}},
					Page: c.Page{Limit: 1},
				}
				measureSubtypeLatency(t, f, q, func(result c.QueryResult) {
					if !result.AggregateMode || len(result.AggregateRows) != 1 || result.HasMore || result.NextCursor != "" {
						t.Fatal("expected one global subtype aggregate")
					}
					values := result.AggregateRows[0].Values
					// Each triplet sums to 9007199254741000.006, beyond float64 integer precision.
					if string(values["mCount"]) != `"120"` || string(values["mSum"]) != `"360287970189640000.240"` {
						t.Fatal("incorrect subtype count or exact decimal sum")
					}
				})
			})
		})
	}
}

func measureSubtypeLatency(t *testing.T, f *subtypeFixture, q c.QuerySpec, verify func(c.QueryResult)) {
	t.Helper()
	body := mustMutationJSON(t, q)
	sample := func() time.Duration {
		r := httptest.NewRequest(http.MethodPost, "/data/query", bytes.NewReader(body))
		r = r.WithContext(platform.WithPrincipal(r.Context(), f.p))
		w := httptest.NewRecorder()
		start := time.Now()
		f.handler.ServeHTTP(w, r)
		took := time.Since(start)
		if w.Code != http.StatusOK {
			t.Fatalf("subtype query returned HTTP %d", w.Code)
		}
		verify(mutationDecode[c.QueryResult](t, w))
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
	t.Logf("samples=100 rows=120 p50_ns=%d p95_ns=%d p99_ns=%d", samples[49], samples[94], samples[98])
}
