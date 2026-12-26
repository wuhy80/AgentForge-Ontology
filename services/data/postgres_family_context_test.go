package data

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http/httptest"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func pgContextStep(t *testing.T, f *subtypeFixture, m c.SchemaFamilyMigration, step, want string) c.SchemaFamilyMigrationResult {
	t.Helper()
	w := familyTestCall(t, f, "/internal/schema-families/"+step, m)
	familyTestExpect(t, w, 200)
	got := mutationDecode[c.SchemaFamilyMigrationResult](t, w)
	if got.OperationID != m.OperationID || got.Status != want || len(got.Members) != len(m.Members) {
		t.Fatalf("%s: expected the complete family in %s, got %s with %d members", step, want, got.Status, len(got.Members))
	}
	expected := make(map[string]string, len(m.Members))
	for _, member := range m.Members {
		expected[member.Definition.ID] = member.Digest
	}
	for _, member := range got.Members {
		if member.Status != want || member.ETag == "" || member.ETag != expected[member.DefinitionID] {
			t.Fatalf("%s: unexpected member receipt for %s (%s)", step, member.DefinitionID, member.Status)
		}
		delete(expected, member.DefinitionID)
	}
	if step == "preview" {
		familyTestStatus(t, f, m, "ready")
	} else {
		familyTestStatus(t, f, m, want)
	}
	return got
}

// Include empty abstract tables. A reparent can change declaration order
// without moving physical columns, so compare the actual catalogs across calls.
func pgContextState(t *testing.T, f *subtypeFixture, m c.SchemaFamilyMigration, target bool) map[string]string {
	t.Helper()
	state := make(map[string]string, len(m.Members))
	for _, member := range m.Members {
		id, want := member.Definition.ID, member.Previous.ETag
		if target {
			want = member.Digest
		}
		table := "public." + pgManagedIdent(tableName(id))
		var body []byte
		var stored c.Definition
		var physical string
		err := f.engine.DB().QueryRowContext(t.Context(), `SELECT definition, jsonb_build_array(
			(SELECT jsonb_agg(to_jsonb(r) ORDER BY id) FROM `+table+` r WHERE tenant_id=$1),
			(SELECT jsonb_agg(jsonb_build_array(attname,atttypid,atttypmod,attnotnull) ORDER BY attnum)
			 FROM pg_catalog.pg_attribute WHERE attrelid=to_regclass($4) AND attnum>0 AND NOT attisdropped),
			(SELECT jsonb_agg(pg_get_indexdef(indexrelid) ORDER BY indexrelid)
			 FROM pg_catalog.pg_index WHERE indrelid=to_regclass($4)))::text
			FROM public.af_data_gates WHERE tenant_id=$1 AND definition_id=$2 AND digest=$3`,
			f.p.TenantID, id, want, table).Scan(&body, &physical)
		if err != nil || json.Unmarshal(body, &stored) != nil || digest(stored) != want {
			t.Fatalf("wrong stored definition or missing table for %s: %v", id, err)
		}
		state[id] = physical
	}
	return state
}

func pgContextUnchanged(t *testing.T, f *subtypeFixture, m c.SchemaFamilyMigration, before map[string]string) {
	t.Helper()
	familyTestStatus(t, f, m, "ready")
	if !maps.Equal(before, pgContextState(t, f, m, false)) {
		t.Fatal("preview or failed preparation changed the catalog, values or ETags")
	}
	check := managedMutationTest{t: t, db: f.engine.DB(), postgres: true}
	if check.count("SELECT COUNT(*) FROM af_data_schema_families WHERE tenant_id=? AND operation_id=?", f.p.TenantID, m.OperationID) != 0 ||
		check.count("SELECT COUNT(*) FROM af_data_schema_family_members WHERE tenant_id=?", f.p.TenantID) != 0 {
		t.Fatal("uncommitted family left a receipt or reservation")
	}
	for _, member := range m.Members {
		if check.count("SELECT COUNT(*) FROM af_data_schema_migrations WHERE tenant_id=? AND operation_id=?", f.p.TenantID, member.OperationID) != 0 {
			t.Fatal("uncommitted family left a member receipt")
		}
	}
}

func pgContextRejected(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	familyTestExpect(t, w, 422)
	if code := mutationDecode[c.Error](t, w).Code; code != "schema_family_rejected" {
		t.Fatalf("expected deterministic family rejection, got %q", code)
	}
}

