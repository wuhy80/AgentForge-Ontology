package data

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestPostgreSQLManagedPublication(t *testing.T) {
	testPGManagedPublication(t, false)
}

func TestPostgreSQLManagedCompositionPublication(t *testing.T) {
	testPGManagedPublication(t, true)
}

func testPGManagedPublication(t *testing.T, composition bool) {
	engine := isolatedPlatformTestEngine(t, "postgresql", "DATA_POSTGRES_MANAGED_TEST_DSN")
	db, ctx := engine.DB(), t.Context()
	tenant, token := c.NewID(), c.NewID()
	var current sync.Map
	metadata := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Header.Get("X-Tenant-ID") != tenant || r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		item, ok := current.Load(r.URL.Path)
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(item)
	}))
	t.Cleanup(metadata.Close)
	h := NewHandler(Config{Engine: engine, MetadataURL: metadata.URL, ServiceToken: token})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := db.ExecContext(ctx, "DELETE FROM public.af_data_gates WHERE tenant_id=$1", tenant); err != nil {
			t.Error("could not clean up publication gates")
		}
	})

	post := func(phase string, body any, want int, statusOrCode string) c.PrepareResult {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal("could not encode publication request")
		}
		r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/internal/publications/"+phase, bytes.NewReader(raw))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("X-Tenant-ID", tenant)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s returned HTTP %d, want %d", phase, w.Code, want)
		}
		var result c.PrepareResult
		if want == http.StatusOK {
			var operation string
			switch req := body.(type) {
			case c.PrepareRequest:
				operation = req.OperationID
			case c.ActivateRequest:
				operation = req.OperationID
			}
			if json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Status != statusOrCode || result.OperationID != operation {
				t.Fatalf("%s did not return the expected operation and %s status", phase, statusOrCode)
			}
		} else {
			var failure c.Error
			if json.Unmarshal(w.Body.Bytes(), &failure) != nil || failure.Code != statusOrCode {
				t.Fatalf("%s did not return error code %s", phase, statusOrCode)
			}
		}
		return result
	}
	checkGate := func(req c.PrepareRequest, want string) {
		t.Helper()
		var operation, sum, previous, status string
		var raw []byte
		err := db.QueryRowContext(ctx, `SELECT operation_id,digest,previous_digest,status,definition
			FROM public.af_data_gates WHERE tenant_id=$1 AND definition_id=$2`, tenant, req.Definition.ID).
			Scan(&operation, &sum, &previous, &status, &raw)
		if want == "" {
			if !errors.Is(err, sql.ErrNoRows) {
				t.Fatal("expected no publication gate")
			}
			return
		}
		var stored c.Definition
		if err != nil || operation != req.OperationID || sum != req.Digest || previous != req.PreviousDigest ||
			status != want || json.Unmarshal(raw, &stored) != nil || digest(stored) != req.Digest {
			t.Fatalf("%s gate does not match the original publication", want)
		}
	}
	tableOID := func(name string) int64 {
		t.Helper()
		var oid int64
		if err := db.QueryRowContext(ctx, "SELECT COALESCE(to_regclass($1)::oid::bigint,0)", "public."+pgManagedIdent(name)).Scan(&oid); err != nil {
			t.Fatal("could not inspect managed table identity")
		}
		return oid
	}
	// Register endpoints first so cleanup drops the dependent Link first.
	reserve := func(d c.Definition) pgManagedTable {
		t.Helper()
		spec, err := postgresManagedTable(d)
		if err != nil || tableOID(spec.name) != 0 {
			t.Fatal("expected an unused managed table name")
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if _, err := db.ExecContext(ctx, "DROP TABLE IF EXISTS public."+pgManagedIdent(spec.name)); err != nil {
				t.Error("could not clean up managed publication table")
			}
		})
		return spec
	}
	setCurrent := func(d c.Definition) {
		current.Store("/metadata/definitions/"+d.ID, c.CurrentDefinition{Definition: d, ETag: digest(d), Status: "active"})
	}
	publish := func(d c.Definition) c.PrepareRequest {
		t.Helper()
		spec := reserve(d)
		req := c.PrepareRequest{Definition: d, OperationID: c.NewID(), Digest: digest(d)}
		preview := post("preview", c.PrepareRequest{Definition: d}, 200, "preview")
		if len(preview.Statements) == 0 || !slices.Equal(preview.Statements, spec.statements()) || tableOID(spec.name) != 0 {
			t.Fatal("initial preview must return the managed DDL without creating the table")
		}
		checkGate(req, "")
		bad := req
		bad.Digest = digest(c.NewID())
		post("prepare", bad, 422, "invalid_publication")
		checkGate(req, "")
		if tableOID(spec.name) != 0 {
			t.Fatal("invalid digest created a table")
		}

		prepared := post("prepare", req, 200, "prepared")
		if !slices.Equal(prepared.Statements, preview.Statements) {
			t.Fatal("initial prepare did not apply the previewed plan")
		}
		checkGate(req, "prepared")
		oid := tableOID(spec.name)
		if oid == 0 {
			t.Fatal("prepare did not create a public table")
		}
		if len(post("prepare", req, 200, "prepared").Statements) != 0 {
			t.Fatal("prepared replay returned new DDL")
		}
		bad = req
		bad.PreviousDigest = digest(c.NewID())
		post("prepare", bad, 409, "publication_conflict")
		conflict := req
		conflict.Definition.Name += "改名"
		conflict.Digest = digest(conflict.Definition)
		post("prepare", conflict, 409, "publication_conflict")
		checkGate(req, "prepared")

		activate := c.ActivateRequest{DefinitionID: d.ID, OperationID: req.OperationID, Digest: req.Digest}
		setCurrent(conflict.Definition)
		post("activate", activate, 409, "publication_conflict")
		checkGate(req, "prepared")
		setCurrent(d)
		wrong := activate
		wrong.OperationID = c.NewID()
		post("activate", wrong, 409, "publication_conflict")
		wrong = activate
		wrong.Digest = conflict.Digest
		post("activate", wrong, 409, "publication_conflict")
		checkGate(req, "prepared")
		post("activate", activate, 200, "ready")
		checkGate(req, "ready")
		if len(post("preview", c.PrepareRequest{Definition: d}, 200, "preview").Statements) != 0 {
			t.Fatal("current definition preview should not plan DDL")
		}
		post("preview", c.PrepareRequest{Definition: conflict.Definition}, 422, "unsupported_migration")
		newOperation := req
		newOperation.OperationID = c.NewID()
		post("prepare", newOperation, 409, "publication_conflict")
		post("activate", activate, 200, "ready")
		if len(post("prepare", req, 200, "ready").Statements) != 0 {
			t.Fatal("ready replay returned new DDL")
		}
		post("prepare", conflict, 409, "publication_conflict")
		checkGate(req, "ready")
		if tableOID(spec.name) != oid {
			t.Fatal("publication replay replaced the original table")
		}
		return req
	}

	category, group := c.NewID(), c.NewID()
	schema := func(name string) c.Definition {
		code := c.Property{ID: c.NewID(), Name: "编号", DataType: "string", Required: true}
		return c.Definition{ID: c.NewID(), TenantID: tenant, CategoryID: category, GroupID: group, Name: name, Kind: c.KindSchema,
			Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{code},
				Indexes: []c.Index{{ID: c.NewID(), Name: "唯一编号", Unique: true, FieldIDs: []string{code.ID}}}}}
	}
	source, target := schema("来源"), schema("目标")
	source.Schema.Properties = append(source.Schema.Properties,
		c.Property{ID: c.NewID(), Name: "标识", DataType: "uuid", Nullable: true},
		c.Property{ID: c.NewID(), Name: "备注", DataType: "text", Nullable: true},
		c.Property{ID: c.NewID(), Name: "数量", DataType: "int64", Nullable: true},
		c.Property{ID: c.NewID(), Name: "启用", DataType: "boolean", Nullable: true},
		c.Property{ID: c.NewID(), Name: "时间", DataType: "timestamp", Nullable: true},
		c.Property{ID: c.NewID(), Name: "金额", DataType: "decimal", Precision: 18, Scale: 2, Nullable: true})
	link := c.Definition{ID: c.NewID(), TenantID: tenant, CategoryID: category, GroupID: group, Kind: c.KindLink, Name: "关联",
		Link: &c.Link{SourceSchemaID: source.ID, TargetSchemaID: target.ID, ForwardName: "关联目标", ReverseName: "关联来源",
			Cardinality: "N:1", OnDelete: "restrict", StorageBinding: &c.LinkStorageBinding{Mode: "managed"},
			Properties: []c.LinkProperty{{ID: c.NewID(), Name: "说明", DataType: "string"}}}}
	sourceReq := publish(source)
	publish(target)
	if composition {
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			for _, table := range []string{"af_data_composition_owners", "af_data_composition_locks"} {
				if _, err := db.ExecContext(ctx, "DELETE FROM "+table+" WHERE tenant_id=$1", tenant); err != nil {
					t.Error("could not clean up composition registry")
				}
			}
		})
		makeLink := func(from, to string, required bool) c.Definition {
			d := link
			l := *link.Link
			l.Composition, l.RequiredOwner, l.Cardinality = true, required, "1:N"
			l.SourceSchemaID, l.TargetSchemaID = from, to
			d.ID, d.Link = c.NewID(), &l
			return d
		}
		exec := func(query string, args ...any) {
			t.Helper()
			if _, err := db.ExecContext(ctx, query, args...); err != nil {
				t.Fatal("could not prepare composition checks")
			}
		}
		reject := func(d c.Definition, code string, status int) {
			t.Helper()
			req := c.PrepareRequest{Definition: d, Digest: digest(d), OperationID: c.NewID()}
			post("preview", c.PrepareRequest{Definition: d}, status, code)
			post("prepare", req, status, code)
			checkGate(req, "")
			if tableOID(linkTableName(d.ID)) != 0 {
				t.Fatal("rejected composition left a table")
			}
		}
		optional := makeLink(source.ID, target.ID, false)
		required := makeLink(source.ID, target.ID, true)
		targetTable := pgManagedIdent(tableName(target.ID))
		insertPart := "INSERT INTO " + targetTable + " (tenant_id,id,etag," + pgManagedIdent(columnName(target.Schema.Properties[0].ID)) + ") VALUES ($1,$2,$3,$4)"
		part := c.NewID()
		exec(insertPart, tenant, part, c.NewID(), "P")
		reject(required, "composition_orphans", 422)
		publish(optional)
		exec("DELETE FROM "+targetTable+" WHERE tenant_id=$1 AND id=$2", tenant, part)
		register := "INSERT INTO af_data_composition_owners (tenant_id,part_schema,part_id,whole_schema,whole_id,link_id,edge_id) VALUES ($1,$2,$3,$4,$5,$6,$7)"
		clear := "DELETE FROM af_data_composition_owners WHERE tenant_id=$1"
		exec(register, tenant, target.ID, part, source.ID, c.NewID(), required.ID, c.NewID())
		reject(required, "composition_drift", 409)
		exec(clear, tenant)
		prepared := publish(required)
		cascade := makeLink(source.ID, target.ID, true)
		cascade.Link.CascadeDeleteParts = true
		publish(cascade)
		reject(makeLink(target.ID, source.ID, true), "composition_without_root", 422)
		// Activation retries must revalidate registrations, without replacing
		// the published table or changing the authoritative gate.
		exec(register, tenant, target.ID, part, source.ID, c.NewID(), required.ID, c.NewID())
		post("preview", c.PrepareRequest{Definition: required}, 409, "composition_drift")
		post("prepare", prepared, 409, "composition_drift")
		activate := c.ActivateRequest{DefinitionID: required.ID, OperationID: prepared.OperationID, Digest: prepared.Digest}
		post("activate", activate, 409, "composition_drift")
		checkGate(prepared, "ready")
		exec(clear, tenant)
		post("activate", activate, 200, "ready")
		return
	}
	linkReq := publish(link)
	// An active Metadata endpoint cannot bypass a gate for an older digest.
	stale := target
	stale.Name += "改名"
	setCurrent(stale)
	post("prepare", linkReq, 409, "mapping_unavailable")
	checkGate(linkReq, "ready")
	setCurrent(target)
	t.Run("constraints", func(t *testing.T) {
		checkPGPublicationConstraints(t, db, source, target, link)
	})

	for _, original := range []c.PrepareRequest{sourceReq, linkReq} {
		next := original.Definition
		if next.Schema != nil {
			s := *next.Schema
			s.Properties = append(slices.Clone(s.Properties), c.Property{ID: c.NewID(), Name: "新增", DataType: "string", Nullable: true})
			next.Schema = &s
		} else {
			l := *next.Link
			l.Cardinality = "N:M"
			next.Link = &l
		}
		change := c.PrepareRequest{OperationID: c.NewID(), Definition: next, Digest: digest(next), PreviousDigest: original.Digest}
		post("preview", change, 422, "unsupported_migration")
		post("prepare", change, 422, "unsupported_migration")
		checkGate(original, "ready")
	}

	// Even a table matching the exact plan must not be adopted without a gate.
	for _, d := range []c.Definition{schema("未纳管"), link} {
		d.ID = c.NewID()
		spec := reserve(d)
		for _, stmt := range spec.statements() {
			if _, err := db.ExecContext(ctx, stmt); err != nil {
				t.Fatal("could not create unmanaged table")
			}
		}
		oid := tableOID(spec.name)
		req := c.PrepareRequest{Definition: d, OperationID: c.NewID(), Digest: digest(d)}
		post("preview", c.PrepareRequest{Definition: d}, 409, "unmanaged_table")
		checkGate(req, "")
		post("prepare", req, 409, "unmanaged_table")
		checkGate(req, "")
		if oid == 0 || tableOID(spec.name) != oid {
			t.Fatal("unmanaged table was removed or replaced")
		}
	}

	// Check the Link before changing either endpoint, isolating the missing FK.
	for _, original := range []c.PrepareRequest{linkReq, sourceReq} {
		spec, err := postgresManagedTable(original.Definition)
		if err != nil {
			t.Fatal("could not describe published table")
		}
		probe := c.PrepareRequest{Definition: original.Definition, PreviousDigest: original.Digest}
		post("preview", probe, 200, "preview")
		alter := " ADD COLUMN unexpected_column bigint"
		if original.Definition.Kind == c.KindLink {
			if len(spec.foreignKeys) != 2 {
				t.Fatal("managed Link must have two endpoint foreign keys")
			}
			alter = " DROP CONSTRAINT " + pgManagedIdent(spec.foreignKeys[0].name)
		}
		if _, err := db.ExecContext(ctx, "ALTER TABLE public."+pgManagedIdent(spec.name)+alter); err != nil {
			t.Fatal("could not introduce physical drift")
		}
		post("preview", probe, 422, "physical_schema_changed")
		post("prepare", original, 422, "physical_schema_changed")
		post("activate", c.ActivateRequest{DefinitionID: original.Definition.ID, OperationID: original.OperationID, Digest: original.Digest}, 422, "physical_schema_changed")
		checkGate(original, "ready")
	}
}

