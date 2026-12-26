package data

import (
	"database/sql"
	"encoding/json"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

type pgFamilyDataRow struct {
	Tag, Version string
	Values       map[string]json.RawMessage
}

type pgFamilyDataState struct {
	rows            map[string]pgFamilyDataRow
	indexes         map[string]string
	history, events int
}

// xmin detects even a value-preserving UPDATE. Index OIDs detect a repeated
// DROP/CREATE that would leave the same names and column bindings.
func readPGFamilyData(t *testing.T, f *subtypeFixture) pgFamilyDataState {
	t.Helper()
	db, ctx := f.engine.DB(), t.Context()
	state := pgFamilyDataState{rows: map[string]pgFamilyDataRow{}, indexes: map[string]string{}}
	for _, cur := range append([]c.CurrentDefinition{f.root}, f.children...) {
		id := cur.Definition.ID
		table := "public." + pgManagedIdent(tableName(id))
		var body []byte
		var indexes string
		err := db.QueryRowContext(ctx, `SELECT
			COALESCE(jsonb_object_agg(r.id, jsonb_build_object(
				'tag',r.etag,'version',r.xmin::text,'values',to_jsonb(r)-'etag')), '{}'::jsonb)::text,
			(SELECT string_agg(indexrelid::text,',' ORDER BY indexrelid)
			 FROM pg_catalog.pg_index WHERE indrelid=to_regclass($2))
			FROM `+table+` r WHERE r.tenant_id=$1`, f.p.TenantID, table).Scan(&body, &indexes)
		if err != nil {
			t.Fatalf("read %s rows and indexes: %v", cur.Definition.Name, err)
		}
		state.indexes[id] = indexes
		var rows map[string]pgFamilyDataRow
		if err := json.Unmarshal(body, &rows); err != nil {
			t.Fatal(err)
		}
		for key, row := range rows {
			state.rows[id+":"+key] = row
		}
	}
	if err := db.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM af_data_record_history WHERE tenant_id=$1),
		(SELECT count(*) FROM af_data_outbox WHERE tenant_id=$1)`, f.p.TenantID).Scan(&state.history, &state.events); err != nil {
		t.Fatal(err)
	}
	return state
}

func checkPGFamilyDataCatalog(t *testing.T, f *subtypeFixture, m c.SchemaFamilyMigration, original bool) {
	t.Helper()
	for _, member := range m.Members {
		d, etag := member.Definition, member.Digest
		if original {
			d, etag = member.Previous.Definition, member.Previous.ETag
		}
		spec := checkPGManagedDDL(t, d)
		if err := f.engine.WithTx(t.Context(), func(tx *sql.Tx) error {
			return verifyPostgresManagedTable(t.Context(), tx, spec)
		}); err != nil {
			t.Fatalf("%s catalog differs from its definition: %v", d.Name, err)
		}
		var body []byte
		var stored c.Definition
		err := f.engine.DB().QueryRowContext(t.Context(), `SELECT definition FROM af_data_gates
			WHERE tenant_id=$1 AND definition_id=$2 AND digest=$3 AND storage_signature=$4`,
			f.p.TenantID, d.ID, etag, storageSignature(d)).Scan(&body)
		if err != nil || json.Unmarshal(body, &stored) != nil || digest(stored) != etag {
			t.Fatalf("%s gate lost the expected definition: %v", d.Name, err)
		}
	}
}

func checkPGFamilyDataUnchanged(t *testing.T, f *subtypeFixture, m c.SchemaFamilyMigration, before pgFamilyDataState) {
	t.Helper()
	familyTestStatus(t, f, m, "ready")
	var pending bool
	err := f.engine.DB().QueryRowContext(t.Context(), `SELECT
		EXISTS (SELECT FROM af_data_schema_families WHERE tenant_id=$1 AND operation_id=$2) OR
		EXISTS (SELECT FROM af_data_schema_family_members WHERE tenant_id=$1) OR
		EXISTS (SELECT FROM af_data_schema_migrations WHERE tenant_id=$1 AND operation_id=ANY($3::text[])) OR
		EXISTS (SELECT FROM af_data_gates WHERE tenant_id=$1 AND operation_id=ANY($3::text[]))`,
		f.p.TenantID, m.OperationID, familyMemberOperations(m)).Scan(&pending)
	if err != nil || pending {
		t.Fatalf("unexpected family receipt, reservation or member operation: %v", err)
	}
	checkPGFamilyDataCatalog(t, f, m, true)
	if !reflect.DeepEqual(before, readPGFamilyData(t, f)) {
		t.Fatal("preview or failed prepare changed rows, indexes, history or events")
	}
}

func rejectPGFamilyData(t *testing.T, f *subtypeFixture, m c.SchemaFamilyMigration) {
	t.Helper()
	before := readPGFamilyData(t, f)
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/preview", m), 422)
	w := familyTestCall(t, f, "/internal/schema-families/prepare", m)
	familyTestExpect(t, w, 422)
	if code := mutationDecode[c.Error](t, w).Code; code != "schema_family_rejected" {
		t.Fatalf("expected explicit family preflight rejection, got %q", code)
	}
	checkPGFamilyDataUnchanged(t, f, m, before)
}

func pgFamilyDataExec(t *testing.T, f *subtypeFixture, stmt string, args ...any) {
	t.Helper()
	if _, err := f.engine.DB().ExecContext(t.Context(), stmt, args...); err != nil {
		t.Fatal(err)
	}
}

// Defer the fault to COMMIT so all members have executed their plans. A
// trigger on a managed business table would fail catalog preflight instead.
func failPGFamilyDataCommit(t *testing.T, f *subtypeFixture, m c.SchemaFamilyMigration) {
	t.Helper()
	name := pgManagedIdent(physical("family_data_", m.OperationID))
	fn := "public." + name + "()"
	defer func() {
		for _, stmt := range []string{"DROP TRIGGER IF EXISTS " + name + " ON public.af_data_gates", "DROP FUNCTION IF EXISTS " + fn} {
			if _, err := f.engine.DB().Exec(stmt); err != nil {
				t.Error(err)
			}
		}
	}()
	pgFamilyDataExec(t, f, "CREATE FUNCTION "+fn+` RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'injected family prepare failure'; END; $$`)
	pgFamilyDataExec(t, f, "CREATE CONSTRAINT TRIGGER "+name+` AFTER UPDATE ON public.af_data_gates
		DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
		WHEN (NEW.operation_id='`+m.Members[0].OperationID+`' AND NEW.status='prepared')
		EXECUTE FUNCTION `+fn)
	w := familyTestCall(t, f, "/internal/schema-families/prepare", m)
	if w.Code/100 != 5 || mutationDecode[c.Error](t, w).Code == "schema_family_rejected" {
		t.Fatalf("commit failure must not be a preflight rejection: HTTP %d", w.Code)
	}
}

func pgFamilyDataResult(t *testing.T, f *subtypeFixture, m c.SchemaFamilyMigration, action, status string) c.SchemaFamilyMigrationResult {
	t.Helper()
	w := familyTestCall(t, f, "/internal/schema-families/"+action, m)
	familyTestExpect(t, w, 200)
	got := mutationDecode[c.SchemaFamilyMigrationResult](t, w)
	if got.OperationID != m.OperationID || got.Status != status || len(got.Members) != len(m.Members) {
		t.Fatalf("%s returned %s with %d members, want %s for the entire family", action, got.Status, len(got.Members), status)
	}
	for i, member := range m.Members {
		entry := got.Members[i]
		if entry.DefinitionID != member.Definition.ID || entry.Status != status || entry.PreviousETag != member.Previous.ETag || entry.ETag != member.Digest {
			t.Fatalf("%s returned wrong member or state for %s", action, member.Definition.Name)
		}
	}
	return got
}

func pgFamilyDataRefresh(table string) string {
	return "UPDATE " + table + ` SET "etag"=gen_random_uuid()::text WHERE "tenant_id"=$1`
}

func pgFamilyDataIndexSQL(t *testing.T, member c.SchemaFamilyMigrationMember, widen bool) []string {
	t.Helper()
	old, next := checkPGManagedDDL(t, member.Previous.Definition), checkPGManagedDDL(t, member.Definition)
	table := "public." + pgManagedIdent(next.name)
	sql := []string{"DROP INDEX public." + pgManagedIdent(old.indexes[1].name)}
	if widen {
		sql = append(sql, "ALTER TABLE "+table+" ALTER COLUMN "+pgManagedIdent(columnName(testFieldCode))+
			` TYPE text COLLATE "C", ALTER COLUMN `+pgManagedIdent(columnName(testFieldPrice))+" TYPE numeric(30,3)")
	}
	sql = append(sql, next.statements()[1])
	if widen {
		sql = append(sql, pgFamilyDataRefresh(table))
	}
	return sql
}

// Use the same manifest through rejection, rollback, prepare and both
// replays. Only widening and physical removal invalidate instance ETags.
func applyPGFamilyData(t *testing.T, f *subtypeFixture, m c.SchemaFamilyMigration, rotate bool, removed string, plan func(c.SchemaFamilyMigrationMember) []string) {
	t.Helper()
	before := readPGFamilyData(t, f)
	preview := pgFamilyDataResult(t, f, m, "preview", "preview")
	for i, member := range m.Members {
		if got, want := preview.Members[i].Statements, plan(member); !slices.Equal(got, want) {
			t.Fatalf("%s preview SQL %v, want %v", member.Definition.Name, got, want)
		}
	}
	checkPGFamilyDataUnchanged(t, f, m, before)
	failPGFamilyDataCommit(t, f, m)
	checkPGFamilyDataUnchanged(t, f, m, before)

	applied := pgFamilyDataResult(t, f, m, "prepare", "prepared")
	for i, entry := range applied.Members {
		if !slices.Equal(entry.Statements, preview.Members[i].Statements) {
			t.Fatalf("prepare changed the previewed SQL for %s", entry.Name)
		}
	}
	familyTestStatus(t, f, m, "prepared")
	checkPGFamilyDataCatalog(t, f, m, false)
	// Even metadata-only retirement and index-only changes must leave a
	// completed receipt for every member, including the empty abstract root.
	var completed int
	err := f.engine.DB().QueryRowContext(t.Context(), `SELECT count(*)
		FROM af_data_schema_families f
		JOIN af_data_schema_family_members r ON r.tenant_id=f.tenant_id AND r.family_operation_id=f.operation_id
		JOIN af_data_schema_migrations s ON s.tenant_id=r.tenant_id AND s.operation_id=r.member_operation_id
			AND s.definition_id=r.definition_id
		WHERE f.tenant_id=$1 AND f.operation_id=$2 AND f.status='prepared' AND s.status='prepared' AND s.backfilled`,
		f.p.TenantID, m.OperationID).Scan(&completed)
	if err != nil || completed != len(m.Members) {
		t.Fatalf("expected all member receipts to be complete, got %d: %v", completed, err)
	}
	prepared := readPGFamilyData(t, f)
	if len(before.rows) == 0 || len(prepared.rows) != len(before.rows) || before.history != prepared.history || before.events != prepared.events {
		t.Fatal("migration changed the record count, history or outbox")
	}
	for id, row := range before.rows {
		next, ok := prepared.rows[id]
		if removed != "" {
			delete(row.Values, columnName(removed))
		}
		if !ok || !reflect.DeepEqual(row.Values, next.Values) || !uuidPattern.MatchString(next.Tag) ||
			(row.Tag != next.Tag) != rotate || !rotate && row.Version != next.Version {
			t.Fatal("migration changed retained values or violated row ETag/UPDATE semantics")
		}
	}
	if m.ChangeKind == c.SchemaFamilyRetirementV1 && !reflect.DeepEqual(before.indexes, prepared.indexes) {
		t.Fatal("retirement rebuilt indexes")
	}
	pgFamilyDataResult(t, f, m, "prepare", "prepared")
	// Simulate a Metadata switch missing just the grandchild.
	stale := f.children[2]
	familyTestSetCurrent(f, m)
	f.children[2], f.defs[stale.Definition.ID] = stale, stale
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/activate", m), 409)
	familyTestStatus(t, f, m, "prepared")
	if !reflect.DeepEqual(prepared, readPGFamilyData(t, f)) {
		t.Fatal("prepared replay or premature activation repeated physical work")
	}
	familyTestSetCurrent(f, m)
	pgFamilyDataResult(t, f, m, "activate", "ready")
	familyTestStatus(t, f, m, "ready")
	pgFamilyDataResult(t, f, m, "prepare", "ready")
	pgFamilyDataResult(t, f, m, "activate", "ready")
	familyTestStatus(t, f, m, "ready")
	checkPGFamilyDataCatalog(t, f, m, false)
	if !reflect.DeepEqual(prepared, readPGFamilyData(t, f)) {
		t.Fatal("activation or ready replay repeated physical work")
	}
}

func seedPGFamilyData(t *testing.T, f *subtypeFixture, extra string) []c.Instance {
	t.Helper()
	var ops []c.TransactionOperation
	for i, child := range f.children {
		op := transactionCreate(child.Definition.ID, string(rune('a'+i)), "中文⚙️"+strconv.Itoa(i))
		op.Values[testFieldPrice] = raw(pgAlterationPrice)
		if extra != "" {
			op.Values[extra] = raw("保留至移除")
		}
		ops = append(ops, op)
	}
	result := f.transaction(c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: ops}, false, 200)
	if !result.Committed || len(result.Results) != len(ops) {
		t.Fatal("missing family seed results")
	}
	rows := make([]c.Instance, len(ops))
	for i, op := range ops {
		r := result.Results[i]
		rows[i] = c.Instance{SchemaID: op.SchemaID, ID: r.ID, ETag: r.ETag, Values: op.Values}
	}
	return rows
}

func checkPGFamilyDataQuery(t *testing.T, f *subtypeFixture, want []c.Instance) {
	t.Helper()
	q := c.QuerySpec{From: c.Source{SchemaID: f.root.Definition.ID}, IncludeSubtypes: true,
		Select: []string{testFieldCode, testFieldPrice, testFieldDept}, Page: c.Page{Limit: 10}}
	rows := f.query(t, q, 200)
	if len(rows.Data) != len(want) || rows.HasMore {
		t.Fatal("unexpected concrete record count after activation")
	}
	for _, old := range want {
		i := slices.IndexFunc(rows.Data, func(r c.Instance) bool { return r.SchemaID == old.SchemaID && r.ID == old.ID })
		if i < 0 || rows.Data[i].ETag == old.ETag || !reflect.DeepEqual(rows.Data[i].Values, old.Values) {
			t.Fatal("subtype query lost identity, UTF-8, exact decimal or ETag refresh")
		}
	}
}

func TestPostgreSQLSchemaFamilyAlterationAndIndexSwitch(t *testing.T) {
	f := newPGFamilyFixture(t, func(d *c.Definition) {
		d.Schema.Indexes = []c.Index{{ID: c.NewID(), Name: "编码索引", FieldIDs: []string{testFieldCode}}}
	})
	rows := seedPGFamilyData(t, f, "")
	m := familyAlterationManifest(t, f, func(d *c.Definition) {
		d.Schema.Properties[0].DataType = "text"
		widenFamilyPrice(d)
		d.Schema.Indexes[0].FieldIDs = []string{testFieldDept}
	})
	applyPGFamilyData(t, f, m, true, "", func(item c.SchemaFamilyMigrationMember) []string {
		return pgFamilyDataIndexSQL(t, item, true)
	})
	checkPGFamilyDataQuery(t, f, rows)

	old := rows[2]
	path := "/instances/" + old.ID
	patch := c.WriteRequest{Values: map[string]json.RawMessage{
		testFieldCode: raw(strings.Repeat("编", 256)), testFieldPrice: raw(strings.Repeat("9", 27) + ".007"),
	}}
	familyPublicRequest(t, f, "PATCH", old.SchemaID, path, patch, map[string]string{"If-Match": strconv.Quote(old.ETag)}, 412)
	cur := mutationDecode[c.Instance](t, familyPublicRequest(t, f, "GET", old.SchemaID, path, nil, nil, 200))
	w := familyPublicRequest(t, f, "PATCH", old.SchemaID, path, patch, map[string]string{"If-Match": strconv.Quote(cur.ETag)}, 200)
	updated := mutationDecode[c.Instance](t, w)
	if updated.ID != old.ID || updated.ETag == cur.ETag ||
		!reflect.DeepEqual(updated.Values[testFieldCode], patch.Values[testFieldCode]) ||
		!reflect.DeepEqual(updated.Values[testFieldPrice], patch.Values[testFieldPrice]) {
		t.Fatal("grandchild did not accept both widened values")
	}
}

func TestPostgreSQLSchemaFamilyLogicalTextWidening(t *testing.T) {
	f := newPGFamilyFixture(t, func(d *c.Definition) { d.Schema.Properties[0].DataType = "text" })
	rows := seedPGFamilyData(t, f, "")
	m := familyAlterationManifest(t, f, func(d *c.Definition) { d.Schema.Properties[0].DataType = "longtext" })
	// Both logical types map to PostgreSQL text. No ALTER is necessary.
	applyPGFamilyData(t, f, m, true, "", func(item c.SchemaFamilyMigrationMember) []string {
		return []string{pgFamilyDataRefresh("public." + pgManagedIdent(tableName(item.Definition.ID)))}
	})
	checkPGFamilyDataQuery(t, f, rows)
}

func TestPostgreSQLSchemaFamilyIndexOnlyGrandchildUniqueConflict(t *testing.T) {
	f := newPGFamilyFixture(t, func(d *c.Definition) {
		d.Schema.Indexes = []c.Index{{ID: c.NewID(), Name: "编码唯一", Unique: true, FieldIDs: []string{testFieldCode}}}
	})
	grandchild := f.children[2].Definition.ID
	ops := []c.TransactionOperation{transactionCreate(grandchild, "one", "A"), transactionCreate(grandchild, "two", "B")}
	if !f.transaction(c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: ops}, false, 200).Committed {
		t.Fatal("failed to seed duplicate grandchild departments")
	}
	m := familyAlterationManifest(t, f, func(d *c.Definition) {
		d.Schema.Indexes[0].FieldIDs = []string{testFieldDept}
	})
	rejectPGFamilyData(t, f, m)
	pgFamilyDataExec(t, f, "UPDATE public."+pgManagedIdent(tableName(grandchild))+" SET "+
		pgManagedIdent(columnName(testFieldDept))+"="+pgManagedIdent(columnName(testFieldCode))+" WHERE tenant_id=$1", f.p.TenantID)
	applyPGFamilyData(t, f, m, false, "", func(item c.SchemaFamilyMigrationMember) []string {
		return pgFamilyDataIndexSQL(t, item, false)
	})
	// A duplicate code is now allowed, but reusing the new key is not.
	familyPublicRequest(t, f, "POST", grandchild, "/instances", c.WriteRequest{IdempotencyKey: c.NewID(), Values: mutationValues("A")}, nil, 201)
	w := familyPublicRequest(t, f, "POST", grandchild, "/instances", c.WriteRequest{IdempotencyKey: c.NewID(), Values: mutationValues("C")}, nil, 409)
	if mutationDecode[c.Error](t, w).Code != "constraint_conflict" {
		t.Fatal("new unique department key did not reject a duplicate")
	}
}

func pgFamilyDataSave(t *testing.T, f *subtypeFixture, field string) string {
	t.Helper()
	id := c.NewID()
	input := c.SavedQueryInput{Name: id, Source: c.SavedQuerySource{Kind: "visual"},
		Query: c.QuerySpec{From: c.Source{SchemaID: f.children[2].Definition.ID}, Select: []string{field}}}
	pgFamilyDataExec(t, f, `INSERT INTO af_data_saved_queries
		(tenant_id,user_id,id,name,name_key,template_json,etag,created_at,updated_at)
		VALUES ($1,'hidden-owner',$2,$2,$3,$4,$5,NOW(),NOW())`,
		f.p.TenantID, id, []byte(nameKey(id)), string(mustMutationJSON(t, input)), digest(input))
	return id
}

func checkPGFamilyDataSavedReference(t *testing.T, f *subtypeFixture, m c.SchemaFamilyMigration, field string) {
	t.Helper()
	// A reference can be introduced by another owner after a clean preview.
	pgFamilyDataResult(t, f, m, "preview", "preview")
	id := pgFamilyDataSave(t, f, field)
	rejectPGFamilyData(t, f, m)
	pgFamilyDataExec(t, f, "DELETE FROM af_data_saved_queries WHERE tenant_id=$1 AND id=$2", f.p.TenantID, id)
}

func TestPostgreSQLSchemaFamilyAlterationDependenciesAndBudget(t *testing.T) {
	f := newPGFamilyFixture(t)
	m := familyAlterationManifest(t, f, widenFamilyPrice)
	checkPGFamilyDataSavedReference(t, f, m, testFieldPrice)

	// All four members scan the same private templates. Fifty fit the
	// shared budget of 200; one more must fail even without a direct use.
	const clear = "DELETE FROM af_data_saved_queries WHERE tenant_id=$1 AND user_id='hidden-owner'"
	var id string
	for range 50 {
		id = pgFamilyDataSave(t, f, testFieldCode)
	}
	pgFamilyDataResult(t, f, m, "preview", "preview")
	excess := pgFamilyDataSave(t, f, testFieldCode)
	rejectPGFamilyData(t, f, m)
	pgFamilyDataExec(t, f, "DELETE FROM af_data_saved_queries WHERE tenant_id=$1 AND id=$2", f.p.TenantID, excess)
	pgFamilyDataExec(t, f, "UPDATE af_data_saved_queries SET template_json='{}' WHERE tenant_id=$1 AND id=$2", f.p.TenantID, id)
	rejectPGFamilyData(t, f, m)
	pgFamilyDataExec(t, f, clear, f.p.TenantID)

	grandchild := f.children[2]
	job := c.NewID()
	chunk := func(field string) []c.TransactionOperation {
		return []c.TransactionOperation{{SchemaID: grandchild.Definition.ID, SchemaETag: grandchild.ETag,
			Operation: "create", Values: map[string]json.RawMessage{field: raw("1.000")}}}
	}
	chunks := [][]c.TransactionOperation{chunk(testFieldPrice), chunk(testFieldCode)}
	pgFamilyDataExec(t, f, `INSERT INTO af_data_csv_imports
		(tenant_id,subject_id,id,schema_id,schema_etag,request_hash,fingerprint,status,chunk_data,total_chunks,expires_at)
		VALUES ($1,'hidden-owner',$2,$3,$4,'','','paused',$5,2,NOW()+interval '1 hour')`,
		f.p.TenantID, job, grandchild.Definition.ID, grandchild.ETag, mustMutationJSON(t, chunks))
	rejectPGFamilyData(t, f, m)
	pgFamilyDataExec(t, f, "UPDATE af_data_csv_imports SET next_chunk=1 WHERE tenant_id=$1 AND id=$2", f.p.TenantID, job)
	pgFamilyDataResult(t, f, m, "preview", "preview")
	pgFamilyDataExec(t, f, "UPDATE af_data_csv_imports SET chunk_data=$3 WHERE tenant_id=$1 AND id=$2", f.p.TenantID, job, []byte("broken"))
	rejectPGFamilyData(t, f, m)
	pgFamilyDataExec(t, f, "UPDATE af_data_csv_imports SET expires_at=NOW()-interval '1 hour' WHERE tenant_id=$1 AND id=$2", f.p.TenantID, job)
	familyCompleteChange(t, f, m)
	familyTestStatus(t, f, m, "ready")
}

// Publish a new grandchild through the normal first-publication path. This
// also exercises inheritance of permanent markers after physical removal.
func addPGFamilyDataGrandchild(t *testing.T, f *subtypeFixture, local ...c.Property) c.CurrentDefinition {
	t.Helper()
	parent := f.children[0].Definition
	child := cloneMigrationDefinition(parent)
	child.ID, child.Name = c.NewID(), "新后代"
	child.Schema.BaseSchemaRef = &c.SchemaReference{ID: parent.ID}
	child.Schema.Properties, child.Schema.Indexes = local, nil
	child.Schema.AncestorIDs, child.Schema.DroppedFieldIDs, child.Schema.InheritedDroppedFields = nil, nil, nil
	compiled, err := c.CompileSchemaInheritance(child, &parent)
	if err != nil {
		t.Fatal(err)
	}
	cur := f.publishSubtype(t, compiled)
	f.children = append(f.children, cur)
	return cur
}

func TestPostgreSQLSchemaFamilyAlterationGrandchildFormula(t *testing.T) {
	f := newPGFamilyFixture(t)
	addPGFamilyDataGrandchild(t, f, c.Property{
		ID: c.NewID(), Name: "后代局部计算", DataType: "decimal", Precision: 32, Scale: 3, Nullable: true, ReadOnly: true,
		Calculation: &c.Calculation{Strategy: "virtual", Expression: c.CalculationExpression{Op: "add",
			Args: []c.CalculationField{{FieldID: testFieldPrice}, {FieldID: testFieldPrice}}}},
	})
	rejectPGFamilyData(t, f, familyAlterationManifest(t, f, widenFamilyPrice))
}

func TestPostgreSQLSchemaFamilyRetirementAndRemoval(t *testing.T) {
	field := c.NewID()
	f := newPGFamilyFixture(t, func(d *c.Definition) {
		d.Schema.Properties = append(d.Schema.Properties, c.Property{ID: field, Name: "旧说明", DataType: "string", Nullable: true})
	})
	rows := seedPGFamilyData(t, f, field)
	retire := familyChangeManifest(t, f, c.SchemaFamilyRetirementV1, func(d *c.Definition) { familyRetireField(d, field) })
	checkPGFamilyDataSavedReference(t, f, retire, field)
	applyPGFamilyData(t, f, retire, false, "", func(c.SchemaFamilyMigrationMember) []string { return nil })
	for _, row := range rows {
		w := familyPublicRequest(t, f, "GET", row.SchemaID, "/instances/"+row.ID, nil, nil, 200)
		if !reflect.DeepEqual(mutationDecode[c.Instance](t, w), row) {
			t.Fatal("retirement lost a concrete record, its value or its ETag")
		}
	}

	remove := familyChangeManifest(t, f, c.SchemaFamilyRemovalV1, func(d *c.Definition) { familyRemoveField(d, field) })
	checkPGFamilyDataSavedReference(t, f, remove, field)
	// PostgreSQL can silently drop dependent extended statistics even
	// without CASCADE. The grandchild dependency must block the whole family.
	grandchild := f.children[2].Definition.ID
	stats := "public." + pgManagedIdent(physical("family_stats_", c.NewID()))
	pgFamilyDataExec(t, f, "CREATE STATISTICS "+stats+" ON "+pgManagedIdent(columnName(field))+","+
		pgManagedIdent(columnName(testFieldCode))+" FROM public."+pgManagedIdent(tableName(grandchild)))
	rejectPGFamilyData(t, f, remove)
	pgFamilyDataExec(t, f, "DROP STATISTICS "+stats)
	applyPGFamilyData(t, f, remove, true, field, func(item c.SchemaFamilyMigrationMember) []string {
		table := "public." + pgManagedIdent(tableName(item.Definition.ID))
		return []string{"ALTER TABLE " + table + " DROP COLUMN " + pgManagedIdent(columnName(field)), pgFamilyDataRefresh(table)}
	})
	for _, row := range rows {
		delete(row.Values, field)
	}
	checkPGFamilyDataQuery(t, f, rows)
	child := addPGFamilyDataGrandchild(t, f)
	for _, cur := range append([]c.CurrentDefinition{f.root}, f.children...) {
		var body []byte
		var stored c.Definition
		err := f.engine.DB().QueryRowContext(t.Context(), `SELECT definition FROM af_data_gates
			WHERE tenant_id=$1 AND definition_id=$2 AND status='ready'`, f.p.TenantID, cur.Definition.ID).Scan(&body)
		if err != nil || json.Unmarshal(body, &stored) != nil || stored.Schema == nil ||
			!slices.Equal(c.EffectiveDroppedFieldIDs(stored.Schema), []string{field}) {
			t.Fatalf("%s did not persist the deletion marker: %v", cur.Definition.Name, err)
		}
		if cur.Definition.ID == remove.RootID {
			if !slices.Equal(stored.Schema.DroppedFieldIDs, []string{field}) || len(stored.Schema.InheritedDroppedFields) != 0 {
				t.Fatal("root did not retain its local marker")
			}
		} else if len(stored.Schema.DroppedFieldIDs) != 0 || !slices.Equal(stored.Schema.InheritedDroppedFields,
			[]c.InheritedDroppedField{{FieldID: field, InheritedFrom: remove.RootID}}) {
			t.Fatal("descendant lost the original declaring ancestor")
		}
	}
	reused := cloneMigrationDefinition(child.Definition)
	reused.Schema.Properties = append(reused.Schema.Properties, c.Property{ID: field, Name: "非法复用", DataType: "string", Nullable: true})
	req := c.PrepareRequest{OperationID: c.NewID(), Definition: reused, PreviousDigest: child.ETag, Digest: digest(reused)}
	w := familyTestCall(t, f, "/internal/publications/prepare", req)
	familyTestExpect(t, w, 422)
	if mutationDecode[c.Error](t, w).Code != "invalid_inherited_drops" {
		t.Fatal("inherited marker did not prevent reuse of the removed ID")
	}
}

func TestPostgreSQLSchemaFamilyRemovalHistory(t *testing.T) {
	f := newPGFamilyFixture(t)
	schema := f.children[2].Definition.ID
	var ids, revisions [2]string
	for i := range ids {
		values := mutationValues("历史记录" + strconv.Itoa(i))
		values[testFieldPrice] = raw(pgAlterationPrice)
		row := mutationDecode[c.Instance](t, familyPublicRequest(t, f, "POST", schema, "/instances",
			c.WriteRequest{IdempotencyKey: c.NewID(), Values: values}, nil, 201))
		ids[i] = row.ID
		path := "/instances/" + row.ID
		page := mutationDecode[c.RecordHistoryPage](t, familyPublicRequest(t, f, "GET", schema, path+"/history", nil, nil, 200))
		if len(page.Data) != 1 {
			t.Fatal("missing create revision")
		}
		revisions[i] = page.Data[0].ID
		if i == 1 {
			familyPublicRequest(t, f, "DELETE", schema, path, nil, map[string]string{"If-Match": strconv.Quote(row.ETag)}, 204)
		}
	}
	retire := familyChangeManifest(t, f, c.SchemaFamilyRetirementV1, func(d *c.Definition) { familyRetireField(d, testFieldPrice) })
	familyCompleteChange(t, f, retire)
	remove := familyChangeManifest(t, f, c.SchemaFamilyRemovalV1, func(d *c.Definition) { familyRemoveField(d, testFieldPrice) })
	familyCompleteChange(t, f, remove)
	for i, id := range ids {
		var retained string
		err := f.engine.DB().QueryRowContext(t.Context(), `SELECT after_json::jsonb->'values'->>($5::text)
			FROM af_data_record_history WHERE tenant_id=$1 AND schema_id=$2 AND entity_id=$3 AND id=$4`,
			f.p.TenantID, schema, id, revisions[i], testFieldPrice).Scan(&retained)
		if err != nil || retained != pgAlterationPrice {
			t.Fatalf("removal erased the original revision: %v", err)
		}
		path := "/instances/" + id + "/history/" + revisions[i]
		w := familyPublicRequest(t, f, "GET", schema, path, nil, nil, 200)
		if strings.Contains(w.Body.String(), testFieldPrice) || strings.Contains(w.Body.String(), pgAlterationPrice) {
			t.Fatal("history projection exposed the removed field")
		}
		detail := mutationDecode[c.RecordHistoryDetail](t, w)
		headers := map[string]string{"If-Match": strconv.Quote(detail.CurrentETag)}
		if i == 1 {
			headers = map[string]string{"If-None-Match": "*"}
		}
		rejected := c.RecordHistoryRestoreRequest{IdempotencyKey: c.NewID(), FieldIDs: []string{testFieldPrice}}
		familyPublicRequest(t, f, "POST", schema, path+"/restore", rejected, headers, 422)
		kept := c.RecordHistoryRestoreRequest{IdempotencyKey: c.NewID(), FieldIDs: []string{testFieldCode, testFieldDept}}
		out := mutationDecode[c.RecordHistoryRestoreResult](t, familyPublicRequest(t, f, "POST", schema, path+"/restore", kept, headers, 200))
		if out.Instance.ID != id || out.Recreated != (i == 1) || out.Instance.Values[testFieldPrice] != nil {
			t.Fatal("restore changed the identity or revived the removed field")
		}
	}
	checkPGFamilyDataCatalog(t, f, remove, false)
}
