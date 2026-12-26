package data

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
)

func pgFirstInheritancePair(t *testing.T) (c.Definition, c.Definition) {
	t.Helper()
	root := c.Definition{
		ID: c.NewID(), TenantID: c.NewID(), CategoryID: c.NewID(), GroupID: c.NewID(), Kind: c.KindSchema, Name: "抽象设备",
		Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Abstract: true,
			Properties: []c.Property{{ID: testFieldCode, Name: "设备编码", DataType: "string", Required: true}},
			Indexes:    []c.Index{{ID: c.NewID(), Name: "编码唯一", Unique: true, FieldIDs: []string{testFieldCode}}},
		},
	}
	local := c.Definition{
		ID: c.NewID(), TenantID: root.TenantID, CategoryID: root.CategoryID, GroupID: root.GroupID, Kind: c.KindSchema, Name: "电机",
		Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", BaseSchemaRef: &c.SchemaReference{ID: root.ID},
			Properties: []c.Property{{ID: testFieldDept, Name: "所属部门", DataType: "string", Required: true}},
			Indexes:    []c.Index{{ID: c.NewID(), Name: "部门编码", FieldIDs: []string{testFieldDept, testFieldCode}}},
		},
	}
	child, err := c.CompileSchemaInheritance(local, &root)
	if err != nil {
		t.Fatal(err)
	}
	return root, child
}

func TestPostgreSQLManagedInheritanceDDL(t *testing.T) {
	root, child := pgFirstInheritancePair(t)
	parent := checkPGManagedDDL(t, root)
	derived := checkPGManagedDDL(t, child)
	// The abstract gate still owns a complete, empty table. Each child
	// materializes the effective fields, without PostgreSQL INHERITS.
	columns := []pgManagedColumn{
		{name: "tenant_id", dataType: "character varying(128)", binaryCollation: true},
		{name: "id", dataType: "character varying(36)", binaryCollation: true},
		{name: "etag", dataType: "character varying(36)", binaryCollation: true},
		{name: columnName(testFieldCode), dataType: "character varying(255)", binaryCollation: true},
		{name: columnName(testFieldDept), dataType: "character varying(255)", binaryCollation: true},
	}
	if parent.name != tableName(root.ID) || derived.name != tableName(child.ID) || parent.name == derived.name ||
		!slices.Equal(parent.columns, columns[:4]) || !slices.Equal(derived.columns, columns) ||
		len(parent.foreignKeys) != 0 || len(derived.foreignKeys) != 0 {
		t.Fatal("abstract and concrete tables must have independent effective layouts")
	}
	key := []string{"tenant_id", columnName(testFieldCode)}
	if len(parent.indexes) != 2 || len(derived.indexes) != 3 ||
		parent.indexes[1].name == derived.indexes[1].name || !parent.indexes[1].unique || !derived.indexes[1].unique ||
		!slices.Equal(parent.indexes[1].columns, key) || !slices.Equal(derived.indexes[1].columns, key) ||
		derived.indexes[2].unique || !slices.Equal(derived.indexes[2].columns, []string{"tenant_id", columnName(testFieldDept), columnName(testFieldCode)}) {
		t.Fatal("inherited unique key or local composite index lost its table, tenant or field order")
	}

	empty := cloneMigrationDefinition(root)
	empty.Schema.Properties, empty.Schema.Indexes = nil, nil
	if spec := checkPGManagedDDL(t, empty); !slices.Equal(spec.columns, columns[:3]) || len(spec.indexes) != 1 {
		t.Fatal("a fieldless abstract root still needs system columns and a primary key")
	}
	for name, change := range map[string]func(*c.Schema){
		"missing chain":   func(s *c.Schema) { s.AncestorIDs = nil },
		"unrelated field": func(s *c.Schema) { s.Properties[0].InheritedFrom = c.NewID() },
		"unrelated index": func(s *c.Schema) { s.Indexes[0].InheritedFrom = c.NewID() },
	} {
		t.Run(name, func(t *testing.T) {
			bad := cloneMigrationDefinition(child)
			change(bad.Schema)
			spec, err := postgresManagedTable(bad)
			if failure, ok := err.(*apiError); !ok || failure.code != "invalid_inheritance" || spec.name != "" {
				t.Fatal("invalid effective definition must be rejected before DDL")
			}
		})
	}
}

