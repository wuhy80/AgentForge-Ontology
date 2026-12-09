package integration_test

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

// The caller keeps its own copy of the binding, without registering a saved query.
func exerciseExternalBinding(client *publicSecurityHTTP, metaURL string, current c.CurrentDefinition, check func(state string)) {
	client.t.Helper()
	path := metaURL + "/metadata/definitions/" + current.Definition.ID
	match := map[string]string{"If-Match": `"` + current.ETag + `"`}
	check("active")
	client.request("POST", path+"/disable", nil, match, 200, nil)
	check("disabled")
	client.request("POST", path+"/restore", nil, match, 200, nil)
	check("active")
	client.request("POST", path+"/disable", nil, match, 200, nil)
	client.request("DELETE", path, nil, match, 204, nil)
	check("deleted")
}

func verifyExternalWriteDeclarations(t *testing.T, client *publicSecurityHTTP, metaURL, execURL string, started <-chan struct{}, publish func(c.Definition) c.CurrentDefinition) {
	t.Helper()
	fn := publish(c.Definition{Kind: c.KindFunction, Name: "外部写入函数声明", Function: &c.Callable{SideEffects: "externalWrite", ArtifactRef: "fixture"}})
	fnPath := metaURL + "/metadata/definitions/" + fn.Definition.ID
	fnMatch := map[string]string{"If-Match": `"` + fn.ETag + `"`}
	client.request("GET", fnPath+"/disable-preview", nil, fnMatch, 200, nil)
	action := publish(c.Definition{Kind: c.KindAction, Name: "外部写入动作声明", Action: &c.Callable{SideEffects: "externalWrite", FunctionID: fn.Definition.ID}})
	for _, current := range []c.CurrentDefinition{action, fn} {
		exerciseExternalBinding(client, metaURL, current, func(state string) {
			want := 404
			if state == "active" {
				want = 422
			}
			client.request("POST", execURL+"/execution/invocations", c.InvocationRequest{DefinitionID: current.Definition.ID, Input: map[string]json.RawMessage{}},
				map[string]string{"Idempotency-Key": c.NewID()}, want, nil)
			if current.Definition.Kind == c.KindAction && state != "deleted" {
				var blocked c.Error
				client.request("POST", fnPath+"/disable", nil, fnMatch, 409, &blocked)
				if blocked.Code != "definition_in_use" {
					t.Fatalf("bound implementation: unexpected blocker %s", blocked.Code)
				}
			}
			select {
			case <-started:
				t.Fatal("external write declaration entered the runner")
			default:
			}
		})
	}
}

func verifyLegacyWriteDeclarations(t *testing.T, client *publicSecurityHTTP, db *sql.DB, tenant, category, group, metaURL, execURL string) {
	t.Helper()
	var capabilities struct {
		LegacyWriteDeclarationLifecycle bool
		DisabledCallableDelete          bool
	}
	client.request("GET", metaURL+"/metadata/capabilities", nil, nil, 200, &capabilities)
	if !capabilities.LegacyWriteDeclarationLifecycle || !capabilities.DisabledCallableDelete {
		t.Fatal("workbench cannot discover legacy write declaration management")
	}
	for _, kind := range []c.Kind{c.KindAction, c.KindFunction} {
		d := c.Definition{TenantID: tenant, CategoryID: category, GroupID: group, Kind: kind, Name: "旧写入声明" + string(kind)}
		body := &c.Callable{SideEffects: "dataWrite"}
		if kind == c.KindAction {
			d.Action = body
		} else {
			d.Function = body
		}
		var invalid c.Error
		client.request("POST", metaURL+"/metadata/definitions", d, nil, 422, &invalid)
		if invalid.Code != "invalid_data_write" {
			t.Fatalf("new declaration without a write scope: %s", invalid.Code)
		}
		// Seed exactly the persisted shape accepted before dataWrite scopes existed.
		d.ID = c.NewID()
		raw, err := json.Marshal(d)
		if err != nil {
			t.Fatal(err)
		}
		hash := sha256.Sum256(raw)
		etag := hex.EncodeToString(hash[:])
		if _, err := db.Exec(`INSERT INTO af_meta_definitions (id,tenant_id,category_id,group_id,kind,name,name_key,current_json,current_digest,status)
			VALUES (?,?,?,?,?,?,?,?,?,'active')`, d.ID, tenant, category, group, kind, d.Name, d.Name, string(raw), etag); err != nil {
			t.Fatal(err)
		}
		var current c.CurrentDefinition
		path := metaURL + "/metadata/definitions/" + d.ID
		client.request("GET", path, nil, nil, 200, &current)
		if current.ETag != etag || current.Definition.ID != d.ID {
			t.Fatal("legacy definition not loaded with original identity")
		}
		exerciseExternalBinding(client, metaURL, current, func(state string) {
			want := 404
			if state == "active" {
				want = 422
			}
			client.request("POST", execURL+"/execution/invocations", c.InvocationRequest{DefinitionID: d.ID, Input: map[string]json.RawMessage{}},
				map[string]string{"Idempotency-Key": c.NewID()}, want, nil)
		})
		client.request("POST", path+"/restore", nil, map[string]string{"If-Match": `"` + etag + `"`}, 404, nil)
	}
}