func pgContextActivate(t *testing.T, f *subtypeFixture, m c.SchemaFamilyMigration, prepared map[string]string) {
	t.Helper()
	replay := func(status string) {
		t.Helper()
		for _, entry := range pgContextStep(t, f, m, "prepare", status).Members {
			if len(entry.Statements) != 0 {
				t.Fatalf("prepare replay in %s repeated a migration", status)
			}
		}
		if !maps.Equal(prepared, pgContextState(t, f, m, true)) {
			t.Fatalf("prepare replay in %s changed the catalog, values or ETags", status)
		}
	}
	replay("prepared")
	familyTestSetCurrent(f, m)
	pgContextStep(t, f, m, "activate", "ready")
	replay("ready")
	pgContextStep(t, f, m, "activate", "ready")
	check := managedMutationTest{t: t, db: f.engine.DB(), postgres: true}
	if check.count("SELECT COUNT(*) FROM af_data_schema_family_members WHERE tenant_id=?", f.p.TenantID) != 0 ||
		!maps.Equal(prepared, pgContextState(t, f, m, true)) {
		t.Fatal("activation or replay retained reservations or changed prepared data")
	}
}

func pgContextNewParent(t *testing.T, f *subtypeFixture) c.CurrentDefinition {
	t.Helper()
	field := c.Property{ID: c.NewID(), Name: "新父默认说明", DataType: "string", Required: true, Default: raw("新分支默认")}
	return f.publishSubtype(t, c.Definition{
		ID: c.NewID(), TenantID: f.p.TenantID, Kind: c.KindSchema, Name: "新父分支",
		CategoryID: f.root.Definition.CategoryID, GroupID: f.root.Definition.GroupID,
		Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{field},
			Indexes: []c.Index{{ID: c.NewID(), Name: "新分支唯一", FieldIDs: []string{field.ID}, Unique: true}}},
	})
}

