package data

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

func TestDataPlatformCapabilities(t *testing.T) {
	var mysqlShape map[string]any
	for _, driver := range []string{"mysql", "postgresql"} {
		t.Run(driver, func(t *testing.T) {
			engine := isolatedPlatformTestEngine(t, driver, "DATA_POSTGRES_MANAGED_TEST_DSN")
			app := NewHandler(Config{Engine: engine})
			call := func(path string, authenticated bool, want int) *httptest.ResponseRecorder {
				t.Helper()
				req := httptest.NewRequest(http.MethodGet, path, nil)
				if authenticated {
					principal := c.Principal{TenantID: c.NewID(), Subject: c.NewID()}
					req = req.WithContext(platform.WithPrincipal(req.Context(), principal))
				}
				w := httptest.NewRecorder()
				app.ServeHTTP(w, req)
				if w.Code != want {
					t.Fatalf("%s returned %d, want %d", path, w.Code, want)
				}
				return w
			}
			call("/readyz", false, 200)
			call("/data/capabilities", false, 401)
			fields := mutationDecode[map[string]any](t, call("/data/capabilities", true, 200))
			expect := func(name string, want any) {
				t.Helper()
				if v, present := fields[name]; !present || !reflect.DeepEqual(v, want) {
					t.Fatalf("unexpected capability %s: %#v", name, v)
				}
			}
			expect("backend", driver)
			expect("dataQuality", true)
			for _, name := range []string{"recordApprovals", "recordLifecycle", "savedQueries", "schemaInheritance", "subtypeQueries", "schemaFamilyMigrations", "aggregates", "transactions", "links", "transactionValueRefs", "perSchemaWriteCapabilities"} {
				expect(name, true)
			}
			for _, name := range []string{"savedQuerySnapshots", "mappedCSVImports", "multiSourceCSVImports", "semanticSearch", "knowledgeAnswers"} {
				expect(name, false)
			}
			expect("crossSourceProjection", true)
			expect("maxMappedTables", float64(maxMappedTables))
			expect("mappedRelationFilter", true)
			expect("linkStorageModes", []any{"managed", "junction", "foreign_key"})
			expect("mappedLinkOperations", []any{"query"})
			expect("crossSourceLinks", false)
			expect("crossSourceLinkNavigation", "mysql-junction-int64")
			expect("crossSourceLinkDrivers", []any{"mysql", "postgresql"})
			expect("crossSourceLinkKeyTypes", []any{"int64", "uuid"})
			expect("crossSourceRelationFilter", "bounded-junction")
			expect("maxCrossSourceLinkKeys", float64(crossSourceLinkKeyLimit))
			expect("maxCrossSourceRelationEdges", float64(crossSourceLinkKeyLimit))
			expect("crossSourceRowQueries", map[string]any{"joinTypes": []any{"inner", "left"}, "maxJoins": float64(maxRowQueryJoins), "aggregates": true,
				"maxEdgesPerJoin": float64(crossSourceLinkKeyLimit), "maxIntermediateRows": float64(crossSourceLinkKeyLimit),
				"maxAggregateIntermediateRows": float64(maxCrossSourceAggregatePaths), "maxInputBytes": float64(c.MaxDataResponseBytes)})
			if driver == "postgresql" {
				expect("schemaFamilyChanges", []any{"safe-additions", c.SchemaFamilyMetadataV1, c.SchemaFamilyAlterationV1, c.SchemaFamilyRetirementV1, c.SchemaFamilyRemovalV1, c.SchemaFamilyCopyV1, c.SchemaFamilyAbstractV1, c.SchemaFamilyReparentV1})
			}
			if driver == "mysql" {
				mysqlShape = fields
			} else {
				if mysqlShape != nil {
					if len(mysqlShape) != len(fields) {
						t.Fatal("capability keys changed across platforms")
					}
					for key, original := range mysqlShape {
						if val, ok := fields[key]; !ok || reflect.TypeOf(val) != reflect.TypeOf(original) {
							t.Fatalf("capability type differs for %s", key)
						}
					}
				}
			}
			app = NewHandler(Config{Engine: engine, SessionChecker: csvTestSessionChecker(func(context.Context, c.SessionCheck) (c.Session, error) {
				t.Fatal("capability discovery fetched a session")
				return c.Session{}, nil
			}), Semantic: &SemanticConfig{Embedding: ModelEndpoint{Model: "fixture"}, Answer: ModelEndpoint{Model: "fixture"}}})
			fields = mutationDecode[map[string]any](t, call("/data/capabilities", true, 200))
			for _, name := range []string{"savedQuerySnapshots", "mappedCSVImports", "multiSourceCSVImports"} {
				expect(name, true)
			}
			for _, name := range []string{"semanticSearch", "knowledgeAnswers"} {
				expect(name, true)
			}
			if err := engine.Close(); err != nil {
				t.Fatal(err)
			}
			call("/readyz", false, 503)
			call("/healthz", false, 200)
		})
	}
}

// BenchmarkDataReadiness times the handler and the database round trips only.
// The script sets a fixed sample count. Keep memory bounded for manual runs.
func BenchmarkDataReadiness(b *testing.B) {
	for _, driver := range []string{"mysql", "postgresql"} {
		b.Run(driver, func(b *testing.B) {
			engine := isolatedPlatformTestEngine(b, driver, "DATA_POSTGRES_MANAGED_TEST_DSN")
			app := NewHandler(Config{Engine: engine})
			request := httptest.NewRequest(http.MethodGet, "/readyz", nil)
			sample := func() time.Duration {
				response := httptest.NewRecorder()
				start := time.Now()
				app.ServeHTTP(response, request)
				elapsed := time.Since(start)
				if response.Code != http.StatusOK {
					b.Fatalf("readiness HTTP %d", response.Code)
				}
				return elapsed
			}
			for range 20 {
				sample()
			}
			latencies := make([]time.Duration, min(b.N, 100000))
			b.ResetTimer()
			for i := range b.N {
				latencies[i%len(latencies)] = sample()
			}
			b.StopTimer()
			slices.Sort(latencies)
			for _, rank := range []int{50, 95, 99} {
				value := latencies[(len(latencies)*rank+99)/100-1]
				b.ReportMetric(float64(value.Nanoseconds()), "p"+strconv.Itoa(rank)+"-ns")
			}
		})
	}
}
