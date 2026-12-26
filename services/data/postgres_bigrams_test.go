package data

import (
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestPostgreSQLFulltextBigrams(t *testing.T) {
	f := newPGFulltextFixture(t)
	ctx := t.Context()
	db := f.engine.DB()
	var ok bool
	err := db.QueryRowContext(ctx, `SELECT public.af_data_bigrams(NULL) IS NULL
 AND public.af_data_bigrams('')=ARRAY[]::text[]
 AND public.af_data_bigrams('字')=ARRAY[]::text[]
 AND public.af_data_bigrams('汉𠀀汉𠀀')=ARRAY['汉𠀀','𠀀汉']
 AND public.af_data_bigrams('AaA')=ARRAY['Aa','aA']
 AND public.af_data_bigrams(repeat('知识',8192))=ARRAY['知识','识知']`).Scan(&ok)
	if err != nil || !ok {
		t.Fatalf("unexpected Unicode bigrams: %T", err)
	}
	m := f.model(c.NewID(), "分词核对")
	m.Schema.Indexes = append(m.Schema.Indexes, c.Index{ID: c.NewID(), Name: "标题全文", Type: "fulltext", FieldIDs: []string{m.title}})
	f.publishModel(m.Definition, "")
	spec, err := postgresManagedTable(m.Definition)
	if err != nil {
		t.Fatal(err)
	}
	table := "public." + pgManagedIdent(spec.name)
	if _, err = db.ExecContext(ctx, "INSERT INTO "+table+" (tenant_id,id,etag,"+pgManagedIdent(columnName(m.title))+","+pgManagedIdent(columnName(m.body))+") SELECT $1,i::text,'x','普通标题','普通正文' FROM generate_series(1,1000) i", f.tenant); err != nil {
		t.Fatalf("seed rows: %T", err)
	}
	if _, err = db.ExecContext(ctx, "VACUUM ANALYZE "+table); err != nil {
		t.Fatalf("analyze: %T", err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	// Check eligibility of the exact production predicate. The planner is free
	// to prefer a sequential or ordered primary-key scan on small real tables.
	for _, setting := range []string{"SET LOCAL enable_seqscan=off", "SET LOCAL enable_indexscan=off"} {
		if _, err = tx.ExecContext(ctx, setting); err != nil {
			t.Fatal(err)
		}
	}
	for _, field := range m.Schema.Properties[:2] {
		model := searchModel{current: c.CurrentDefinition{Definition: m.Definition}, fields: []c.Property{field}}
		statement, args, err := compilePostgresSearch(model, f.tenant, []string{"知识图谱", "知识"}, "", 26)
		if err != nil {
			t.Fatal(err)
		}
		var plan string
		if err = tx.QueryRowContext(ctx, "EXPLAIN (FORMAT JSON) "+statement, args...).Scan(&plan); err != nil {
			t.Fatalf("explain: %T", err)
		}
		found := false
		for _, ix := range spec.indexes {
			if ix.fulltext && ix.columns[0] == columnName(field.ID) && strings.Contains(plan, ix.name) {
				found = true
			}
		}
		if !found || !strings.Contains(plan, "Bitmap Index Scan") {
			t.Fatalf("GIN index not used for %s", field.DataType)
		}
	}
}

func TestPostgreSQLFulltextDiscovery(t *testing.T) {
	f := newPGFulltextFixture(t)
	m := f.model(c.NewID(), "授权目录")
	decision := c.Decision{Allow: true, ReadFields: []string{m.title, m.body}}
	model := queryContextModel(m.Definition, decision, "分类")
	if len(model.Fields) != 2 || model.Fields[0].Searchable || !model.Fields[1].Searchable || !model.Fields[1].SemanticSearchable {
		t.Fatal("unexpected field capabilities")
	}

	// Discovery uses the declaration alone. The search endpoint checks the
	// registered MySQL driver and physical ngram index when opening the source.
	h := newDataHandler(Config{Engine: f.engine})
	source := c.NewID()
	m.Schema.StorageBinding = &c.StorageBinding{DataSourceID: source, Table: "notes", IDColumn: "id", TenantColumn: "tenant"}
	for i, column := range []string{"title", "body", "secret"} {
		m.Schema.Properties[i].Mapping = &c.PropertyMapping{DataSourceID: source, Column: column}
	}
	for _, mode := range []string{"schema_2_db", "db_2_schema"} {
		m.Schema.Mode = mode
		if err := h.validateQuerySchema(m.Definition); err != nil {
			t.Fatalf("mapped fulltext discovery rejected %s: %v", mode, err)
		}
		model = queryContextModel(m.Definition, decision, "分类")
		if len(model.Fields) != 2 || model.Fields[0].Searchable || model.Fields[1].ID != m.body || !model.Fields[1].Searchable || model.Fields[1].SemanticSearchable {
			t.Fatalf("unexpected mapped field capabilities for %s", mode)
		}
	}

	m.Schema.StorageBinding = &c.StorageBinding{}
	f.setCurrent(m.Definition, "active")
	f.reject(c.SearchRequest{SchemaIDs: []string{m.ID}, Text: "知识", Limit: 1}, 422, "invalid_fulltext_index")
}