type pgInheritanceMember struct {
	*pgAdditionClient
	engine *storage.Engine
	req    c.PrepareRequest
	spec   pgManagedTable
	table  string
}

func newPGInheritanceMember(t *testing.T, engine *storage.Engine, d c.Definition) *pgInheritanceMember {
	t.Helper()
	spec := checkPGManagedDDL(t, d)
	if spec.name != tableName(d.ID) || len(spec.indexes) != 1+len(d.Schema.Indexes) {
		t.Fatalf("%s: incomplete managed table plan", d.Name)
	}
	m := &pgInheritanceMember{
		pgAdditionClient: newPGAdditionClient(t, engine, d), engine: engine,
		req:  c.PrepareRequest{Definition: d, OperationID: c.NewID(), Digest: digest(d)},
		spec: spec, table: "public." + pgManagedIdent(spec.name),
	}
	if m.oid() != 0 {
		t.Fatal("expected an unused inheritance table name")
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := engine.DB().ExecContext(ctx, "DROP TABLE IF EXISTS "+m.table); err != nil {
			t.Errorf("%s: could not remove inheritance table", d.Name)
		}
	})
	return m
}

func (m *pgInheritanceMember) oid() int64 {
	m.t.Helper()
	var id int64
	if err := m.engine.DB().QueryRowContext(m.t.Context(), "SELECT COALESCE(to_regclass($1)::oid::bigint,0)", m.table).Scan(&id); err != nil {
		m.t.Fatal("could not inspect inheritance table identity")
	}
	return id
}

func (m *pgInheritanceMember) checkGate(status string) {
	m.t.Helper()
	d := m.req.Definition
	var operation, state, sum, previous, signature string
	var body []byte
	err := m.engine.DB().QueryRowContext(m.t.Context(), `SELECT operation_id,status,digest,previous_digest,storage_signature,definition
		FROM public.af_data_gates WHERE tenant_id=$1 AND definition_id=$2`, d.TenantID, d.ID).
		Scan(&operation, &state, &sum, &previous, &signature, &body)
	if status == "" {
		if !errors.Is(err, sql.ErrNoRows) {
			m.t.Fatalf("%s: expected no publication gate", d.Name)
		}
		return
	}
	var stored c.Definition
	if err != nil || state != status || operation != m.req.OperationID || sum != m.req.Digest || previous != "" ||
		signature != storageSignature(d) || json.Unmarshal(body, &stored) != nil || digest(stored) != m.req.Digest {
		m.t.Fatalf("%s: %s gate lost the original operation or effective definition", d.Name, status)
	}
}

func (m *pgInheritanceMember) exec(stmt string) {
	m.t.Helper()
	if _, err := m.engine.DB().ExecContext(m.t.Context(), stmt); err != nil {
		m.t.Fatalf("%s: fixture DDL failed (%s)", m.req.Definition.Name, postgresErrorCode(err))
	}
}

func (m *pgInheritanceMember) rejectFirst(d c.Definition, status int, code string) {
	m.t.Helper()
	req := c.PrepareRequest{Definition: d, OperationID: c.NewID(), Digest: digest(d)}
	for _, phase := range []string{"preview", "prepare"} {
		m.publish(phase, req, status, code)
		m.checkGate("")
		if m.oid() != 0 {
			m.t.Fatalf("rejected %s left a physical table", phase)
		}
	}
}

