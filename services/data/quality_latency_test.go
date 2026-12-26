//go:build qualitybench

package data

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

// Run only through the disposable data-quality-latency suite. Keep fixture
// setup, request construction and result verification outside each sample.
func TestDataQualityPageLatency(t *testing.T) {
	for _, driver := range []string{"mysql", "postgresql"} {
		t.Run(driver, func(t *testing.T) {
			assertion := qualityAssertion("金额为正", testFieldPrice, "gt", "0.000", false)
			duplicate := qualityDuplicate("部门重复", testFieldDept)
			f := newPlatformMutationFixture(t, driver, func(d *c.Definition) {
				d.Schema.QualityRules = []c.DataQualityRule{assertion, duplicate}
			})
			insert := "INSERT INTO " + quote(tableName(f.current.Definition.ID)) + " (tenant_id,id,etag," + quote(columnName(testFieldCode)) + "," + quote(columnName(testFieldDept)) + "," + quote(columnName(testFieldPrice)) + ") VALUES "
			var rows []string
			var args []any
			for i := range 100 {
				code := strconv.Itoa(i + 1)
				dept := "D" + code
				if i < 10 {
					dept = "shared"
				}
				var amount any = code + ".000"
				if i >= 95 {
					amount = nil
				}
				args = append(args, f.p.TenantID, c.NewID(), c.NewID(), code, dept, amount)
				rows = append(rows, "(?,?,?,?,?,?)")
			}
			if _, err := f.engine.DB().ExecContext(t.Context(), f.core.managedSQL(insert+strings.Join(rows, ",")), args...); err != nil {
				t.Fatalf("quality page fixture: %T", err)
			}
			body := mustMutationJSON(t, c.DataQualityCheckRequest{Limit: 100})
			sample := func() time.Duration {
				r := httptest.NewRequest(http.MethodPost, "/data/schemas/"+f.current.Definition.ID+"/quality/check", bytes.NewReader(body))
				r = r.WithContext(platform.WithPrincipal(r.Context(), f.p))
				w := httptest.NewRecorder()
				start := time.Now()
				f.handler.ServeHTTP(w, r)
				took := time.Since(start)
				if w.Code != 200 {
					t.Fatalf("quality page returned HTTP %d", w.Code)
				}
				page := mutationDecode[c.DataQualityCheckResult](t, w)
				if page.Checked != 100 || page.HasMore || len(page.Data) != 15 {
					t.Fatal("unexpected quality issue count")
				}
				counts := map[string]int{}
				for _, issue := range page.Data {
					if len(issue.RuleIDs) != 1 {
						t.Fatal("unexpected number of matched rules")
					}
					counts[issue.RuleIDs[0]]++
				}
				if counts[assertion.ID] != 5 || counts[duplicate.ID] != 10 {
					t.Fatal("incorrect quality issues")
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
			t.Logf("samples=100 rows=100 issues=15 p50_ns=%d p95_ns=%d p99_ns=%d", samples[49], samples[94], samples[98])
		})
	}
}
