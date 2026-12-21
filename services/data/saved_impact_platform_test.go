package data

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestMySQLSavedQueryImpactStore(t *testing.T) {
	testSavedQueryImpactStore(t, "mysql")
}

func TestPostgreSQLSavedQueryImpactStore(t *testing.T) {
	testSavedQueryImpactStore(t, "postgresql")
}

func testSavedQueryImpactStore(t *testing.T, driver string) {
	t.Helper()
	engine := savedPlatformTestEngine(t, driver)
	h := &handler{cfg: Config{Engine: engine}}
	db := engine.DB()
	ctx := t.Context()
	tenant := "impact-" + c.NewID()
	foreign := tenant + "-other"
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := db.ExecContext(cleanup, h.platformBind("DELETE FROM af_data_saved_queries WHERE tenant_id IN (?,?)"), tenant, foreign); err != nil {
			t.Errorf("clean up saved impact fixtures: %T", err)
		}
	})

	insert := h.platformBind(`INSERT INTO af_data_saved_queries
		(tenant_id,user_id,id,name,name_key,template_json,etag,created_at,updated_at)
		VALUES (?,?,?,?,?,?,?,?,?)`)
	save := func(scope, owner string, input c.SavedQueryInput) string {
		t.Helper()
		id := c.NewID()
		input.Name = id
		body, err := json.Marshal(input)
		if err != nil {
			t.Fatalf("encode saved query fixture: %T", err)
		}
		now := time.Now().UTC()
		if _, err := db.ExecContext(ctx, insert, scope, owner, id, id, []byte(id), string(body), strings.Repeat("a", 64), now, now); err != nil {
			t.Fatalf("insert saved query fixture: %T", err)
		}
		return id
	}
	check := func(t *testing.T, scope, id string, final, referenced bool, status int, code string) {
		t.Helper()
		var impact c.SavedQueryDefinitionImpact
		var err error
		// Use a separate connection from the writer. A blocking lock must fail the test.
		probe, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		if final {
			err = engine.WithTx(probe, func(tx *sql.Tx) error {
				var checkErr error
				impact, checkErr = h.savedQueryImpact(probe, tx, scope, id, true)
				return checkErr
			})
		} else {
			impact, err = h.savedQueryImpact(probe, db, scope, id, false)
		}
		if status != 0 {
			var failure *apiError
			if !errors.As(err, &failure) || failure.status != status || failure.code != code {
				t.Fatalf("expected %d %s, got error type %T", status, code, err)
			}
			return
		}
		if err != nil || impact.Referenced != referenced || impact.EnumAdmissionChecked != final {
			t.Fatalf("wrong impact, expected referenced=%t final=%t, error type %T", referenced, final, err)
		}
	}

	check(t, tenant, c.NewID(), false, false, 0, "")
	check(t, tenant, c.NewID(), true, false, 0, "")
	root, relation, neighbor := c.NewID(), c.NewID(), c.NewID()
	node, join, enum := c.NewID(), c.NewID(), c.NewID()
	sourceOnly, fieldOnly, valueOnly := c.NewID(), c.NewID(), c.NewID()
	first := save(tenant, "a", c.SavedQueryInput{
		Source: c.SavedQuerySource{Kind: "ontology-sql", Text: sourceOnly},
		Query: c.QuerySpec{
			From: c.Source{SchemaID: root}, Select: []string{fieldOnly},
			Where:    &c.Expression{Op: "eq", Field: fieldOnly, Value: json.RawMessage(`"` + valueOnly + `"`)},
			Relation: &c.RelationFilter{LinkID: relation, NeighborSchemaID: neighbor, Direction: "forward", Operator: "exists"},
		},
		Parameters: []c.SavedQueryParameter{{Name: "first"}, {Name: "second", EnumID: enum}},
	})
	rowsRoot := c.NewID()
	save(tenant, "b", c.SavedQueryInput{Query: c.QuerySpec{
		From: c.Source{SchemaID: rowsRoot},
		Rows: &c.RowQuery{
			Nodes: []c.RowQueryNode{{ID: "n0", SchemaID: rowsRoot}, {ID: "n1", SchemaID: c.NewID()}, {ID: "n2", SchemaID: node}},
			Joins: []c.RowQueryJoin{{From: "n0", To: "n1", LinkID: c.NewID()}, {From: "n1", To: "n2", LinkID: join}},
		},
	}})
	simple := func(id string) c.SavedQueryInput {
		return c.SavedQueryInput{Query: c.QuerySpec{From: c.Source{SchemaID: id}}}
	}
	save(foreign, "a", simple(fieldOnly))
	filter := h.savedQueryDefinitionMatch()
	if strings.Count(filter, "?") != 1 {
		t.Fatal("definition filter must bind exactly one ID")
	}
	list := h.platformBind("SELECT COUNT(*) FROM af_data_saved_queries WHERE tenant_id=? AND " + filter)
	for _, tc := range []struct {
		name, id string
		want     bool
	}{
		{"from", root, true}, {"relation", relation, true}, {"neighbor", neighbor, true},
		{"node", node, true}, {"join", join, true}, {"enum", enum, true},
		{"source", sourceOnly, false}, {"field", fieldOnly, false}, {"value", valueOnly, false},
		{"prefix", root[:len(root)-1], false}, {"absent", c.NewID(), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var count int
			if err := db.QueryRowContext(ctx, list, tenant, tc.id).Scan(&count); err != nil || count > 1 || (count == 1) != tc.want {
				t.Fatalf("definition list filter mismatch: %T", err)
			}
			check(t, tenant, tc.id, false, tc.want, 0, "")
			check(t, tenant, tc.id, true, tc.want, 0, "")
		})
	}
	check(t, foreign, fieldOnly, true, true, 0, "")

	t.Run("admission lock", func(t *testing.T) {
		ctx := t.Context()
		writer, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("begin template writer: %T", err)
		}
		defer writer.Rollback()
		var locked string
		lock := h.platformBind("SELECT id FROM af_data_saved_queries WHERE tenant_id=? AND user_id=? AND id=? FOR UPDATE")
		if err := writer.QueryRowContext(ctx, lock, tenant, "a", first).Scan(&locked); err != nil || locked != first {
			t.Fatalf("lock template: %T", err)
		}
		check(t, tenant, enum, false, true, 0, "")
		check(t, foreign, enum, true, false, 0, "")
		check(t, tenant, enum, true, false, 409, "saved_query_admission_busy")
		check(t, tenant, sourceOnly, true, false, 409, "saved_query_admission_busy")
	})
	check(t, tenant, enum, true, true, 0, "")

	// Put a reference at the last sampled row and another immediately beyond it.
	missing, boundary, beyond := c.NewID(), c.NewID(), c.NewID()
	for i := 2; i < savedQueryImpactBudget; i++ {
		save(tenant, fmt.Sprintf("c-%03d", i), simple(c.NewID()))
	}
	check(t, tenant, missing, false, false, 0, "")
	check(t, tenant, missing, true, false, 0, "")
	save(tenant, "d", simple(boundary))
	check(t, tenant, missing, false, false, 422, "saved_query_impact_budget")
	check(t, tenant, boundary, true, true, 0, "")
	save(tenant, "e", simple(beyond))
	for _, final := range []bool{false, true} {
		check(t, tenant, missing, final, false, 422, "saved_query_impact_budget")
		check(t, tenant, beyond, final, false, 422, "saved_query_impact_budget")
		check(t, tenant, boundary, final, true, 0, "")
		check(t, tenant, enum, final, true, 0, "")
	}
}