func TestPostgreSQLSchemaFamilyReparentValuesAndAncestorReservations(t *testing.T) {
	f := newPGFamilyFixture(t)
	installReparentDirectory(t, f)
	oldField, oldIndex, gone := c.NewID(), c.NewID(), c.NewID()
	old := f.publishSubtype(t, c.Definition{
		ID: c.NewID(), TenantID: f.p.TenantID, Kind: c.KindSchema, Name: "旧父分支",
		CategoryID: f.root.Definition.CategoryID, GroupID: f.root.Definition.GroupID,
		Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{
			{ID: oldField, Name: "旧分支说明", DataType: "string", Nullable: true},
			{ID: gone, Name: "已退役旧分支列", DataType: "string", Nullable: true, Deprecated: true},
		}, Indexes: []c.Index{{ID: oldIndex, Name: "旧分支索引", FieldIDs: []string{oldField}}}},
	})
	// Remove the retired field while the original parent is still a singleton.
	drop := familyChangeManifest(t, &subtypeFixture{root: old}, c.SchemaFamilyRemovalV1, func(d *c.Definition) { familyRemoveField(d, gone) })
	familyCompleteChange(t, f, drop)
	old = f.defs[old.Definition.ID]
	familyCompleteChange(t, f, reparentManifest(t, f, &old))
	parent := pgContextNewParent(t, f)
	newField := parent.Definition.Schema.Properties[0].ID

	// The same default is legal once in each concrete table.
	var ops []c.TransactionOperation
	for i, child := range f.children {
		op := transactionCreate(child.Definition.ID, fmt.Sprintf("row-%d", i), fmt.Sprintf("编号%d", i))
		op.Values[oldField], op.Values[testFieldPrice] = raw(fmt.Sprintf("旧值🙂%d", i)), raw("9007199254740993.001")
		ops = append(ops, op)
	}
	seed := f.transaction(c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: ops}, false, 200)
	if !seed.Committed || len(seed.Results) != len(ops) {
		t.Fatalf("could not seed concrete descendants: %v", seed.Error)
	}
	branch := c.QuerySpec{From: c.Source{SchemaID: old.Definition.ID}, IncludeSubtypes: true, Select: []string{oldField}, Page: c.Page{Limit: 1}}
	first := f.query(t, branch, 200)
	if !first.HasMore || first.NextCursor == "" {
		t.Fatal("missing old branch continuation")
	}
	m := reparentManifest(t, f, &parent)
	before := pgContextState(t, f, m, false)
	pgContextStep(t, f, m, "preview", "preview")
	pgContextUnchanged(t, f, m, before)

	// Fail the last member's prepared gate. PostgreSQL must roll back even
	// completed DDL, backfills and both ancestor reservations in this attempt.
	last := m.Members[len(m.Members)-1].OperationID
	constraint := pgManagedIdent("test_reparent_" + last)
	db := f.engine.DB()
	if _, err := db.ExecContext(t.Context(), "ALTER TABLE public.af_data_gates ADD CONSTRAINT "+constraint+
		" CHECK (operation_id <> '"+last+"' OR status <> 'prepared') NOT VALID"); err != nil {
		t.Fatal(err)
	}
	remove := "ALTER TABLE public.af_data_gates DROP CONSTRAINT IF EXISTS " + constraint
	t.Cleanup(func() {
		if _, err := db.Exec(remove); err != nil {
			t.Error(err)
		}
	})
	w := familyTestCall(t, f, "/internal/schema-families/prepare", m)
	if _, err := db.ExecContext(t.Context(), remove); err != nil {
		t.Fatal(err)
	}
	if w.Code < 500 || w.Code >= 600 || mutationDecode[c.Error](t, w).Code == "schema_family_rejected" {
		t.Fatalf("gate write failure was not reported as a storage failure: HTTP %d", w.Code)
	}
	pgContextUnchanged(t, f, m, before)

	pgContextStep(t, f, m, "prepare", "prepared")
	prepared := pgContextState(t, f, m, true)
	// Hold just the grandchild on its original Metadata definition.
	grandchild := f.children[2]
	familyTestSetCurrent(f, m)
	f.defs[grandchild.Definition.ID] = grandchild
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/activate", m), 409)
	familyTestStatus(t, f, m, "prepared")
	familyTestSetCurrent(f, m)
	for _, ancestor := range []c.CurrentDefinition{old, parent} {
		var reserved string
		err := db.QueryRowContext(t.Context(), `SELECT r.family_operation_id FROM public.af_data_gates g
			JOIN public.af_data_schema_family_members r USING (tenant_id,definition_id)
			WHERE g.tenant_id=$1 AND g.definition_id=$2 AND g.status='ready' AND g.digest=$3`,
			f.p.TenantID, ancestor.Definition.ID, ancestor.ETag).Scan(&reserved)
		if err != nil || reserved != m.OperationID {
			t.Fatalf("ancestor %s was unavailable or unreserved: %v", ancestor.Definition.ID, err)
		}
		f.query(t, c.QuerySpec{From: c.Source{SchemaID: ancestor.Definition.ID}, Select: []string{ancestor.Definition.Schema.Properties[0].ID}, Page: c.Page{Limit: 1}}, 200)
		next := cloneMigrationDefinition(ancestor.Definition)
		next.Name += "并发修改"
		req := c.PrepareRequest{OperationID: c.NewID(), PreviousDigest: ancestor.ETag, Definition: next, Digest: digest(next)}
		blocked := familyTestCall(t, f, "/internal/publications/prepare", req)
		familyTestExpect(t, blocked, 409)
		if mutationDecode[c.Error](t, blocked).Code != "schema_family_reserved" {
			t.Fatal("another structural publication bypassed the ancestor reservation")
		}
		// All members are current, but activation also pins both ancestor digests.
		f.defs[next.ID] = c.CurrentDefinition{Definition: next, ETag: req.Digest, Status: "active"}
		familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/activate", m), 409)
		familyTestStatus(t, f, m, "prepared")
		f.defs[next.ID] = ancestor
	}
	pgContextActivate(t, f, m, prepared)
	if len(f.query(t, branch, 200).Data) != 0 {
		t.Fatal("old parent still exposes moved descendants")
	}
	branch.Page.Cursor = first.NextCursor
	f.query(t, branch, 422)
	branch = c.QuerySpec{From: c.Source{SchemaID: parent.Definition.ID}, IncludeSubtypes: true, Select: []string{newField}, Page: c.Page{Limit: 10}}
	if len(f.query(t, branch, 200).Data) != len(ops) {
		t.Fatal("new parent did not discover all moved descendants")
	}
	for _, member := range m.Members {
		for kind, id := range map[string]string{"field": oldField, "index": oldIndex, "droppedField": gone} {
			mark, ok := c.RetainedDeclarationOrigin(member.Definition.Schema, kind, id)
			if !ok || mark.DeclaredBy != old.Definition.ID || mark.RetainedBy != m.RootID {
				t.Fatalf("lost original %s provenance for %s", kind, member.Definition.ID)
			}
		}
	}
	for i, op := range ops {
		page := f.query(t, c.QuerySpec{From: c.Source{SchemaID: op.SchemaID}, Select: []string{oldField, testFieldPrice, newField}, Page: c.Page{Limit: 2}}, 200)
		if len(page.Data) != 1 {
			t.Fatalf("expected one moved instance for %s", op.SchemaID)
		}
		row, previous := page.Data[0], seed.Results[i]
		if row.ID != previous.ID || row.ETag == "" || row.ETag == previous.ETag ||
			string(row.Values[oldField]) != string(op.Values[oldField]) || string(row.Values[testFieldPrice]) != string(op.Values[testFieldPrice]) ||
			string(row.Values[newField]) != `"新分支默认"` {
			t.Fatal("reparent lost retained values, missed the default or failed to refresh the ETag")
		}
	}
	detach := reparentManifest(t, f, nil)
	for _, entry := range pgContextStep(t, f, detach, "preview", "preview").Members {
		if len(entry.Statements) != 0 {
			t.Fatal("detaching retained declarations planned physical changes")
		}
	}
	familyCompleteChange(t, f, detach)
	if !maps.Equal(prepared, pgContextState(t, f, detach, true)) {
		t.Fatal("detaching the new parent changed indexes, values or ETags")
	}
}

