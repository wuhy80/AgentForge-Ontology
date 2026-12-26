//go:build semanticbench

package data

import (
	"slices"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

// This measures a warm, authorized domain using a loopback model stub.
// The same 32 chunks are visible for all three modes and both platforms.
func TestDataSemanticLatency(t *testing.T) {
	for _, driver := range []string{"mysql", "postgresql"} {
		t.Run(driver, func(t *testing.T) {
			model := newSemanticModelFixture(t)
			f := newFulltextFixture(t, driver, func(cfg *Config) {
				cfg.Semantic = &SemanticConfig{Embedding: ModelEndpoint{BaseURL: model.url, Model: "fixture"}, Answer: ModelEndpoint{BaseURL: model.url, Model: "fixture-chat"}}
			})
			t.Cleanup(func() {
				if _, err := f.engine.DB().Exec(sourceBind(driver, "DELETE FROM af_data_semantic_vectors WHERE tenant_id=?"), f.tenant); err != nil {
					t.Errorf("clean up vectors: %T", err)
				}
			})
			m := f.model(c.NewID(), "检索资料")
			f.publishModel(m.Definition, "")
			const focus = "汽车保养需要定期检查轮胎。"
			first := f.insert(m, "公开", focus, "私有")
			visible := map[string]string{first.ID: first.ETag}
			for range 31 {
				row := f.insert(m, "公开", "香蕉是一种水果。", "私有")
				visible[row.ID] = row.ETag
			}
			for range 8 {
				f.insert(m, "隐藏", "车辆保养", "私有")
			}
			f.query = func(string) c.Decision {
				return c.Decision{Allow: true, State: "policy", ReadFields: []string{m.body}, RowFilter: &c.Expression{Op: "eq", Field: m.title, Value: raw("公开")}}
			}
			for _, mode := range []string{"semantic", "hybrid", "answer"} {
				t.Run(mode, func(t *testing.T) {
					req := c.SemanticSearchRequest{Text: "车子如何保养", Mode: mode, SchemaIDs: []string{m.ID}, Limit: 5}
					path := "/data/semantic-search"
					if mode == "answer" {
						path = "/data/knowledge/ask"
						req.Mode = "hybrid"
					}
					sample := func() time.Duration {
						start := time.Now()
						w := f.call("POST", path, req, "", 200)
						var hits []c.SemanticHit
						var elapsed time.Duration
						if mode == "answer" {
							answer := mutationDecode[c.KnowledgeAnswer](t, w)
							elapsed = time.Since(start)
							if answer.Insufficient || len(answer.Citations) != 1 || answer.Answer == "" {
								t.Fatal("missing current answer")
							}
							hits = answer.Citations
						} else {
							page := mutationDecode[c.SemanticSearchResult](t, w)
							elapsed = time.Since(start)
							if !page.HasMore || len(page.Data) != 5 || page.Mode != mode {
								t.Fatal("unexpected ranking response")
							}
							hits = page.Data
						}
						if hits[0].RecordID != first.ID || hits[0].Text != focus {
							t.Fatal("expected authorized vehicle evidence first")
						}
						seen := map[string]bool{}
						for _, hit := range hits {
							etag, ok := visible[hit.RecordID]
							if !ok || seen[hit.RecordID] || hit.RecordETag != etag || hit.FieldID != m.body || hit.SchemaID != m.ID {
								t.Fatal("invalid or unauthorized evidence")
							}
							seen[hit.RecordID] = true
						}
						return elapsed
					}
					for range 10 {
						sample()
					}
					before := len(model.inputs)
					samples := make([]time.Duration, 100)
					for i := range samples {
						samples[i] = sample()
					}
					if len(model.inputs) != before+100 {
						t.Fatal("warm requests must only embed their query")
					}
					slices.Sort(samples)
					t.Logf("samples=100 rows=40 visible=32 p50_ns=%d p95_ns=%d p99_ns=%d", samples[49], samples[94], samples[98])
				})
			}
		})
	}
}