func verifyExternalQueryBinding(t *testing.T, client *publicSecurityHTTP, metaURL, dataURL string, publish func(c.Definition) c.CurrentDefinition) {
	t.Helper()
	var otherCategory, otherGroup c.Organization
	client.request("POST", metaURL+"/metadata/categories", map[string]string{"name": "同名绑定核对"}, nil, 201, &otherCategory)
	client.request("POST", metaURL+"/metadata/groups", map[string]string{"name": "对照组", "categoryId": otherCategory.ID}, nil, 201, &otherGroup)
	schema := func(name, category, group string) c.CurrentDefinition {
		return publish(c.Definition{Kind: c.KindSchema, Name: name, CategoryID: category, GroupID: group, Schema: &c.Schema{
			Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{{Name: "标题", DataType: "string"}},
		}})
	}
	origin := schema("导航起点", "", "")
	target := schema("外部绑定目标", "", "")
	other := schema(target.Definition.Name, otherCategory.ID, otherGroup.ID)
	addRecord := func(model c.CurrentDefinition) c.Instance {
		var row c.Instance
		client.request("POST", dataURL+"/data/schemas/"+model.Definition.ID+"/instances", c.WriteRequest{IdempotencyKey: c.NewID(),
			Values: map[string]json.RawMessage{model.Definition.Schema.Properties[0].ID: json.RawMessage(`"example"`)}}, nil, 201, &row)
		return row
	}
	anchor, otherRecord := addRecord(origin), addRecord(other)
	link := func(model c.CurrentDefinition) c.CurrentDefinition {
		return publish(c.Definition{Kind: c.KindLink, Name: "外部绑定路径", CategoryID: model.Definition.CategoryID, GroupID: model.Definition.GroupID,
			Link: &c.Link{SourceSchemaID: origin.Definition.ID, TargetSchemaID: model.Definition.ID, ForwardName: "指向", ReverseName: "来自",
				Cardinality: "N:M", OnDelete: "restrict", StorageBinding: &c.LinkStorageBinding{Mode: "managed"}},
		})
	}
	oldLink, otherLink := link(target), link(other)
	client.request("POST", dataURL+"/data/links/"+otherLink.Definition.ID+"/instances", c.LinkWriteRequest{SourceID: anchor.ID, TargetID: otherRecord.ID}, nil, 201, nil)
	queryPath := dataURL + "/data/query"
	bind := func(query c.QuerySpec) c.QuerySpec {
		var binding c.QueryBinding
		client.request("POST", queryPath+"/bind", query, nil, 200, &binding)
		return binding.Query
	}
	base := bind(c.QuerySpec{From: c.Source{Category: "模型演进", Schema: target.Definition.Name}, Select: []string{"标题"}, Page: c.Page{Limit: 1}})
	if base.From != (c.Source{SchemaID: target.Definition.ID}) || len(base.Select) != 1 || base.Select[0] != target.Definition.Schema.Properties[0].ID {
		t.Fatal("external binding did not retain the target and field IDs")
	}
	related := base
	related.Relation = &c.RelationFilter{LinkID: oldLink.Definition.ID, Direction: "in", Operator: "exists"}
	rows := base
	rows.Rows = &c.RowQuery{Nodes: []c.RowQueryNode{{ID: "n0", Alias: "目标", SchemaID: target.Definition.ID}, {ID: "n1", Alias: "起点", SchemaID: origin.Definition.ID}},
		Joins: []c.RowQueryJoin{{From: "n0", To: "n1", LinkID: oldLink.Definition.ID, Direction: "in"}}}
	rows.Select = []string{"n0." + base.Select[0]}
	via := base
	via.Via = &c.LinkTraversal{LinkID: oldLink.Definition.ID, Direction: "out", InstanceID: anchor.ID}
	related, rows = bind(related), bind(rows)
	sdk := startDataSetSDKScenario(t, client, client.client, dataURL, "external-bind", map[string]any{
		"base": base, "related": related, "rows": rows,
	})
	verify := func(query c.QuerySpec, state string) {
		t.Helper()
		paths := []string{queryPath}
		if query.Via == nil {
			paths = append(paths, queryPath+"/bind")
		}
		for _, path := range paths {
			if state == "active" {
				if path == queryPath {
					var result c.QueryResult
					client.request("POST", path, query, nil, 200, &result)
					if len(result.Data) != 0 || len(result.Rows) != 0 {
						t.Fatal("external binding read a different target")
					}
				} else {
					bind(query)
				}
				continue
			}
			status, code := 409, "definition_unavailable"
			if state == "deleted" {
				status, code = 404, "not_found"
			}
			var failure c.Error
			client.request("POST", path, query, nil, status, &failure)
			if failure.Code != code {
				t.Fatalf("external binding at %s returned %s, want %s", path, failure.Code, code)
			}
		}
	}
	exerciseExternalBinding(client, metaURL, oldLink, func(state string) {
		for _, query := range []c.QuerySpec{via, related, rows} {
			verify(query, state)
		}
		sdk.stage("external-link", map[string]any{"state": state})
	})
	exerciseExternalBinding(client, metaURL, target, func(state string) {
		verify(base, state)
		sdk.stage("external-model", map[string]any{"state": state})
	})
	otherVia := c.QuerySpec{From: c.Source{SchemaID: other.Definition.ID}, Select: []string{other.Definition.Schema.Properties[0].ID},
		Via: &c.LinkTraversal{LinkID: otherLink.Definition.ID, Direction: "out", InstanceID: anchor.ID}, Page: c.Page{Limit: 1}}
	var result c.QueryResult
	client.request("POST", queryPath, otherVia, nil, 200, &result)
	if len(result.Data) != 1 || result.Data[0].ID != otherRecord.ID {
		t.Fatal("the independent same-name binding lost its record")
	}
}