func TestPostgreSQLSchemaFamilyReparentNewParentUniqueConflict(t *testing.T) {
	f := newPGFamilyFixture(t)
	installReparentDirectory(t, f)
	parent := pgContextNewParent(t, f)
	id := f.children[2].Definition.ID
	seed := f.transaction(c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: []c.TransactionOperation{
		transactionCreate(id, "one", "A"), transactionCreate(id, "two", "B"),
	}}, false, 200)
	if !seed.Committed {
		t.Fatal(seed.Error)
	}
	m := reparentManifest(t, f, &parent)
	before := pgContextState(t, f, m, false)
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/preview", m), 422)
	pgContextRejected(t, familyTestCall(t, f, "/internal/schema-families/prepare", m))
	pgContextUnchanged(t, f, m, before)
}

func TestPostgreSQLSchemaFamilyAbstractRoundTripAndPendingImports(t *testing.T) {
	f := newPGFamilyFixture(t)
	var ops []c.TransactionOperation
	for i, child := range f.children {
		ops = append(ops, transactionCreate(child.Definition.ID, fmt.Sprintf("child-%d", i), fmt.Sprintf("编号%d", i)))
	}
	seed := f.transaction(c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: ops}, false, 200)
	if !seed.Committed || len(seed.Results) != len(ops) {
		t.Fatalf("could not create descendants: %v", seed.Error)
	}
	concrete := familyChangeManifest(t, f, c.SchemaFamilyAbstractV1, func(d *c.Definition) { d.Schema.Abstract = false })
	before := pgContextState(t, f, concrete, false)
	preview := func(m c.SchemaFamilyMigration) {
		t.Helper()
		for _, entry := range pgContextStep(t, f, m, "preview", "preview").Members {
			if len(entry.Statements) != 0 {
				t.Fatal("changing abstract eligibility planned physical writes")
			}
		}
		pgContextUnchanged(t, f, m, before)
	}
	convert := func(m c.SchemaFamilyMigration) {
		t.Helper()
		pgContextStep(t, f, m, "prepare", "prepared")
		familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/activate", m), 409)
		familyTestStatus(t, f, m, "prepared")
		pgContextActivate(t, f, m, before)
	}
	preview(concrete)
	convert(concrete)
	abstract := familyChangeManifest(t, f, c.SchemaFamilyAbstractV1, func(d *c.Definition) { d.Schema.Abstract = true })
	preview(abstract)

	// A direct import registered after preview must block the original plan.
	ctx, db := t.Context(), f.engine.DB()
	tenant, owner, job := f.p.TenantID, f.p.Subject, c.NewID()
	const matchJob = " WHERE tenant_id=$1 AND subject_id=$2 AND id=$3"
	exec := func(stmt string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, stmt, args...); err != nil {
			t.Fatal(err)
		}
	}
	blocked := func() {
		t.Helper()
		pgContextRejected(t, familyTestCall(t, f, "/internal/schema-families/prepare", abstract))
		familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/preview", abstract), 422)
		pgContextUnchanged(t, f, abstract, before)
	}
	exec(`INSERT INTO af_data_csv_imports (tenant_id,subject_id,id,schema_id,schema_etag,request_hash,fingerprint,total_chunks,expires_at)
		VALUES ($1,$2,$3,$4,$5,'','',1,now()+interval '1 hour')`, tenant, owner, job, abstract.RootID, f.root.ETag)
	blocked()

	// A pending source commit still blocks after expiry, even if only a later
	// chunk mentions the root. Resolving it should unblock the same manifest.
	other := c.NewID()
	plan := csvTargetPlan{Chunks: []csvChunkTarget{
		{SchemaID: other, ETag: digest(other), Mapped: &mappedCSVTarget{SourceID: c.NewID(), Identity: digest(job)}},
		{SchemaID: abstract.RootID, ETag: f.root.ETag},
	}}
	exec(`UPDATE af_data_csv_imports SET schema_id=$4,schema_etag=$5,total_chunks=2,
		expires_at=now()-interval '1 hour',mapped_target=$6,mapped_pending=$7`+matchJob,
		tenant, owner, job, other, plan.Chunks[0].ETag, string(mustMutationJSON(t, plan)), digest(job))
	blocked()
	exec("UPDATE af_data_csv_imports SET mapped_pending=''"+matchJob, tenant, owner, job)
	preview(abstract)

	// Like pending imports, unfinished computations outlive their deadline.
	run := c.NewID()
	exec(`INSERT INTO af_data_outbox (id,tenant_id,schema_id,entity_id,event_type,payload)
		VALUES ($1,$2,$3,$4,'record.lifecycle.transitioned','{}')`, run, tenant, abstract.RootID, c.NewID())
	exec(`INSERT INTO af_data_lifecycle_computations (id,fingerprint,expires_at,status)
		VALUES ($1,'',now()-interval '1 hour','pending')`, run)
	blocked()
	exec("UPDATE af_data_lifecycle_computations SET status='failed' WHERE id=$1", run)
	convert(abstract)
	w := f.transaction(c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: []c.TransactionOperation{
		transactionCreate(abstract.RootID, "root", "禁止直接实例"),
	}}, false, 200)
	if w.Committed || w.Error == nil || w.Error.Code != "abstract_schema" {
		t.Fatal("the reactivated abstract root admitted a direct write")
	}
	for _, previous := range seed.Results {
		page := f.query(t, c.QuerySpec{From: c.Source{SchemaID: previous.SchemaID}, Select: []string{testFieldCode}, Page: c.Page{Limit: 2}}, 200)
		if len(page.Data) != 1 || page.Data[0].ID != previous.ID || page.Data[0].ETag != previous.ETag {
			t.Fatal("abstract conversion hid or rewrote a concrete descendant")
		}
	}
}

