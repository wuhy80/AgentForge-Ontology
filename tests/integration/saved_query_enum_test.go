package integration_test

import (
	"context"
	"database/sql"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func verifySavedQueryEnumAdmission(t *testing.T, ctx context.Context, client *publicSecurityHTTP, metadataDB, dataDB *sql.DB, metadataURL, dataURL, tenant string, publish func(c.Definition) c.CurrentDefinition) {
	enum := publish(c.Definition{Kind: c.KindEnum, Name: "模板参数选项", Enum: &c.Enum{Values: []c.EnumValue{{Code: "a", Label: "甲"}}}})
	free := publish(c.Definition{Kind: c.KindEnum, Name: "独立选项", Enum: &c.Enum{Values: []c.EnumValue{{Code: "b", Label: "乙"}}}})
	state, from, to := c.NewID(), c.NewID(), c.NewID()
	model := publish(c.Definition{Kind: c.KindSchema, Name: "模板参数模型", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{
		{ID: state, Name: "选项", DataType: "string", EnumID: enum.Definition.ID},
		{ID: from, Name: "说明", DataType: "string"}, {ID: to, Name: "新说明", DataType: "string"},
	}}})
	collection := dataURL + "/data/saved-queries"
	input := c.SavedQueryInput{Name: "枚举参数查询", Source: c.SavedQuerySource{Kind: "visual"}, Query: c.QuerySpec{
		From: c.Source{SchemaID: model.Definition.ID}, Select: []string{from}, Where: &c.Expression{Op: "eq", Field: state, Parameter: "choice"}, Page: c.Page{Limit: 1},
	}, Parameters: []c.SavedQueryParameter{{Name: "choice", DataType: "string", EnumID: enum.Definition.ID}}}
	var saved c.SavedQuery
	client.request("POST", collection, input, nil, 201, &saved)
	path := collection + "/" + saved.ID
	match := map[string]string{"If-Match": `"` + saved.ETag + `"`}
	batch := c.SavedQueryReplacementBatch{SchemaID: model.Definition.ID, FromFieldID: from, ToFieldID: to, Items: []c.SavedQueryReplacementItem{{ID: saved.ID, ETag: saved.ETag}}}
	lockRow := func(db *sql.DB, query string, id string) *sql.Tx {
		t.Helper()
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Rollback() })
		var one int
		if err = tx.QueryRowContext(ctx, query, tenant, id).Scan(&one); err != nil {
			t.Fatal(err)
		}
		return tx
	}
	enumLock := lockRow(metadataDB, "SELECT 1 FROM af_meta_definitions WHERE tenant_id=? AND id=? FOR UPDATE", enum.Definition.ID)
	input.Name = "并发保存"
	for _, op := range []struct {
		method, route string
		headers       map[string]string
		body          any
	}{{"POST", collection, nil, input}, {"PUT", path, match, input}, {"POST", collection + "/replace-fields", nil, batch}} {
		var failure c.Error
		client.request(op.method, op.route, op.body, op.headers, 409, &failure)
		if failure.Code != "enum_admission_busy" {
			t.Fatalf("expected locked Enum to reject %s: %s", op.method, failure.Code)
		}
	}
	if err := enumLock.Rollback(); err != nil {
		t.Fatal(err)
	}
	var page c.SavedQueryPage
	client.request("GET", collection, nil, nil, 200, &page)
	if len(page.Data) != 1 || page.Data[0].ETag != saved.ETag || page.Data[0].Name != saved.Name {
		t.Fatal("failed enum admission changed a template")
	}
	client.request("POST", collection+"/replace-fields", batch, nil, 200, &page)
	if len(page.Data) != 1 || page.Data[0].ETag == saved.ETag {
		t.Fatal("replacement retry failed")
	}
	match["If-Match"] = `"` + page.Data[0].ETag + `"`
	fpath := metadataURL + "/metadata/definitions/" + free.Definition.ID
	fmatch := map[string]string{"If-Match": `"` + free.ETag + `"`}
	client.request("GET", fpath+"/disable-preview", nil, fmatch, 200, nil)
	// Simulate an existing template being updated. Preview still reads committed
	// state. Final checks must return promptly although they hold the Enum row.
	templateLock := lockRow(dataDB, "SELECT 1 FROM af_data_saved_queries WHERE tenant_id=? AND id=? FOR UPDATE", saved.ID)
	client.request("GET", fpath+"/disable-preview", nil, fmatch, 200, nil)
	var failure c.Error
	client.request("POST", fpath+"/disable", nil, fmatch, 409, &failure)
	if failure.Code != "saved_query_admission_busy" {
		t.Fatalf("unresolved template update: %s", failure.Code)
	}
	if err := templateLock.Rollback(); err != nil {
		t.Fatal(err)
	}
	// An inserted row has no committed version. Use a separate Enum so the
	// test reaches Data's direct reference check independently of a Schema.
	pending, err := dataDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer pending.Rollback()
	lateID := c.NewID()
	if _, err := pending.ExecContext(ctx, `INSERT INTO af_data_saved_queries
		(tenant_id,user_id,id,name,name_key,template_json,etag,created_at,updated_at)
		SELECT tenant_id,user_id,?,'late','late',JSON_SET(template_json,'$.name','late','$.parameters[0].enumId',?),etag,created_at,updated_at
		FROM af_data_saved_queries WHERE tenant_id=? AND id=?`, lateID, free.Definition.ID, tenant, saved.ID); err != nil {
		t.Fatal(err)
	}
	client.request("GET", fpath+"/disable-preview", nil, fmatch, 200, nil)
	client.request("POST", fpath+"/disable", nil, fmatch, 409, &failure)
	if failure.Code != "saved_query_admission_busy" {
		t.Fatalf("unresolved template insert: %s", failure.Code)
	}
	if err := pending.Commit(); err != nil {
		t.Fatal(err)
	}
	client.request("POST", fpath+"/disable", nil, fmatch, 409, &failure)
	if failure.Code != "definition_saved_query_in_use" {
		t.Fatalf("committed template missed: %s", failure.Code)
	}
	client.request("DELETE", collection+"/"+lateID, nil, match, 204, nil)
	client.request("POST", fpath+"/disable", nil, fmatch, 200, nil)
	templateLock = lockRow(dataDB, "SELECT 1 FROM af_data_saved_queries WHERE tenant_id=? AND id=? FOR UPDATE", saved.ID)
	client.request("DELETE", fpath, nil, fmatch, 409, &failure)
	if failure.Code != "saved_query_admission_busy" {
		t.Fatalf("delete ignored template update: %s", failure.Code)
	}
	if err := templateLock.Rollback(); err != nil {
		t.Fatal(err)
	}
	client.request("DELETE", fpath, nil, fmatch, 204, nil)
	client.request("DELETE", path, nil, match, 204, nil)
}
