package data

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

func TestMySQLSourceRegistryLimits(t *testing.T) {
	testSourceRegistryLimits(t, "mysql")
}

func TestPostgreSQLSourceRegistryLimits(t *testing.T) {
	testSourceRegistryLimits(t, "postgresql")
}

func testSourceRegistryLimits(t *testing.T, driver string) {
	engine := sourceRegistryTestEngine(t, driver)
	db := engine.DB()
	app := NewHandler(Config{Engine: engine, DataSourceKey: c.NewID()})
	tenant, other := c.NewID(), c.NewID()
	prefix := "registry_" + strings.ReplaceAll(c.NewID(), "-", "")
	guards := []any{digest("data-source-tenant:" + tenant), digest("data-source-tenant:" + other)}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		for _, statement := range []string{
			"DELETE FROM af_data_gates WHERE tenant_id IN (?,?)",
			"DELETE FROM af_data_sources WHERE tenant_id IN (?,?)",
		} {
			if _, err := db.ExecContext(ctx, sourceBind(driver, statement), tenant, other); err != nil {
				t.Error("clean isolated source registry rows")
			}
		}
		// Guards have no tenant column. Only remove keys for these random
		// tenants and endpoints, including endpoints replaced by a later PUT.
		marks := strings.Repeat("?,", len(guards)-1) + "?"
		if _, err := db.ExecContext(ctx, sourceBind(driver, "DELETE FROM af_data_source_guards WHERE endpoint_key IN ("+marks+")"), guards...); err != nil {
			t.Error("clean isolated source registry guards")
		}
	})

	// Build inputs before starting concurrent requests. The external driver
	// stays the same on both platforms and no source is ever enabled.
	input := func(suffix string) c.DataSourceInput {
		name := prefix + "_" + suffix
		in := c.DataSourceInput{Name: name, Driver: "mysql", Host: "registry.invalid", Port: 3306,
			Database: name, Username: "offline", TenantIsolation: "dedicated", Enabled: false}
		guards = append(guards, endpointKey(c.DataSource{Driver: in.Driver, Host: in.Host, Port: in.Port, Database: in.Database}))
		return in
	}
	const path = "/data/sources"
	request := func(ctx context.Context, scope, method, url, etag string, in *c.DataSourceInput) *httptest.ResponseRecorder {
		var body bytes.Buffer
		if in != nil {
			_ = json.NewEncoder(&body).Encode(in)
		}
		p := c.Principal{TenantID: scope, Subject: "source-admin"}
		ctx = platform.WithPrincipal(ctx, p)
		ctx = platform.WithSessionUser(ctx, c.User{ID: p.Subject, TenantID: scope, Enabled: true, Administrator: true})
		r := httptest.NewRequestWithContext(ctx, method, url, &body)
		r.Header.Set("Content-Type", "application/json")
		if etag != "" {
			r.Header.Set("If-Match", `"`+etag+`"`)
		}
		w := httptest.NewRecorder()
		app.ServeHTTP(w, r)
		return w
	}
	check := func(t *testing.T, w *httptest.ResponseRecorder, status int, code string, out any) {
		t.Helper()
		if w.Code != status {
			t.Fatalf("source registry HTTP status %d, want %d", w.Code, status)
		}
		if code != "" {
			var problem c.Error
			if json.Unmarshal(w.Body.Bytes(), &problem) != nil || problem.Code != code {
				t.Fatalf("expected source registry error code %s", code)
			}
		}
		if out != nil && json.Unmarshal(w.Body.Bytes(), out) != nil {
			t.Fatal("decode source registry result")
		}
	}

	t.Run("concurrent tenant quota", func(t *testing.T) {
		ctx := t.Context()
		for i := 0; i < 99; i++ {
			in := input(fmt.Sprintf("entry_%02d", i))
			check(t, request(ctx, tenant, "POST", path, "", &in), 201, "", nil)
		}
		// Different endpoints avoid serializing both requests on a shared
		// endpoint guard instead of the tenant's final directory slot.
		candidates := []c.DataSourceInput{input("race_a"), input("race_b")}
		start := make(chan struct{})
		var ready, done sync.WaitGroup
		var results [2]*httptest.ResponseRecorder
		for i := range candidates {
			ready.Add(1)
			done.Go(func() {
				ready.Done()
				<-start
				results[i] = request(ctx, tenant, "POST", path, "", &candidates[i])
			})
		}
		ready.Wait()
		close(start)
		done.Wait()
		winner := 0
		if results[1].Code == 201 {
			winner = 1
		}
		var created c.DataSource
		check(t, results[winner], 201, "", &created)
		check(t, results[1-winner], 422, "budget_exceeded", nil)
		if created.ID == "" || created.TenantID != tenant || created.Name != candidates[winner].Name || created.Enabled {
			t.Fatal("unexpected source in final directory slot")
		}
		check(t, request(ctx, other, "GET", path+"/"+created.ID, "", nil), 404, "source_not_found", nil)
		independent := input("other")
		independent.Name = created.Name
		var isolated c.DataSource
		check(t, request(ctx, other, "POST", path, "", &independent), 201, "", &isolated)
		check(t, request(ctx, tenant, "GET", path+"/"+isolated.ID, "", nil), 404, "source_not_found", nil)
		for _, expected := range []struct {
			scope, id string
			count     int
		}{{tenant, created.ID, 100}, {other, isolated.ID, 1}} {
			var list struct {
				Data    []c.DataSource
				HasMore bool
			}
			check(t, request(ctx, expected.scope, "GET", path, "", nil), 200, "", &list)
			seen := make(map[string]bool)
			for _, entry := range list.Data {
				if entry.TenantID != expected.scope || entry.Enabled || entry.Name == candidates[1-winner].Name {
					t.Fatal("unexpected source in tenant directory")
				}
				seen[entry.ID] = true
			}
			if list.HasMore || len(list.Data) != expected.count || len(seen) != expected.count || !seen[expected.id] {
				t.Fatal("tenant directory did not retain exactly the accepted registrations")
			}
		}
	})

	for _, kind := range []c.Kind{c.KindSchema, c.KindLink} {
		t.Run(string(kind)+" binding", func(t *testing.T) {
			ctx := t.Context()
			in := input(string(kind))
			var saved c.DataSource
			check(t, request(ctx, other, "POST", path, "", &in), 201, "", &saved)
			if saved.ID == "" || saved.ETag == "" || saved.Database != in.Database || saved.Enabled {
				t.Fatal("invalid disabled source fixture")
			}
			def := c.Definition{ID: c.NewID(), TenantID: other, Kind: kind}
			switch kind {
			case c.KindSchema:
				def.Schema = &c.Schema{Mode: "db_2_schema", StorageLayout: "single",
					StorageBinding: &c.StorageBinding{DataSourceID: saved.ID, Table: "objects", IDColumn: "id"}}
			case c.KindLink:
				def.Link = &c.Link{SourceSchemaID: c.NewID(), TargetSchemaID: c.NewID(),
					StorageBinding: &c.LinkStorageBinding{Mode: "junction", DataSourceID: saved.ID,
						Table: "edges", SourceColumn: "source_id", TargetColumn: "target_id"}}
			}
			raw, err := json.Marshal(def)
			if err != nil {
				t.Fatal("encode isolated binding")
			}
			const gate = `INSERT INTO af_data_gates
				(tenant_id,definition_id,digest,previous_digest,operation_id,status,definition,storage_signature)
				VALUES (?,?,?,'',?,'ready',?,?)`
			if _, err := db.ExecContext(ctx, sourceBind(driver, gate), other, def.ID, digest(def), c.NewID(), string(raw), digest(def.ID)); err != nil {
				t.Fatal("create isolated binding")
			}
			url := path + "/" + saved.ID
			in.Database = input(string(kind) + "_moved").Database
			check(t, request(ctx, other, "PUT", url, saved.ETag, &in), 409, "source_in_use", nil)
			var unchanged c.DataSource
			check(t, request(ctx, other, "GET", url, "", nil), 200, "", &unchanged)
			if unchanged.Database != saved.Database || unchanged.ETag != saved.ETag {
				t.Fatal("rejected relocation changed the source")
			}
			const release = "DELETE FROM af_data_gates WHERE tenant_id=? AND definition_id=?"
			if _, err := db.ExecContext(ctx, sourceBind(driver, release), other, def.ID); err != nil {
				t.Fatal("remove isolated binding")
			}
			var moved, reloaded c.DataSource
			check(t, request(ctx, other, "PUT", url, saved.ETag, &in), 200, "", &moved)
			check(t, request(ctx, other, "GET", url, "", nil), 200, "", &reloaded)
			if moved.ID != saved.ID || moved.Database != in.Database || moved.ETag == "" || moved.ETag == saved.ETag ||
				reloaded.ETag != moved.ETag || reloaded.Database != in.Database || reloaded.Enabled {
				t.Fatal("unbound source relocation did not persist")
			}
		})
	}
}
