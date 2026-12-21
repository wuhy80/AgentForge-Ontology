package data

import (
	"encoding/json"
	"errors"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestPostgreSQLManagedMutationConditions(t *testing.T) {
	engine := isolatedPlatformTestEngine(t, "postgresql", "DATA_POSTGRES_WRITE_TEST_DSN")
	ctx := t.Context()
	tx, err := engine.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin mutation condition transaction: %T", err)
	}
	defer func() {
		if err := tx.Rollback(); err != nil {
			t.Errorf("roll back mutation condition transaction: %T", err)
		}
	}()

	label := c.Property{ID: c.NewID(), Name: "编号", DataType: "string"}
	note := c.Property{ID: c.NewID(), Name: "备注", DataType: "text", Nullable: true}
	body := c.Property{ID: c.NewID(), Name: "正文", DataType: "longtext"}
	active := c.Property{ID: c.NewID(), Name: "启用", DataType: "boolean"}
	count := c.Property{ID: c.NewID(), Name: "数量", DataType: "int64"}
	amount := c.Property{ID: c.NewID(), Name: "金额", DataType: "decimal", Precision: 18, Scale: 2}
	observed := c.Property{ID: c.NewID(), Name: "时间", DataType: "timestamp"}
	ref := c.Property{ID: c.NewID(), Name: "引用", DataType: "uuid"}
	schema := &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{
		label, note, body, active, count, amount, observed, ref,
	}}
	d := c.Definition{ID: c.NewID(), TenantID: c.NewID(), Kind: c.KindSchema, Name: "记录", Schema: schema}
	store := &platformMutationStore{
		h: newDataHandler(Config{Engine: engine}), tx: tx,
		p:       c.Principal{TenantID: d.TenantID, Subject: c.NewID()},
		current: c.CurrentDefinition{Definition: d, Status: "active", ETag: digest(d)},
	}
	const (
		instant = "2026-12-21T08:00:00.123456+08:00"
		utc     = "2026-12-21T00:00:00.123456Z"
		low     = "9007199254740993.10"
		high    = "9007199254740993.11"
	)
	values := map[string]json.RawMessage{
		label.ID: raw("Ab "), note.ID: raw(nil), body.ID: raw("组%_!甲"), active.ID: raw(false),
		count.ID: raw("9223372036854775807"), amount.ID: raw(low), observed.ID: raw(instant),
		ref.ID: raw("ABCDEF01-2345-4678-9ABC-DEF012345678"),
	}
	expect := func(t *testing.T, err error, status int, code string) {
		t.Helper()
		if status == 0 {
			if err != nil {
				t.Fatalf("expected row to pass: %T", err)
			}
			return
		}
		var failure *apiError
		if !errors.As(err, &failure) || failure.status != status || failure.code != code {
			t.Fatalf("expected %d %s, got %T", status, code, err)
		}
	}
	// Exercise both the candidate predicate and the typed upsert comparison.
	for _, tc := range []struct {
		name  string
		field c.Property
		right any
		equal bool
	}{
		{"exact string", label, "Ab ", true},
		{"case", label, "ab ", false},
		{"trailing space", label, "Ab", false},
		{"text null", note, "", false},
		{"long text", body, "组%_!甲", true},
		{"boolean false", active, false, true},
		{"boolean true", active, true, false},
		{"bigint", count, "9223372036854775807", true},
		{"adjacent bigint", count, "9223372036854775806", false},
		{"decimal scale", amount, "9007199254740993.1", true},
		{"adjacent decimal", amount, high, false},
		{"UTC instant", observed, utc, true},
		{"adjacent microsecond", observed, "2026-12-21T00:00:00.123457Z", false},
		{"normalized UUID", ref, "abcdef01-2345-4678-9abc-def012345678", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			filter := &c.Expression{Op: "eq", Field: tc.field.ID, Value: raw(tc.right)}
			err := checkMutationRow(ctx, store, schema, values, filter)
			if tc.equal {
				expect(t, err, 0, "")
			} else {
				expect(t, err, 403, "forbidden_row")
			}
			left, err := typedValue(tc.field, values[tc.field.ID])
			if err != nil {
				t.Fatal("invalid candidate fixture")
			}
			right, err := typedValue(tc.field, filter.Value)
			if err != nil {
				t.Fatal("invalid comparison fixture")
			}
			equal, err := mutationEqualPostgres(ctx, store, tc.field, left, right)
			if err != nil || equal != tc.equal {
				t.Fatalf("unexpected upsert key comparison: %T", err)
			}
		})
	}

	allow := &c.Expression{Op: "and", Args: []c.Expression{
		{Op: "isNull", Field: note.ID},
		{Op: "in", Field: label.ID, Value: raw([]string{"other", "Ab "})},
		{Op: "startsWith", Field: body.ID, Value: raw("组%_!")},
		{Op: "lt", Field: amount.ID, Value: raw(high)},
		{Op: "eq", Field: observed.ID, Value: raw(utc)},
	}}
	deny := &c.Expression{Op: "isNotNull", Field: note.ID}
	expect(t, checkMutationNewRow(ctx, store, schema, values, c.Decision{RowFilter: deny, NewRowFilter: allow}), 0, "")
	expect(t, checkMutationNewRow(ctx, store, schema, values, c.Decision{RowFilter: allow, NewRowFilter: deny}), 403, "forbidden_row")
	expect(t, checkMutationNewRow(ctx, store, schema, values, c.Decision{RowFilter: allow}), 0, "")
	expect(t, checkMutationNewRow(ctx, store, schema, values, c.Decision{RowFilter: deny}), 403, "forbidden_row")
	expect(t, checkMutationNewRow(ctx, store, schema, values, c.Decision{}), 0, "")

	// UNKNOWN remains UNKNOWN under NOT. Only a true predicate authorizes a row.
	unknown := &c.Expression{Op: "not", Args: []c.Expression{{Op: "eq", Field: note.ID, Value: raw("")}}}
	expect(t, checkMutationRow(ctx, store, schema, values, unknown), 403, "forbidden_row")
	if equal, err := mutationEqualPostgres(ctx, store, note, nil, nil); err != nil || equal {
		t.Fatalf("null keys must not match: %T", err)
	}
	bad := &c.Expression{Op: "eq", Field: amount.ID, Value: raw("0.001")}
	expect(t, checkMutationRow(ctx, store, schema, values, bad), 422, "invalid_value")
	expect(t, checkMutationRow(ctx, store, schema, values, &c.Expression{Op: "isNull", Field: c.NewID()}), 422, "unknown_field")
	delete(values, ref.ID)
	expect(t, checkMutationRow(ctx, store, schema, values, allow), 422, "missing_field")
}
