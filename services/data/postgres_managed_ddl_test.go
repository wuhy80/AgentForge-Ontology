package data

import (
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func pgDDLTestSchema() c.Definition {
	return c.Definition{ID: c.NewID(), TenantID: "tenant", Kind: c.KindSchema, Schema: &c.Schema{
		Mode: "schema_2_db", StorageLayout: "single",
		Properties: []c.Property{
			{ID: c.NewID(), Name: "编号", DataType: "string", Default: json.RawMessage(`"应用默认值"`)},
			{ID: c.NewID(), Name: "数量", DataType: "int64", Nullable: true},
		},
	}}
}

func TestPostgreSQLManagedTextValues(t *testing.T) {
	for _, kind := range []string{"string", "text", "longtext"} {
		t.Run(kind, func(t *testing.T) {
			old := pgDDLTestSchema()
			next := cloneMigrationDefinition(old)
			p := c.Property{ID: c.NewID(), Name: "说明", DataType: kind, Default: raw("甲\x00乙")}
			next.Schema.Properties = append(next.Schema.Properties, p)
			if value, err := managedFieldValue(p, p.Default, false); err != nil || value != "甲\x00乙" {
				t.Fatal("unexpected MySQL text conversion")
			}
			_, err := postgresManagedTable(next)
			if api, ok := err.(*apiError); !ok || api.status != 422 || api.code != "invalid_value" || api.fieldID != p.ID {
				t.Fatalf("unexpected PostgreSQL default validation: %v", err)
			}
			if _, sql, args, err := pgAdditionPlan(old, next); err == nil || len(sql) > 0 || len(args) > 0 {
				t.Fatal("invalid text default entered the backfill plan")
			}
		})
	}
}

func pgDDLTestLink(cardinality string) c.Definition {
	return c.Definition{ID: c.NewID(), TenantID: "tenant", Kind: c.KindLink, Link: &c.Link{
		SourceSchemaID: c.NewID(), TargetSchemaID: c.NewID(), Cardinality: cardinality,
		StorageBinding: &c.LinkStorageBinding{Mode: "managed"}, OnDelete: "restrict",
	}}
}

func checkPGManagedDDL(t *testing.T, d c.Definition) pgManagedTable {
	t.Helper()
	spec, err := postgresManagedTable(d)
	if err != nil {
		t.Fatalf("managed table generation failed: %T", err)
	}
	statements := spec.statements()
	if len(statements) == 0 || len(statements) != len(spec.indexes) || !slices.Equal(statements, spec.statements()) {
		t.Fatal("expected deterministic table and secondary index statements")
	}
	table := "public." + pgManagedIdent(spec.name)
	if !strings.HasPrefix(statements[0], "CREATE TABLE "+table+" (") {
		t.Fatal("expected public managed table")
	}
	for _, col := range spec.columns {
		want := pgManagedIdent(col.name) + " " + col.dataType
		if col.binaryCollation {
			want += ` COLLATE "C"`
		}
		if !col.nullable {
			want += " NOT NULL"
		}
		if !strings.Contains(statements[0], want+",") {
			t.Fatal("column type, collation or nullability differs from its specification")
		}
	}
	for _, statement := range statements {
		if strings.Contains(statement, ";") || strings.Contains(statement, "IF NOT EXISTS") || strings.Contains(statement, " DEFAULT ") {
			t.Fatal("unexpected batch, conditional creation or physical default")
		}
	}
	seen := map[string]bool{}
	for i, index := range spec.indexes {
		if seen[index.name] || len(index.name) > 63 || !strings.Contains(index.name, spec.name) {
			t.Fatal("index name collision, truncation or missing table identity")
		}
		seen[index.name] = true
		keys := `("` + strings.Join(index.columns, `","`) + `")`
		if i == 0 {
			if !index.primary || !index.unique || index.fulltext || !slices.Equal(index.columns, []string{"tenant_id", "id"}) ||
				!strings.Contains(statements[0], "CONSTRAINT "+pgManagedIdent(index.name)+" PRIMARY KEY "+keys) {
				t.Fatal("missing named tenant primary key")
			}
			continue
		}
		if d.Schema != nil && d.Schema.Indexes[i-1].Type == "fulltext" {
			decl := d.Schema.Indexes[i-1]
			column := columnName(decl.FieldIDs[0])
			name := spec.name + "_ix_" + digest(decl.ID)[:20]
			want := "CREATE INDEX " + pgManagedIdent(name) + " ON " + table +
				" USING gin (public.af_data_bigrams(" + pgManagedIdent(column) + "::text))"
			if !index.fulltext || index.unique || index.primary || index.name != name ||
				!slices.Equal(index.columns, []string{column}) || statements[i] != want {
				t.Fatalf("unexpected managed fulltext index: %+v, %s", index, statements[i])
			}
			continue
		}
		prefix := "CREATE INDEX "
		if index.unique {
			prefix = "CREATE UNIQUE INDEX "
		}
		if index.primary || index.fulltext || statements[i] != prefix+pgManagedIdent(index.name)+" ON "+table+" "+keys {
			t.Fatal("secondary index differs from its specification")
		}
	}
	return spec
}

func TestPostgreSQLManagedSchemaDDL(t *testing.T) {
	d := pgDDLTestSchema()
	s := d.Schema
	code, quantity := s.Properties[0].ID, s.Properties[1].ID
	s.Properties = append(s.Properties,
		c.Property{ID: c.NewID(), Name: "备注", DataType: "text"},
		c.Property{ID: c.NewID(), Name: "详情", DataType: "longtext", Nullable: true},
		c.Property{ID: c.NewID(), Name: "引用", DataType: "uuid"},
		c.Property{ID: c.NewID(), Name: "启用", DataType: "boolean"},
		c.Property{ID: c.NewID(), Name: "日期", DataType: "timestamp", Nullable: true},
		c.Property{ID: c.NewID(), Name: "金额", DataType: "decimal", Precision: 18, Scale: 2},
		c.Property{ID: c.NewID(), Name: "双倍", DataType: "decimal", Precision: 20, ReadOnly: true, Nullable: true,
			Calculation: &c.Calculation{Strategy: "virtual", Expression: c.CalculationExpression{Op: "add",
				Args: []c.CalculationField{{FieldID: quantity}, {FieldID: quantity}}}}},
	)
	s.Indexes = []c.Index{
		{ID: c.NewID(), FieldIDs: []string{code}, Unique: true},
		{ID: c.NewID(), FieldIDs: []string{quantity, code}},
		{ID: c.NewID(), Type: "fulltext", FieldIDs: []string{code}},
		{ID: c.NewID(), Type: "fulltext", FieldIDs: []string{s.Properties[2].ID}},
		{ID: c.NewID(), Type: "fulltext", FieldIDs: []string{s.Properties[3].ID}},
	}
	spec := checkPGManagedDDL(t, d)
	want := []pgManagedColumn{
		{name: "tenant_id", dataType: "character varying(128)", binaryCollation: true},
		{name: "id", dataType: "character varying(36)", binaryCollation: true},
		{name: "etag", dataType: "character varying(36)", binaryCollation: true},
		{name: columnName(code), dataType: "character varying(255)", binaryCollation: true},
		{name: columnName(quantity), dataType: "bigint", nullable: true},
		{name: columnName(s.Properties[2].ID), dataType: "text", binaryCollation: true},
		{name: columnName(s.Properties[3].ID), dataType: "text", binaryCollation: true, nullable: true},
		{name: columnName(s.Properties[4].ID), dataType: "character varying(36)", binaryCollation: true},
		{name: columnName(s.Properties[5].ID), dataType: "boolean"},
		{name: columnName(s.Properties[6].ID), dataType: "timestamp(6) with time zone", nullable: true},
		{name: columnName(s.Properties[7].ID), dataType: "numeric(18,2)"},
	}
	if spec.name != tableName(d.ID) || !slices.Equal(spec.columns, want) || len(spec.foreignKeys) != 0 {
		t.Fatal("unexpected schema catalog columns or virtual column materialized")
	}
	if len(spec.indexes) != 6 || !spec.indexes[1].unique || spec.indexes[2].unique ||
		!slices.Equal(spec.indexes[1].columns, []string{"tenant_id", columnName(code)}) ||
		!slices.Equal(spec.indexes[2].columns, []string{"tenant_id", columnName(quantity), columnName(code)}) {
		t.Fatal("tenant index scope, uniqueness or field order changed")
	}
	if strings.Contains(spec.statements()[0], "应用默认值") {
		t.Fatal("application default leaked into DDL")
	}
	s.Properties[0].Name, s.Indexes[0].Name = "改名", "新索引名"
	s.Indexes[2].Name = "全文检索改名"
	if renamed := checkPGManagedDDL(t, d); !reflect.DeepEqual(renamed, spec) {
		t.Fatal("display name changed physical identity")
	}
	d.ID = c.NewID()
	other := checkPGManagedDDL(t, d)
	if other.indexes[1].name == spec.indexes[1].name {
		t.Fatal("same index ID on another table reused a schema-wide name")
	}
}

func TestPostgreSQLManagedIndexKeys(t *testing.T) {
	title, body := columnName(c.NewID()), columnName(c.NewID())
	indexes := []pgManagedIndex{
		{name: "a", columns: []string{"tenant_id", title}, unique: true},
		{name: "b", columns: []string{title}, fulltext: true},
		{name: "c", columns: []string{body}, fulltext: true},
	}
	cast := "af_data_bigrams((" + title + ")::text)"
	for _, tc := range []struct {
		name, key string
		valid     driver.Value
		ordinary  bool
		function  bool
		ok        bool
	}{
		{name: "btree only", ordinary: true, ok: true},
		{name: "mixed", key: cast, valid: true, function: true, ok: true},
		{name: "qualified", key: "public." + cast, valid: true, function: true, ok: true},
		{name: "changed function body", key: cast, valid: true},
		{name: "wrong namespace", key: "other." + cast, valid: true, function: true},
		{name: "wrong function", key: "other_bigrams(" + title + ")", valid: true, function: true},
		{name: "wrong field", key: "af_data_bigrams(" + body + ")", valid: true, function: true},
		{name: "nested call", key: "af_data_bigrams(lower(" + title + "))", valid: true, function: true},
		{name: "plain column", key: title, valid: true, function: true},
		{name: "invalid catalog", key: cast, valid: false, function: true},
		{name: "incomplete catalog", key: cast, valid: nil, function: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expected := indexes
			if tc.ordinary {
				expected = indexes[:1]
			}
			checks := 0
			db := sql.OpenDB(&pgPreflightProbe{query: func(query string, args []driver.NamedValue) (driver.Rows, error) {
				if strings.Contains(query, "FROM pg_catalog.pg_proc") {
					checks++
					return catalogRows([]string{"valid"}, []driver.Value{tc.function}), nil
				}
				if !strings.Contains(query, "FROM pg_catalog.pg_index") || len(args) != 1 || args[0].Value != int64(42) {
					t.Fatalf("unexpected index query: %s", query)
				}
				rows := [][]driver.Value{{"a", 0, "tenant_id", true, false, true}, {"a", 1, title, true, false, true}}
				if !tc.ordinary {
					rows = append(rows, []driver.Value{"b", 0, tc.key, false, false, tc.valid},
						[]driver.Value{"c", 0, "af_data_bigrams(" + body + ")", false, false, true})
				}
				return catalogRows([]string{"name", "pos", "key", "unique", "primary", "valid"}, rows...), nil
			}})
			defer db.Close()
			tx, err := db.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			err = verifyPGManagedIndexes(t.Context(), tx, 42, expected)
			if tc.ordinary && checks != 0 || !tc.ordinary && checks != 1 {
				t.Fatalf("unexpected bigram function checks: %d", checks)
			}
			if tc.ok {
				if err != nil {
					t.Fatal(err)
				}
			} else if api, ok := err.(*apiError); !ok || api.code != "physical_schema_changed" {
				t.Fatalf("expected physical_schema_changed, got %v", err)
			}
		})
	}
}

