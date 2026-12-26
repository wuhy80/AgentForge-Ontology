//go:build fulltextbench

package data

import (
	"slices"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

// Use the same session, metadata, authorization, and request path on both
// platforms. Validate every page outside its measured interval.
func TestDataFulltextLatency(t *testing.T) {
	for _, driver := range []string{"mysql", "postgresql"} {
		t.Run(driver, func(t *testing.T) {
			f := newFulltextFixture(t, driver)
			m := f.model(c.NewID(), "知识条目")
			f.publishModel(m.Definition, "")
			const term = "知识图谱"
			var visible []string
			for i := 0; i < 120; i++ {
				title, body := "公开", "知识图谱的应用"
				switch i % 4 {
				case 2:
					title = "隐藏"
				case 3:
					body = "普通内容"
				}
				row := f.insert(m, title, body, "知识图谱私有资料")
				if i%4 < 2 {
					visible = append(visible, row.ID)
				}
			}
			slices.Sort(visible)
			grant := c.Decision{Allow: true, State: "policy", ReadFields: []string{m.body}, RowFilter: &c.Expression{Op: "ne", Field: m.title, Value: raw("隐藏")}}
			f.query = func(string) c.Decision { return grant }
			req := c.SearchRequest{CategoryID: m.CategoryID, SchemaIDs: []string{m.ID}, Text: term, Limit: 25}
			sample := func() time.Duration {
				start := time.Now()
				result := f.search(req)
				elapsed := time.Since(start)
				if len(result.Data) != req.Limit || !result.HasMore || result.NextCursor == "" {
					t.Fatal("incomplete search page")
				}
				for i, hit := range result.Data {
					if hit.ID != visible[i] || hit.SchemaID != m.ID || len(hit.Fields) != 1 || hit.Fields[0].FieldID != m.body {
						t.Fatal("unexpected search result or authorization")
					}
					parts := hit.Fields[0].Fragments
					if len(parts) != 2 || !parts[0].Match || parts[0].Text != term || parts[1].Match || parts[1].Text != "的应用" {
						t.Fatal("unexpected search fragments")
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