func checkPGPublicationConstraints(t *testing.T, db *sql.DB, source, target, link c.Definition) {
	t.Helper()
	ctx := t.Context()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal("could not begin constraint checks")
	}
	defer tx.Rollback()
	exec := func(stmt string, args ...any) {
		t.Helper()
		if _, err := tx.ExecContext(ctx, stmt, args...); err != nil {
			t.Fatal("valid constraint fixture statement failed")
		}
	}
	reject := func(state, stmt string, args ...any) {
		t.Helper()
		exec("SAVEPOINT constraint_probe")
		if _, err := tx.ExecContext(ctx, stmt, args...); postgresErrorCode(err) != state {
			t.Fatalf("expected constraint violation with SQLSTATE %s", state)
		}
		exec("ROLLBACK TO SAVEPOINT constraint_probe")
		exec("RELEASE SAVEPOINT constraint_probe")
	}
	insert := func(d c.Definition) string {
		return "INSERT INTO public." + pgManagedIdent(tableName(d.ID)) + " (tenant_id,id,etag," +
			pgManagedIdent(columnName(d.Schema.Properties[0].ID)) + ") VALUES ($1,$2,$3,$4)"
	}
	edge := "INSERT INTO public." + pgManagedIdent(linkTableName(link.ID)) + " (tenant_id,id,etag,source_id,target_id) VALUES ($1,$2,$3,$4,$5)"
	tenant, other := source.TenantID, c.NewID()
	from, to, second := c.NewID(), c.NewID(), c.NewID()
	foreignSource, foreignTarget := c.NewID(), c.NewID()
	exec(insert(source), tenant, from, c.NewID(), "A")
	exec(insert(source), tenant, second, c.NewID(), "a")
	reject("23505", insert(source), tenant, c.NewID(), c.NewID(), "A")
	exec(insert(source), other, foreignSource, c.NewID(), "A")
	exec(insert(target), tenant, to, c.NewID(), "B")
	exec(insert(target), other, foreignTarget, c.NewID(), "B")
	reject("23503", edge, tenant, c.NewID(), c.NewID(), foreignSource, to)
	reject("23503", edge, tenant, c.NewID(), c.NewID(), from, foreignTarget)
	exec(edge, tenant, c.NewID(), c.NewID(), from, to)
	exec(edge, tenant, c.NewID(), c.NewID(), second, to)
	another := c.NewID()
	exec(insert(target), tenant, another, c.NewID(), "C")
	reject("23505", edge, tenant, c.NewID(), c.NewID(), from, another)
	reject("23503", "DELETE FROM public."+pgManagedIdent(tableName(target.ID))+" WHERE tenant_id=$1 AND id=$2", tenant, to)
}