func (m *pgInheritanceMember) prepareFirst() int64 {
	m.t.Helper()
	d := m.req.Definition
	preview := c.PrepareRequest{Definition: d}
	plan := m.publish("preview", preview, 200, "preview")
	if !slices.Equal(plan, m.spec.statements()) || m.oid() != 0 {
		m.t.Fatalf("%s: preview must return the complete plan without creating a table", d.Name)
	}
	m.checkGate("")

	// Matching physical objects without a gate must never be adopted.
	for _, stmt := range plan {
		m.exec(stmt)
	}
	unmanaged := m.oid()
	for _, phase := range []string{"preview", "prepare"} {
		m.publish(phase, m.req, 409, "unmanaged_table")
		m.checkGate("")
		if unmanaged == 0 || m.oid() != unmanaged {
			m.t.Fatalf("%s: %s replaced an unmanaged table", d.Name, phase)
		}
	}
	m.exec("DROP TABLE " + m.table)

	if applied := m.publish("prepare", m.req, 200, "prepared"); !slices.Equal(applied, plan) {
		m.t.Fatalf("%s: preparation differed from preview", d.Name)
	}
	original := m.oid()
	m.checkGate("prepared")
	m.publish("preview", preview, 409, "publication_busy")
	if original == 0 || len(m.publish("prepare", m.req, 200, "prepared")) != 0 || m.oid() != original {
		m.t.Fatalf("%s: expected one prepared table and no replay DDL", d.Name)
	}
	m.current.Store(&c.CurrentDefinition{Definition: d, Status: "active", ETag: m.req.Digest})
	wrong := m.req
	wrong.OperationID = c.NewID()
	m.publish("activate", wrong, 409, "publication_conflict")
	m.checkGate("prepared")
	return original
}

func (m *pgInheritanceMember) rejectDrift() {
	m.t.Helper()
	m.publish("prepare", m.req, 422, "physical_schema_changed")
	m.publish("activate", m.req, 422, "physical_schema_changed")
	m.checkGate("prepared")
}

func (m *pgInheritanceMember) activateFirst(original int64) {
	m.t.Helper()
	d := m.req.Definition
	// The same logical key must exist independently on each physical table.
	m.exec("DROP INDEX public." + pgManagedIdent(m.spec.indexes[1].name))
	m.rejectDrift()
	m.exec(m.spec.statements()[1])
	m.publish("activate", m.req, 200, "ready")
	m.checkGate("ready")
	if len(m.publish("activate", m.req, 200, "ready")) != 0 || len(m.publish("prepare", m.req, 200, "ready")) != 0 ||
		len(m.publish("preview", c.PrepareRequest{Definition: d}, 200, "preview")) != 0 {
		m.t.Fatalf("%s: ready replay or current preview returned DDL", d.Name)
	}
	m.checkGate("ready")

	column := "ALTER TABLE " + m.table + " ALTER COLUMN " + pgManagedIdent(columnName(testFieldCode))
	m.exec(column + " DROP NOT NULL")
	for _, phase := range []string{"preview", "prepare", "activate"} {
		m.publish(phase, m.req, 422, "physical_schema_changed")
		m.checkGate("ready")
	}
	m.exec(column + " SET NOT NULL")
	ctx := m.t.Context()
	if err := m.engine.WithTx(ctx, func(tx *sql.Tx) error {
		return verifyPostgresManagedTable(ctx, tx, m.spec)
	}); err != nil || m.oid() != original {
		m.t.Fatalf("%s: expected the original complete physical table", d.Name)
	}
}

