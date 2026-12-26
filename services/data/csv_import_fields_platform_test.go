package data

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestMySQLManagedCSVFields(t *testing.T) {
	testManagedCSVFields(t, "mysql")
}

func TestPostgreSQLManagedCSVFields(t *testing.T) {
	testManagedCSVFields(t, "postgresql")
}

func TestCSVFieldReplacementInvalidInput(t *testing.T) {
	var revision int
	valid := c.CSVImportFieldReplacement{SchemaID: c.NewID(), SchemaETag: digest(c.NewID()), FromFieldID: c.NewID(), ToFieldID: c.NewID(),
		Revision: &revision, ControlRevision: &revision}
	for name, invalidate := range map[string]func(*c.CSVImportFieldReplacement){
		"same field":       func(r *c.CSVImportFieldReplacement) { r.ToFieldID = r.FromFieldID },
		"field name":       func(r *c.CSVImportFieldReplacement) { r.FromFieldID = "原值" },
		"missing digest":   func(r *c.CSVImportFieldReplacement) { r.SchemaETag = "" },
		"missing revision": func(r *c.CSVImportFieldReplacement) { r.Revision = nil },
		"missing control":  func(r *c.CSVImportFieldReplacement) { r.ControlRevision = nil },
	} {
		t.Run(name, func(t *testing.T) {
			input := valid
			invalidate(&input)
			_, err := new(handler).replaceCSVImportField(t.Context(), c.Principal{}, c.NewID(), input)
			assertImportProblem(t, err, "invalid_import_binding")
		})
	}
}

func TestCSVImportContinuationRejectsMappedLinks(t *testing.T) {
	p := c.Principal{TenantID: c.NewID(), Subject: c.NewID()}
	selected := csvChunkTarget{SchemaID: c.NewID(), ETag: digest(c.NewID()),
		Mapped: &mappedCSVTarget{SourceID: c.NewID(), Identity: digest(c.NewID())},
		Links:  []c.TransactionLinkCreate{{LinkID: c.NewID(), ClientKey: "edge", Source: c.TransactionEndpoint{ClientKey: "row"}, Target: c.TransactionEndpoint{ID: c.NewID()}}},
	}
	h := new(handler)
	h.cfg.SessionChecker = csvTestSessionChecker(func(context.Context, c.SessionCheck) (c.Session, error) {
		return c.Session{User: c.User{ID: p.Subject, TenantID: p.TenantID, Enabled: true}, ExpiresAt: time.Now().Add(time.Hour).Unix()}, nil
	})
	err := h.checkCSVImportContinuation(t.Context(), nil, p, selected, digest(c.NewID()))
	assertImportProblem(t, err, "import_links_unsupported")
}

func TestCSVFieldReplacementBudget(t *testing.T) {
	const limit = c.MaxDataRequestBytes - 1024
	raw := make([]byte, limit+1)
	plan := mustMutationJSON(t, csvTargetPlan{Chunks: []csvChunkTarget{{
		SchemaID: c.NewID(), ETag: digest(c.NewID()),
		Links: []c.TransactionLinkCreate{{
			LinkID: c.NewID(), ClientKey: "edge", Source: c.TransactionEndpoint{ClientKey: "row"}, Target: c.TransactionEndpoint{ID: c.NewID()},
		}},
	}}})
	for _, tc := range []struct {
		name string
		plan []byte
	}{{"plain", nil}, {"linked", plan}} {
		t.Run(tc.name, func(t *testing.T) {
			maxChunkBytes := limit - len(tc.plan)
			if err := checkCSVFieldReplacementBudget(raw[:maxChunkBytes], tc.plan); err != nil {
				t.Fatalf("exact budget rejected: %v", err)
			}
			err := checkCSVFieldReplacementBudget(raw[:maxChunkBytes+1], tc.plan)
			if api, ok := err.(*apiError); !ok || api.status != http.StatusRequestEntityTooLarge || api.code != "request_too_large" {
				t.Fatalf("expected 413 request_too_large one byte over budget, got %v", err)
			}
		})
	}
}

