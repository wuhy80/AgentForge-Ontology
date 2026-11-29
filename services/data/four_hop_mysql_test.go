package data

import (
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestMySQLFourHopMiddleRoleAuthorization(t *testing.T) {
	f := newMappedIntegrationFixture(t, "mysql", sourceIntegrationDSN("mysql", "MYSQL_TEST_DSN"))
	models := make([]c.Definition, 5)
	records := make([][]string, 5)
	path := &c.RowQuery{}
	for i, name := range []string{"工厂", "产线", "工位", "设备", "传感器"} {
		field := c.Property{ID: c.NewID(), Name: "范围", DataType: "string"}
		model := c.Definition{ID: c.NewID(), TenantID: f.tenant, CategoryID: c.NewID(), GroupID: c.NewID(), Kind: c.KindSchema, Name: name,
			Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{field}}}
		publishRowDefinition(t, f, model)
		models[i] = model
		table := quote(tableName(model.ID))
		t.Cleanup(func() { _, _ = f.engine.DB().Exec("DROP TABLE IF EXISTS " + table) })
		path.Nodes = append(path.Nodes, c.RowQueryNode{ID: []string{"n0", "n1", "n2", "n3", "n4"}[i], SchemaID: model.ID, Alias: name})
		for _, value := range []string{"visible", "alternate", "hidden"} {
			id := c.NewID()
			if _, err := f.engine.DB().ExecContext(f.ctx, "INSERT INTO "+table+
				" (tenant_id,id,etag,"+quote(columnName(field.ID))+") VALUES (?,?,?,?)", f.tenant, id, c.NewID(), value); err != nil {
				t.Fatal(err)
			}
			records[i] = append(records[i], id)
		}
	}
	for i, pairs := range [][][2]int{
		{{0, 0}}, {{0, 0}, {0, 1}, {0, 2}}, {{0, 0}, {1, 0}, {2, 1}}, {{0, 0}, {1, 1}},
	} {
		link := c.Definition{ID: c.NewID(), TenantID: f.tenant, Kind: c.KindLink, Name: models[i].Name + models[i+1].Name,
			Link: &c.Link{SourceSchemaID: models[i].ID, TargetSchemaID: models[i+1].ID, ForwardName: "下级", ReverseName: "上级",
				Cardinality: "N:M", OnDelete: "restrict", StorageBinding: &c.LinkStorageBinding{Mode: "managed"}}}
		publishRowDefinition(t, f, link)
		table := quote(linkTableName(link.ID))
		t.Cleanup(func() { _, _ = f.engine.DB().Exec("DROP TABLE IF EXISTS " + table) })
		path.Joins = append(path.Joins, c.RowQueryJoin{LinkID: link.ID, From: path.Nodes[i].ID, To: path.Nodes[i+1].ID, Direction: "out"})
		for _, pair := range pairs {
			if _, err := f.engine.DB().ExecContext(f.ctx, "INSERT INTO "+table+
				" (tenant_id,id,source_id,target_id,etag) VALUES (?,?,?,?,?)", f.tenant, c.NewID(), records[i][pair[0]], records[i+1][pair[1]], c.NewID()); err != nil {
				t.Fatal(err)
			}
		}
	}
	q := c.QuerySpec{From: c.Source{SchemaID: models[0].ID}, Rows: path,
		Select: []string{"n4." + models[4].Schema.Properties[0].ID}, Page: c.Page{Limit: 1}}
	count := q
	count.Select = nil
	count.Aggregate = &c.AggregateQuery{Measures: []c.AggregateMeasure{
		{ID: "mPaths", Op: "count"}, {ID: "mTargets", Op: "countDistinct", Field: "n4"},
	}}
	assertCount := func(paths, targets string) {
		t.Helper()
		result := f.query(count, 200)
		if len(result.AggregateRows) != 1 || string(result.AggregateRows[0].Values["mPaths"]) != paths ||
			string(result.AggregateRows[0].Values["mTargets"]) != targets {
			t.Fatalf("unexpected four-hop counts: %+v", result.AggregateRows)
		}
	}
	assertCount(`"3"`, `"2"`)
	oldPage := f.query(q, 200)
	if oldPage.NextCursor == "" {
		t.Fatal("expected cursor before policy change")
	}
	f.authorize = func(request c.AuthorizationRequest) c.Decision {
		decision := f.decision
		if request.ResourceID == models[2].ID && request.Operation == "instance.query" {
			decision.State = "middle-role-filtered"
			decision.RowFilter = &c.Expression{Op: "ne", Field: models[2].Schema.Properties[0].ID, Value: raw("hidden")}
		}
		return decision
	}
	stale := q
	stale.Page.Cursor = oldPage.NextCursor
	f.query(stale, 422)
	rows := allRowPages(t, f, q)
	if len(rows) != 2 {
		t.Fatalf("expected two authorized paths, got %d", len(rows))
	}
	for _, row := range rows {
		if len(row.Entities) != 5 || row.Entities[2].InstanceID == records[2][2] || row.Entities[4].InstanceID != records[4][0] {
			t.Fatalf("unexpected authorized path: %+v", row.Entities)
		}
	}
	assertCount(`"2"`, `"1"`)
}
