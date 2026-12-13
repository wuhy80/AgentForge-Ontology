package integration_test

import (
	"encoding/json"
	"strconv"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func verifySchemaFamilyAbstract(t *testing.T, faults *familyReceiptTransport, admin *publicSecurityHTTP, meta, base string, publish func(c.Definition) c.CurrentDefinition) {
	t.Helper()
	field := c.NewID()
	root := publish(c.Definition{Kind: c.KindSchema, Name: "抽象转换根", Schema: &c.Schema{Abstract: true, Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{{ID: field, Name: "内容", DataType: "string", Nullable: true}}}})
	child := publish(c.Definition{Kind: c.KindSchema, Name: "抽象转换子", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", BaseSchemaRef: &c.SchemaReference{ID: root.Definition.ID}}})
	grand := publish(c.Definition{Kind: c.KindSchema, Name: "抽象转换孙", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", BaseSchemaRef: &c.SchemaReference{ID: child.Definition.ID}}})
	rows := map[string]c.Instance{}
	for _, model := range []c.CurrentDefinition{child, grand} {
		var row c.Instance
		admin.request("POST", base+"/data/schemas/"+model.Definition.ID+"/instances", c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{field: raw("后代值保持🙂")}}, nil, 201, &row)
		rows[model.Definition.ID] = row
	}
	query := c.QuerySpec{From: c.Source{SchemaID: root.Definition.ID}, IncludeSubtypes: true, Select: []string{field}, Page: c.Page{Limit: 1}}
	var oldPage c.QueryResult
	admin.request("POST", base+"/data/query", query, nil, 200, &oldPage)
	if !oldPage.HasMore {
		t.Fatal("abstract fixture needs a continuation")
	}
	path := meta + "/metadata/definitions/" + root.Definition.ID
	candidate := root.Definition
	schema := *root.Definition.Schema
	schema.Abstract = false
	candidate.Schema = &schema
	headers := admin.request("PUT", path+"/draft", candidate, map[string]string{"If-Match": strconv.Quote(root.ETag)}, 200, nil)
	match := map[string]string{"If-Match": headers.Get("ETag")}
	admin.request("POST", path+"/publish", nil, match, 422, nil)
	var preview c.SchemaFamilyPreview
	admin.request("POST", path+"/family-preview", nil, match, 200, &preview)
	if preview.ChangeKind != c.SchemaFamilyAbstractV1 || len(preview.Members) != 3 {
		t.Fatal("abstract change missed coordinated family")
	}
	for _, member := range preview.Members {
		if len(member.Statements) != 0 {
			t.Fatal("abstract conversion planned physical writes")
		}
	}
	faults.losePrepare.Store(true)
	var interrupted struct {
		Publication c.SchemaFamilyPublication `json:"publication"`
	}
	admin.request("POST", path+"/family-publish", c.SchemaFamilyPublishRequest{PlanETag: preview.ETag}, match, 503, &interrupted)
	if interrupted.Publication.ID == "" {
		t.Fatal("abstract conversion lost recovery identity")
	}
	var current c.CurrentDefinition
	admin.request("GET", path, nil, nil, 200, &current)
	if !current.Definition.Schema.Abstract {
		t.Fatal("abstract current switched before preparation acknowledgement")
	}
	op := meta + "/metadata/schema-family-publications/" + interrupted.Publication.ID + "/resume"
	opMatch := map[string]string{"If-Match": strconv.Quote(preview.ETag)}
	admin.request("POST", op, nil, opMatch, 200, nil)
	admin.request("POST", op, nil, opMatch, 200, nil)
	current = c.CurrentDefinition{}
	admin.request("GET", path, nil, nil, 200, &current)
	if current.Definition.Schema.Abstract {
		t.Fatal("root did not become concrete")
	}
	query.Page.Cursor = oldPage.NextCursor
	admin.request("POST", base+"/data/query", query, nil, 422, nil)
	var direct c.Instance
	admin.request("POST", base+"/data/schemas/"+root.Definition.ID+"/instances", c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{field: raw("直接记录")}}, nil, 201, &direct)
	schema = *current.Definition.Schema
	schema.Abstract = true
	candidate = current.Definition
	candidate.Schema = &schema
	headers = admin.request("PUT", path+"/draft", candidate, map[string]string{"If-Match": strconv.Quote(current.ETag)}, 200, nil)
	match = map[string]string{"If-Match": headers.Get("ETag")}
	admin.request("POST", path+"/family-preview", nil, match, 422, nil)
	var preserved c.Instance
	admin.request("GET", base+"/data/schemas/"+root.Definition.ID+"/instances/"+direct.ID, nil, nil, 200, &preserved)
	if preserved.ETag != direct.ETag || string(preserved.Values[field]) != string(direct.Values[field]) {
		t.Fatal("rejected abstract conversion changed a direct instance")
	}
	admin.request("DELETE", base+"/data/schemas/"+root.Definition.ID+"/instances/"+direct.ID, nil, map[string]string{"If-Match": strconv.Quote(direct.ETag)}, 204, nil)
	admin.request("POST", path+"/family-preview", nil, match, 200, &preview)
	faults.loseActivate.Store(true)
	admin.request("POST", path+"/family-publish", c.SchemaFamilyPublishRequest{PlanETag: preview.ETag}, match, 503, &interrupted)
	op = meta + "/metadata/schema-family-publications/" + interrupted.Publication.ID + "/resume"
	opMatch = map[string]string{"If-Match": strconv.Quote(preview.ETag)}
	admin.request("POST", op, nil, opMatch, 200, nil)
	admin.request("POST", op, nil, opMatch, 200, nil)
	admin.request("GET", path, nil, nil, 200, &current)
	if !current.Definition.Schema.Abstract {
		t.Fatal("root did not become abstract after explicit deletion")
	}
	admin.request("POST", base+"/data/schemas/"+root.Definition.ID+"/instances", c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{field: raw("禁止直接记录")}}, nil, 422, nil)
	for schema, before := range rows {
		var row c.Instance
		admin.request("GET", base+"/data/schemas/"+schema+"/instances/"+before.ID, nil, nil, 200, &row)
		if row.ETag != before.ETag || string(row.Values[field]) != string(before.Values[field]) {
			t.Fatal("abstract roundtrip changed descendant record or ETag")
		}
		var model c.CurrentDefinition
		admin.request("GET", meta+"/metadata/definitions/"+schema, nil, nil, 200, &model)
		if model.Definition.Schema.Abstract {
			t.Fatal("root flag propagated to concrete descendant")
		}
	}
	query.Page.Cursor = ""
	query.Page.Limit = 10
	var final c.QueryResult
	admin.request("POST", base+"/data/query", query, nil, 200, &final)
	if len(final.Data) != 2 {
		t.Fatal("abstract roundtrip changed global concrete query rows")
	}
}