func testManagedCSVFields(t *testing.T, driver string) {
	// Submitting and resuming imports puts runnable jobs on the shared queue.
	if os.Getenv("DATA_TEST_CSV_WORKER") != "1" {
		t.Skip("requires DATA_TEST_CSV_WORKER=1 and a dedicated disposable database")
	}
	engine := isolatedPlatformTestEngine(t, driver, "DATA_POSTGRES_WRITE_TEST_DSN")
	f := newTransactionLinkFixture(t)
	f.p = c.Principal{TenantID: c.NewID(), Subject: c.NewID()}
	h, p := f.h, f.p
	h.cfg.Engine = engine
	fingerprint := digest(c.NewID())
	revoked := false
	h.cfg.SessionChecker = csvTestSessionChecker(func(_ context.Context, check c.SessionCheck) (c.Session, error) {
		if revoked || check.SessionFingerprint != fingerprint || check.Token != "" || check.Method != http.MethodGet {
			return c.Session{}, nil
		}
		return c.Session{User: c.User{ID: p.Subject, TenantID: p.TenantID, Enabled: true}, ExpiresAt: time.Now().Add(time.Hour).Unix()}, nil
	})

	from, to := c.NewID(), c.NewID()
	d, other, edge := testDefinition(), testDefinition(), pgDDLTestLink("N:M")
	d.ID, other.ID = c.NewID(), c.NewID()
	d.Schema.Properties = append(d.Schema.Properties,
		c.Property{ID: from, Name: "原值", DataType: "string", Nullable: true},
		c.Property{ID: to, Name: "新值", DataType: "string", Nullable: true})
	other.Name, edge.Name = "目标", "关联目标"
	edge.Link.SourceSchemaID, edge.Link.TargetSchemaID = d.ID, other.ID
	category, group := c.NewID(), c.NewID()
	for _, def := range []*c.Definition{&d, &other, &edge} {
		def.TenantID, def.CategoryID, def.GroupID = p.TenantID, category, group
		f.definitions[def.ID] = c.CurrentDefinition{Definition: *def, ETag: digest(*def), Status: "active"}
	}
	createManagedReadTable(t, engine, d)
	createManagedReadTable(t, engine, other)
	endpoints := &managedReadFixture{engine: engine, d: other}
	relations := &managedRelationFixture{managedReadFixture: endpoints, left: d, right: other, edge: edge}
	relations.createLink(t, edge)
	existing := c.NewID()
	endpoints.insert(t, p.TenantID, existing, map[string]any{testFieldCode: "EX", testFieldDept: "D1"})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, table := range []string{"af_data_csv_imports", "af_data_csv_import_owners"} {
			stmt := h.platformBind("DELETE FROM " + table + " WHERE tenant_id=? AND subject_id=?")
			if _, err := engine.DB().ExecContext(ctx, stmt, p.TenantID, p.Subject); err != nil {
				t.Errorf("clean up %s: %T", table, err)
			}
		}
	})

	ctx := t.Context()
	etag := digest(d)
	row := func(key string) c.TransactionOperation {
		item := transactionCreate(d.ID, key, key)
		item.SchemaETag, item.Values[from] = etag, raw("值-"+key)
		return item
	}
	input := c.CSVImportRequest{SchemaID: d.ID, ETag: etag, Chunks: [][]c.TransactionOperation{{row("done")}, {row("pending")}}}
	submit := func(id string, input c.CSVImportRequest) error {
		r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/data/csv-imports", bytes.NewReader(mustMutationJSON(t, input)))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Idempotency-Key", id)
		_, err := h.createCSVImport(httptest.NewRecorder(), r, p, fingerprint)
		return err
	}
	plain, linked, mixed := c.NewID(), c.NewID(), c.NewID()
	if err := submit(plain, input); err != nil {
		t.Fatalf("submit plain import: %v", err)
	}
	input.Links = [][]c.TransactionLinkCreate{nil, {{
		LinkID: edge.ID, ClientKey: "edge", Source: c.TransactionEndpoint{ClientKey: "pending"}, Target: c.TransactionEndpoint{ID: existing},
	}}}
	allow := f.authorize
	f.authorize = func(req c.AuthorizationRequest) c.Decision {
		decision := allow(req)
		if req.Operation == "instance.read" && req.ResourceID == other.ID {
			decision.RowFilter = &c.Expression{Op: "eq", Field: testFieldDept, Value: raw("D2")}
		}
		return decision
	}
	assertImportProblem(t, submit(linked, input), "not_found")
	f.authorize = allow
	if err := submit(linked, input); err != nil {
		t.Fatalf("submit linked import: %v", err)
	}

	// Model a later source block without opening an external database. A
	// replacement for d must neither resolve nor rewrite that block.
	later := transactionCreate(other.ID, "later", "later")
	later.SchemaETag = digest(other)
	multi := input
	multi.MultiSource, multi.Links = true, nil
	multi.Chunks = append(multi.Chunks, []c.TransactionOperation{later})
	if err := submit(mixed, multi); err != nil {
		t.Fatalf("submit multi-model import: %v", err)
	}
	setTarget := func(t *testing.T, id string, target []byte, pending string) {
		t.Helper()
		const update = "UPDATE af_data_csv_imports SET mapped_target=?,mapped_pending=? WHERE tenant_id=? AND subject_id=? AND id=?"
		if _, err := engine.DB().ExecContext(t.Context(), h.platformBind(update), target, pending, p.TenantID, p.Subject, id); err != nil {
			t.Fatal(err)
		}
	}
	mapped := mappedCSVTarget{SourceID: c.NewID(), Identity: digest(c.NewID())}
	source := csvChunkTarget{SchemaID: other.ID, ETag: later.SchemaETag, Mapped: &mapped}
	setTarget(t, mixed, mustMutationJSON(t, csvTargetPlan{Chunks: []csvChunkTarget{
		{SchemaID: d.ID, ETag: etag}, {SchemaID: d.ID, ETag: etag}, source,
	}}), "")

	// Model a completed first chunk without advancing the global CSV queue.
	const progress = "UPDATE af_data_csv_imports SET next_chunk=1 WHERE tenant_id=? AND subject_id=? AND id=?"
	for _, id := range []string{plain, linked, mixed} {
		if _, err := engine.DB().ExecContext(ctx, h.platformBind(progress), p.TenantID, p.Subject, id); err != nil {
			t.Fatal(err)
		}
	}
	// A rename changes the current digest but keeps the same physical columns.
	d.Name = "设备改名"
	current := digest(d)
	f.definitions[d.ID] = c.CurrentDefinition{Definition: d, ETag: current, Status: "active"}
	const rename = "UPDATE af_data_gates SET digest=?,definition=? WHERE tenant_id=? AND definition_id=?"
	if _, err := engine.DB().ExecContext(ctx, h.platformBind(rename), current, string(mustMutationJSON(t, d)), p.TenantID, d.ID); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, id string }{{"plain", plain}, {"linked", linked}, {"mixed", mixed}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			pause := c.CSVImportPause{Paused: true}
			paused, err := h.pauseCSVImport(ctx, p, tc.id, pause)
			if err != nil || paused.Status != "paused" || paused.Completed != 1 || paused.Revision != 0 || paused.ControlRevision != 1 {
				t.Fatalf("pause failed: %v", err)
			}
			if replay, err := h.pauseCSVImport(ctx, p, tc.id, pause); err != nil || !reflect.DeepEqual(replay, paused) {
				t.Fatalf("pause replay changed the job: %v", err)
			}
			change := c.CSVImportFieldReplacement{SchemaID: d.ID, SchemaETag: current, FromFieldID: from, ToFieldID: to,
				Revision: &paused.Revision, ControlRevision: &paused.ControlRevision}
			resume := c.CSVImportPause{ControlRevision: paused.ControlRevision}
			_, err = h.pauseCSVImport(ctx, p, tc.id, resume)
			assertImportProblem(t, err, "invalid_import_schema")
			f.authorize = func(req c.AuthorizationRequest) c.Decision {
				decision := allow(req)
				decision.WriteFields = []string{from, testFieldCode, testFieldDept}
				return decision
			}
			_, err = h.replaceCSVImportField(ctx, p, tc.id, change)
			f.authorize = allow
			assertImportProblem(t, err, "forbidden_field")
			conflict := change
			conflict.ToFieldID = testFieldCode
			_, err = h.replaceCSVImportField(ctx, p, tc.id, conflict)
			assertImportProblem(t, err, "import_field_conflict")
			updated, err := h.replaceCSVImportField(ctx, p, tc.id, change)
			if err != nil || updated.Status != "paused" || updated.Revision != 1 || updated.ControlRevision != 2 {
				t.Fatalf("replace failed: %v", err)
			}
			_, err = h.replaceCSVImportField(ctx, p, tc.id, change)
			assertImportProblem(t, err, "invalid_import_state")

			var tag string
			var chunksRaw, planRaw []byte
			const lookup = "SELECT schema_etag,chunk_data,mapped_target FROM af_data_csv_imports WHERE tenant_id=? AND subject_id=? AND id=?"
			if err := engine.DB().QueryRowContext(ctx, h.platformBind(lookup), p.TenantID, p.Subject, tc.id).Scan(&tag, &chunksRaw, &planRaw); err != nil {
				t.Fatal(err)
			}
			var chunks [][]c.TransactionOperation
			pending := row("pending")
			pending.SchemaETag, pending.Values[to] = current, pending.Values[from]
			delete(pending.Values, from)
			wantChunks := [][]c.TransactionOperation{{row("done")}, {pending}}
			wantPlan := []csvChunkTarget{{SchemaID: d.ID, ETag: etag}, {SchemaID: d.ID, ETag: current}}
			switch tc.id {
			case linked:
				wantPlan[1].Links = input.Links[1]
			case mixed:
				wantChunks = append(wantChunks, []c.TransactionOperation{later})
				wantPlan = append(wantPlan, source)
			}
			if tag != current || json.Unmarshal(chunksRaw, &chunks) != nil || !reflect.DeepEqual(chunks, wantChunks) {
				t.Fatal("replacement must migrate only the pending row and its schema digest")
			}
			if tc.id != plain {
				var plan csvTargetPlan
				if json.Unmarshal(planRaw, &plan) != nil || !reflect.DeepEqual(plan.Chunks, wantPlan) {
					t.Fatal("replacement changed a completed target, link or source binding")
				}
			} else if planRaw != nil {
				t.Fatal("plain managed import must keep a NULL target plan")
			}

			resume.ControlRevision = updated.ControlRevision
			if tc.id == plain {
				// Use the current digest so a stale definition cannot mask a
				// mismatch between a stored source and a managed model.
				reverse := c.CSVImportFieldReplacement{SchemaID: d.ID, SchemaETag: current, FromFieldID: to, ToFieldID: from,
					Revision: &updated.Revision, ControlRevision: &updated.ControlRevision}
				setTarget(t, plain, mustMutationJSON(t, mapped), "")
				_, err = h.replaceCSVImportField(ctx, p, plain, reverse)
				assertImportProblem(t, err, "invalid_import_state")
				_, err = h.pauseCSVImport(ctx, p, plain, resume)
				assertImportProblem(t, err, "source_changed")

				setTarget(t, plain, mustMutationJSON(t, mapped), digest(chunks[1]))
				_, err = h.replaceCSVImportField(ctx, p, plain, reverse)
				assertImportProblem(t, err, "invalid_import_state")
				_, err = h.pauseCSVImport(ctx, p, plain, resume)
				assertImportProblem(t, err, "invalid_import_state")
				setTarget(t, plain, nil, "")
			}
			revoked = true
			_, err = h.pauseCSVImport(ctx, p, tc.id, resume)
			revoked = false
			assertImportProblem(t, err, "import_session_changed")
			resumed, err := h.pauseCSVImport(ctx, p, tc.id, resume)
			if err != nil || resumed.Status != "queued" || resumed.Completed != 1 || resumed.Revision != 1 || resumed.ControlRevision != 3 {
				t.Fatalf("resume failed: %v", err)
			}
			if replay, err := h.pauseCSVImport(ctx, p, tc.id, resume); err != nil || !reflect.DeepEqual(replay, resumed) {
				t.Fatalf("resume replay changed the job: %v", err)
			}
		})
	}
}