func TestPostgreSQLManagedLinkDDL(t *testing.T) {
	for _, cardinality := range []string{"1:1", "1:N", "N:1", "N:M"} {
		for _, mode := range []string{"plain", "ordered", "temporal", "context"} {
			t.Run(cardinality+"/"+mode, func(t *testing.T) {
				d := pgDDLTestLink(cardinality)
				l := d.Link
				endpoints := map[string]string{"source_id": tableName(l.SourceSchemaID), "target_id": tableName(l.TargetSchemaID)}
				want := []pgManagedColumn{
					{name: "tenant_id", dataType: "character varying(128)", binaryCollation: true},
					{name: "id", dataType: "character varying(36)", binaryCollation: true},
					{name: "source_id", dataType: "character varying(36)", binaryCollation: true},
					{name: "target_id", dataType: "character varying(36)", binaryCollation: true},
					{name: "etag", dataType: "character varying(36)", binaryCollation: true},
				}
				switch mode {
				case "ordered":
					l.Ordered = true
					want = append(want, pgManagedColumn{name: "order_key", dataType: "bigint"})
				case "temporal":
					l.Temporal = true
					want = append(want, pgManagedColumn{name: "valid_from", dataType: "timestamp(6) with time zone"},
						pgManagedColumn{name: "valid_to", dataType: "timestamp(6) with time zone", nullable: true})
				case "context":
					l.Topology, l.ContextSchemaID, l.TargetSchemaID = "dag", c.NewID(), l.SourceSchemaID
					endpoints["target_id"], endpoints["context_id"] = tableName(l.TargetSchemaID), tableName(l.ContextSchemaID)
				}
				if mode != "plain" {
					l.Properties = []c.LinkProperty{{ID: c.NewID(), Name: "说明", DataType: "string"}}
					want = append(want, pgManagedColumn{name: "edge_values", dataType: "jsonb", nullable: true})
				}
				if mode == "context" {
					want = append(want, pgManagedColumn{name: "context_id", dataType: "character varying(36)", binaryCollation: true})
				}
				spec := checkPGManagedDDL(t, d)
				if spec.name != linkTableName(d.ID) || !slices.Equal(spec.columns, want) {
					t.Fatal("managed edge column mismatch")
				}
				indexes := managedEdgeIndexes(l)
				if len(spec.indexes) != len(indexes) {
					t.Fatal("managed edge index count changed")
				}
				for i, idx := range indexes {
					got := spec.indexes[i]
					if got.unique != idx.unique || got.primary != (idx.name == "PRIMARY") || !slices.Equal(got.columns, idx.columns) {
						t.Fatal("managed edge index semantics changed")
					}
				}
				create := spec.statements()[0]
				for _, fk := range spec.foreignKeys {
					ref := `FOREIGN KEY ("tenant_id","` + fk.column + `") REFERENCES public.` + pgManagedIdent(fk.target) + ` ("tenant_id","id") ON DELETE RESTRICT ON UPDATE RESTRICT`
					if fk.target == "" || fk.target != endpoints[fk.column] || len(fk.name) > 63 || !strings.Contains(create, "CONSTRAINT "+pgManagedIdent(fk.name)+" "+ref) {
						t.Fatal("incorrect tenant-scoped foreign key")
					}
					delete(endpoints, fk.column)
				}
				if len(endpoints) != 0 {
					t.Fatal("missing endpoint foreign key")
				}
			})
		}
	}
}