func TestPostgreSQLSchemaFamilyAbstractDrainsWriterAndRechecksInstances(t *testing.T) {
	f := newPGFamilyFixture(t, func(d *c.Definition) { d.Schema.Abstract = false })
	m := familyChangeManifest(t, f, c.SchemaFamilyAbstractV1, func(d *c.Definition) { d.Schema.Abstract = true })
	pgContextStep(t, f, m, "preview", "preview")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	tx, err := f.engine.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := f.core.gate(ctx, tx, f.p, f.root); err != nil {
		t.Fatal(err)
	}
	id, tag := c.NewID(), c.NewID()
	table := "public." + pgManagedIdent(tableName(m.RootID))
	if _, err := tx.ExecContext(ctx, "INSERT INTO "+table+" (tenant_id,id,etag,"+pgManagedIdent(columnName(testFieldCode))+","+
		pgManagedIdent(columnName(testFieldDept))+") VALUES ($1,$2,$3,'在途新记录','部门')", f.p.TenantID, id, tag); err != nil {
		t.Fatal(err)
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- familyTestCall(t, f, "/internal/schema-families/prepare", m) }()
	// Wait for actual contention on this writer, independent of request timing.
	const waiting = `SELECT EXISTS (
		SELECT FROM pg_catalog.pg_locks held JOIN pg_catalog.pg_locks waiter USING (transactionid)
		WHERE held.pid=pg_backend_pid() AND held.granted AND NOT waiter.granted)`
	for {
		var blocked bool
		if err := tx.QueryRowContext(ctx, waiting).Scan(&blocked); err != nil {
			t.Fatalf("wait for family gate contention: %v", err)
		}
		if blocked {
			break
		}
		select {
		case w := <-done:
			t.Fatalf("abstract preparation bypassed an admitted writer: HTTP %d", w.Code)
		case <-time.After(10 * time.Millisecond):
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	select {
	case w := <-done:
		pgContextRejected(t, w)
	case <-ctx.Done():
		t.Fatal("abstract preparation did not resume after the writer committed")
	}
	before := pgContextState(t, f, m, false)
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/preview", m), 422)
	pgContextRejected(t, familyTestCall(t, f, "/internal/schema-families/prepare", m))
	pgContextUnchanged(t, f, m, before)
	page := f.query(t, c.QuerySpec{From: c.Source{SchemaID: m.RootID}, Select: []string{testFieldCode}, Page: c.Page{Limit: 2}}, 200)
	if len(page.Data) != 1 || page.Data[0].ID != id || page.Data[0].ETag != tag || string(page.Data[0].Values[testFieldCode]) != `"在途新记录"` {
		t.Fatal("rejected conversion removed, moved or modified the direct instance")
	}
}