func verifyExternalInvocationBinding(t *testing.T, client *publicSecurityHTTP, metaURL, executionURL string, started <-chan struct{}, publish func(c.Definition) c.CurrentDefinition) {
	t.Helper()
	function := publish(c.Definition{Kind: c.KindFunction, Name: "外部调用函数", Function: &c.Callable{
		SideEffects: "none", Runtime: &c.ScriptRuntime{Language: "python", Entrypoint: "main", TimeoutSeconds: 5, Source: "def main(inputs):\n    return {}\n"},
	}})
	action := publish(c.Definition{Kind: c.KindAction, Name: "外部调用动作", Action: &c.Callable{SideEffects: "none", FunctionID: function.Definition.ID}})
	for _, current := range []c.CurrentDefinition{action, function} {
		request := c.InvocationRequest{DefinitionID: current.Definition.ID, Input: map[string]json.RawMessage{}}
		path := executionURL + "/execution/invocations"
		originalKey := map[string]string{"Idempotency-Key": c.NewID()}
		var first c.Invocation
		exerciseExternalBinding(client, metaURL, current, func(state string) {
			if state == "active" {
				key := originalKey
				if first.ID != "" {
					key = map[string]string{"Idempotency-Key": c.NewID()}
				}
				var result c.Invocation
				client.request("POST", path, request, key, 201, &result)
				if result.DefinitionID != current.Definition.ID || result.Kind != current.Definition.Kind || result.ID == "" || result.Status != "succeeded" {
					t.Fatal("invocation did not run the bound definition")
				}
				select {
				case <-started:
				default:
					t.Fatal("successful invocation did not enter the runner")
				}
				if first.ID == "" {
					first = result
				}
				var replay, read c.Invocation
				client.request("POST", path, request, originalKey, 200, &replay)
				client.request("GET", path+"/"+first.ID, nil, nil, 200, &read)
				if replay.ID != first.ID || read.ID != first.ID || replay.Status != "succeeded" || read.Status != "succeeded" {
					t.Fatal("old invocation result was not preserved across restoration")
				}
			} else {
				for _, key := range []map[string]string{{"Idempotency-Key": c.NewID()}, originalKey} {
					var failure c.Error
					client.request("POST", path, request, key, 404, &failure)
					if failure.Code != "not_found" {
						t.Fatalf("unexpected %s invocation error: %s", state, failure.Code)
					}
				}
				client.request("GET", path+"/"+first.ID, nil, nil, 404, nil)
			}
			select {
			case <-started:
				t.Fatal("unavailable or replayed invocation started a runner")
			default:
			}
		})
	}
}