func TestPostgreSQLManagedDDLRejectsUnsupportedDefinitions(t *testing.T) {
	reject := func(t *testing.T, d c.Definition) {
		t.Helper()
		if spec, err := postgresManagedTable(d); err == nil || spec.name != "" || len(spec.columns) != 0 {
			t.Fatal("unsupported definition produced a table")
		}
	}
	reject(t, c.Definition{Kind: c.KindEnum, Enum: &c.Enum{}})
	reject(t, c.Definition{Kind: c.KindLink})
	reject(t, c.Definition{Kind: c.KindSchema})
	mixed := pgDDLTestSchema()
	mixed.Link = pgDDLTestLink("1:1").Link
	reject(t, mixed)
	oversize := pgDDLTestSchema()
	oversize.TenantID = strings.Repeat("租", 43)
	reject(t, oversize)
	for name, change := range map[string]func(*c.Schema){
		"external":         func(s *c.Schema) { s.StorageBinding = &c.StorageBinding{} },
		"mapping":          func(s *c.Schema) { s.Properties[0].Mapping = &c.PropertyMapping{} },
		"missing ancestry": func(s *c.Schema) { s.BaseSchemaRef = &c.SchemaReference{ID: c.NewID()} },
		"forged origin":    func(s *c.Schema) { s.Properties[0].InheritedFrom = c.NewID() },
		"cyclic ancestry": func(s *c.Schema) {
			id := c.NewID()
			s.BaseSchemaRef = &c.SchemaReference{ID: id}
			s.AncestorIDs = []string{id, id}
		},
		"backfill": func(s *c.Schema) { s.Properties[1].BackfillFromFieldID = s.Properties[0].ID },
		"reusedID": func(s *c.Schema) { s.DroppedFieldIDs = []string{s.Properties[0].ID} },
		"decimal":  func(s *c.Schema) { s.Properties[1].DataType, s.Properties[1].Precision = "decimal", 39 },
		"nontext fulltext": func(s *c.Schema) {
			s.Indexes = []c.Index{{ID: c.NewID(), Type: "fulltext", FieldIDs: []string{s.Properties[1].ID}}}
		},
		"unique fulltext": func(s *c.Schema) {
			s.Indexes = []c.Index{{ID: c.NewID(), Type: "fulltext", Unique: true, FieldIDs: []string{s.Properties[0].ID}}}
		},
		"multi-column fulltext": func(s *c.Schema) {
			s.Properties[1].DataType = "text"
			s.Indexes = []c.Index{{ID: c.NewID(), Type: "fulltext", FieldIDs: []string{s.Properties[0].ID, s.Properties[1].ID}}}
		},
		"unknown index type": func(s *c.Schema) {
			s.Indexes = []c.Index{{ID: c.NewID(), Type: "gin", FieldIDs: []string{s.Properties[0].ID}}}
		},
		"unbound index": func(s *c.Schema) { s.Indexes = []c.Index{{ID: c.NewID(), FieldIDs: []string{s.Properties[0].Name}}} },
		"stored calculation": func(s *c.Schema) {
			id := s.Properties[1].ID
			s.Properties = append(s.Properties, c.Property{ID: c.NewID(), Name: "计算", DataType: "decimal", Precision: 20, ReadOnly: true, Nullable: true,
				Calculation: &c.Calculation{Strategy: "stored_sync", Expression: c.CalculationExpression{Op: "add", Args: []c.CalculationField{{FieldID: id}, {FieldID: id}}}}})
		},
	} {
		t.Run("schema/"+name, func(t *testing.T) {
			d := pgDDLTestSchema()
			change(d.Schema)
			reject(t, d)
		})
	}
	for name, change := range map[string]func(*c.Link){
		"no mapping": func(l *c.Link) { l.StorageBinding = nil },
		"external": func(l *c.Link) {
			l.StorageBinding = &c.LinkStorageBinding{Mode: "junction", DataSourceID: c.NewID(), Table: "edges", SourceColumn: "src", TargetColumn: "dst"}
		},
		"mixed mapping":               func(l *c.Link) { l.StorageBinding.Table = "edges" },
		"owner without composition":   func(l *c.Link) { l.RequiredOwner = true },
		"composition many to many":    func(l *c.Link) { l.Cardinality, l.Composition = "N:M", true },
		"cascade without composition": func(l *c.Link) { l.CascadeDeleteParts = true },
		"delete action":               func(l *c.Link) { l.OnDelete = "cascade" },
		"cardinality":                 func(l *c.Link) { l.Cardinality = "other" },
		"temporal order":              func(l *c.Link) { l.Ordered, l.Temporal = true, true },
		"unscoped context":            func(l *c.Link) { l.ContextSchemaID = c.NewID() },
	} {
		t.Run("link/"+name, func(t *testing.T) {
			d := pgDDLTestLink("1:N")
			change(d.Link)
			reject(t, d)
		})
	}
}