func TestPostgreSQLManagedInheritancePublication(t *testing.T) {
	engine := isolatedPlatformTestEngine(t, "postgresql", "DATA_POSTGRES_MANAGED_TEST_DSN")
	root, child := pgFirstInheritancePair(t)
	db := engine.DB()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, table := range []string{"af_data_record_notices", "af_data_record_follows", "af_data_record_history", "af_data_outbox",
			"af_data_write_receipts", "af_data_idempotency", "af_data_transaction_receipts", "af_data_gates"} {
			if _, err := db.ExecContext(ctx, "DELETE FROM public."+table+" WHERE tenant_id=$1", root.TenantID); err != nil {
				t.Errorf("could not clean up inheritance fixture in %s", table)
			}
		}
	})
	parent := newPGInheritanceMember(t, engine, root)
	derived := newPGInheritanceMember(t, engine, child)
	parentOID := parent.prepareFirst()
	derived.rejectFirst(child, 409, "schema_family_context_changed")
	parent.activateFirst(parentOID)

	// Locally valid layouts may still disagree with the ready base.
	stale := cloneMigrationDefinition(child)
	stale.Schema.Indexes = stale.Schema.Indexes[1:]
	derived.rejectFirst(stale, 422, "invalid_inheritance")
	stale = cloneMigrationDefinition(child)
	stale.Schema.Properties[0].Name = "旧设备编码"
	derived.rejectFirst(stale, 422, "invalid_inheritance")

	childOID := derived.prepareFirst()
	parent.exec("ALTER TABLE " + parent.table + " ADD COLUMN unexpected bigint")
	derived.rejectDrift()
	parent.checkGate("ready")
	parent.exec("ALTER TABLE " + parent.table + " DROP COLUMN unexpected")
	derived.activateFirst(childOID)
	parent.checkGate("ready")
	if parent.oid() != parentOID {
		t.Fatal("child publication replaced the abstract table")
	}

	childPath := "/data/schemas/" + child.ID + "/instances"
	create := c.WriteRequest{IdempotencyKey: c.NewID(), Values: mutationValues("A")}
	row := mutationDecode[c.Instance](t, derived.call("POST", childPath, create, "", 201))
	if row.SchemaID != child.ID || !uuidPattern.MatchString(row.ID) || row.ETag == "" ||
		string(row.Values[testFieldCode]) != `"A"` || string(row.Values[testFieldDept]) != `"D1"` {
		t.Fatal("concrete write lost its identity, inherited field or local field")
	}
	create.IdempotencyKey = c.NewID()
	create.Values[testFieldDept] = raw("D2")
	if got := mutationDecode[c.Error](t, derived.call("POST", childPath, create, "", 409)); got.Code != "constraint_conflict" {
		t.Fatal("the inherited unique key must apply independently of local fields")
	}

	var count int
	if err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM "+parent.table).Scan(&count); err != nil || count != 0 {
		t.Fatal("concrete writes must leave the abstract table empty")
	}
	// Seed a stray physical row with the same ID as the child. A missing
	// abstract read guard would otherwise pass against an empty table.
	fixture := managedReadFixture{engine: engine, d: root}
	etag := fixture.insert(t, root.TenantID, row.ID, map[string]any{testFieldCode: "stray"})
	rootPath := "/data/schemas/" + root.ID
	instances := rootPath + "/instances"
	detail := instances + "/" + row.ID
	if got := mutationDecode[c.Error](t, parent.call("GET", detail, nil, "", 404)); got.Code != "not_found" {
		t.Fatal("abstract detail must hide physical rows")
	}
	q := c.QuerySpec{From: c.Source{SchemaID: root.ID}, Select: []string{testFieldCode}, Page: c.Page{Limit: 1}}
	result := mutationDecode[c.QueryResult](t, parent.call("POST", "/data/query", q, "", 200))
	if len(result.Data) != 0 || result.HasMore || result.NextCursor != "" {
		t.Fatal("an exact abstract query exposed rows or a continuation")
	}

	caps := mutationDecode[c.WriteCapabilities](t, parent.call("GET", rootPath+"/write-capabilities", nil, "", 200))
	if caps.SchemaID != root.ID || len(caps.Operations) == 0 || caps.OverwriteAllowed || len(caps.MatchModes) != 0 {
		t.Fatal("unexpected abstract write capabilities")
	}
	for _, op := range caps.Operations {
		if op.Allowed || op.Reason != "abstract_schema" {
			t.Fatalf("abstract write capability %s was not explicitly denied", op.Name)
		}
	}
	values := map[string]json.RawMessage{testFieldCode: raw("B")}
	for _, tc := range []struct {
		method, path, match string
		body                any
	}{
		{"POST", instances, "", c.WriteRequest{IdempotencyKey: c.NewID(), Values: values}},
		{"PATCH", detail, etag, c.WriteRequest{Values: values}},
		{"DELETE", detail, etag, nil},
	} {
		failure := mutationDecode[c.Error](t, parent.call(tc.method, tc.path, tc.body, tc.match, 422))
		if failure.Code != "abstract_schema" {
			t.Fatalf("abstract %s returned %s", tc.method, failure.Code)
		}
	}
	tx := c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: []c.TransactionOperation{
		{SchemaID: root.ID, ClientKey: "root", Operation: "create", Values: values},
	}}
	rejected := mutationDecode[c.WriteTransactionResult](t, parent.call("POST", "/data/transactions", tx, "", 200))
	if rejected.Committed || rejected.Status != "failed" || rejected.Error == nil || rejected.Error.Code != "abstract_schema" {
		t.Fatal("an object transaction must not create an abstract instance")
	}

	var unchanged int
	err := db.QueryRowContext(t.Context(), "SELECT count(*), count(*) FILTER (WHERE tenant_id=$1 AND id=$2 AND etag=$3 AND "+
		pgManagedIdent(columnName(testFieldCode))+"=$4) FROM "+parent.table, root.TenantID, row.ID, etag, "stray").Scan(&count, &unchanged)
	if err != nil || count != 1 || unchanged != 1 {
		t.Fatal("abstract requests changed the underlying table")
	}
	got := mutationDecode[c.Instance](t, derived.call("GET", childPath+"/"+row.ID, nil, "", 200))
	if digest(got) != digest(row) {
		t.Fatal("abstract requests changed the concrete instance or its ETag")
	}
	// A leaf may append a local field, but a single-model operation must
	// never impersonate an ancestor change or switch the base.
	local := c.Property{ID: c.NewID(), Name: "子类备注", DataType: "string", Default: raw("新备注")}
	next := cloneMigrationDefinition(child)
	next.Schema.Properties = append(next.Schema.Properties, local)
	req := c.PrepareRequest{Definition: next, OperationID: c.NewID(), PreviousDigest: digest(child), Digest: digest(next)}
	plan := derived.publish("preview", req, 200, "preview")
	if len(plan) == 0 || !slices.Equal(derived.publish("prepare", req, 200, "prepared"), plan) {
		t.Fatal("wrong child-local addition plan")
	}
	derived.activate(req)
	got = mutationDecode[c.Instance](t, derived.call("GET", childPath+"/"+row.ID, nil, "", 200))
	if got.ETag == row.ETag || string(got.Values[local.ID]) != string(raw("新备注")) || string(got.Values[testFieldCode]) != string(raw("A")) {
		t.Fatal("child-local backfill changed inherited value")
	}
	for _, change := range []func(*c.Schema){
		func(s *c.Schema) { s.Properties[0].Name = "伪造的基类字段" },
		func(s *c.Schema) { s.Abstract = true },
		func(s *c.Schema) {
			s.BaseSchemaRef.ID = c.NewID()
			s.AncestorIDs = []string{s.BaseSchemaRef.ID}
			s.Properties[0].InheritedFrom = s.BaseSchemaRef.ID
			s.Indexes[0].InheritedFrom = s.BaseSchemaRef.ID
		},
	} {
		bad := cloneMigrationDefinition(next)
		change(bad.Schema)
		derived.publish("prepare", c.PrepareRequest{Definition: bad, OperationID: c.NewID(), PreviousDigest: req.Digest, Digest: digest(bad)}, 422, "unsupported_migration")
	}
}
