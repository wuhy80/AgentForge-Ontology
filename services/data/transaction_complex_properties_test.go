package data

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"slices"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

func TestTransactionComplexPropertiesCapabilities(t *testing.T) {
	f := newTransactionLinkFixture(t)
	handler := NewHandler(f.h.cfg)
	get := func(path string, status int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest("GET", path, nil)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r.WithContext(platform.WithPrincipal(r.Context(), f.p)))
		if w.Code != status {
			t.Fatalf("GET %s: HTTP %d want %d", path, w.Code, status)
		}
		return w
	}
	var flags struct {
		Properties bool `json:"transactionLinkProperties"`
		Complex    bool `json:"transactionComplexLinkProperties"`
	}
	if json.Unmarshal(get("/data/capabilities", 200).Body.Bytes(), &flags) != nil || !flags.Properties || !flags.Complex {
		t.Fatal("both transaction property capabilities must be advertised")
	}

	rel := f.link.Definition.Link
	rel.Topology, rel.ContextSchemaID, rel.TargetSchemaID = "tree", f.target.Definition.ID, f.source.Definition.ID
	read, write, both := c.NewID(), c.NewID(), c.NewID()
	rel.Properties = []c.LinkProperty{
		{ID: read, Name: "说明", DataType: "string"},
		{ID: write, Name: "成本", DataType: "decimal"},
		{ID: both, Name: "数量", DataType: "int64"},
	}
	f.link.ETag = digest(f.link.Definition)
	f.definitions[f.link.Definition.ID] = f.link
	path := "/data/links/" + f.link.Definition.ID + "/write-capabilities"
	scoped := path + "?contextSchemaId=" + rel.ContextSchemaID
	allow := f.authorize
	contextRead, revokeAfterRead := true, false
	f.authorize = func(req c.AuthorizationRequest) c.Decision {
		d := allow(req)
		switch req.Operation {
		case "instance.read":
			if req.ResourceID == rel.ContextSchemaID {
				d.Allow = contextRead
				if revokeAfterRead {
					contextRead = false
				}
			}
		case "link.query":
			d.LinkPropertyScope, d.ReadFields, d.WriteFields = true, []string{read, both}, nil
		case "link.create":
			d.LinkPropertyScope, d.ReadFields, d.WriteFields = true, nil, []string{write, both}
		}
		return d
	}
	for _, invalid := range []string{
		path, path + "?contextSchemaId=" + rel.SourceSchemaID, path + "?contextSchemaId=",
		path + "?contextId=" + rel.ContextSchemaID, scoped + "&contextSchemaId=" + rel.ContextSchemaID,
	} {
		get(invalid, 422)
	}
	for _, revoke := range []bool{false, true} {
		// Deny from the start, then allow the initial check and revoke before recheck.
		contextRead, revokeAfterRead = revoke, revoke
		if denied := get(scoped, 403); bytes.Contains(denied.Body.Bytes(), []byte(both)) {
			t.Fatal("context read denial exposed property capabilities")
		}
	}
	contextRead, revokeAfterRead = true, false
	response := get(scoped, 200)
	caps := mutationDecode[c.LinkWriteCapabilities](t, response)
	if caps.ContextSchemaID != rel.ContextSchemaID ||
		caps.LinkID != f.link.Definition.ID || !caps.CanQuery || !caps.CanCreate || !caps.CanDelete ||
		!slices.Equal(caps.ReadableFields, []string{read, both}) || !slices.Equal(caps.WritableFields, []string{write, both}) ||
		!slices.Equal(caps.EditableFields, []string{both}) {
		t.Fatal("scoped capabilities lost the context or widened field access")
	}

	// An unscoped Link must not accept a caller-supplied context.
	rel.ContextSchemaID = ""
	f.link.ETag = digest(f.link.Definition)
	f.definitions[f.link.Definition.ID] = f.link
	get(scoped, 422)
	if bytes.Contains(get(path, 200).Body.Bytes(), []byte(`"contextSchemaId"`)) {
		t.Fatal("unscoped capabilities acquired a context")
	}
}

func complexPropertyTransaction(t *testing.T, feature string) (*transactionFixture, c.CurrentDefinition, c.WriteTransactionRequest) {
	t.Helper()
	f := newTransactionFixture(t)
	rel := &c.Link{
		SourceSchemaID: f.current.Definition.ID, TargetSchemaID: f.second.Definition.ID,
		ForwardName: "包含", ReverseName: "所属", Cardinality: "1:N", OnDelete: "restrict",
		StorageBinding: &c.LinkStorageBinding{Mode: "managed"},
		Properties: []c.LinkProperty{
			{ID: c.NewID(), Name: "用量", DataType: "decimal"},
			{ID: c.NewID(), Name: "确认", DataType: "boolean"},
			{ID: c.NewID(), Name: "备注", DataType: "string"},
		},
	}
	switch feature {
	case "ordered":
		rel.Ordered = true
	case "composition":
		rel.Composition = true
		t.Cleanup(func() {
			for _, table := range []string{"af_data_composition_owners", "af_data_composition_locks"} {
				if _, err := f.engine.DB().Exec("DELETE FROM "+table+" WHERE tenant_id=?", f.p.TenantID); err != nil {
					t.Error(err)
				}
			}
		})
	case "temporal":
		rel.Temporal = true
	case "tree", "dag", "context-tree", "context-dag":
		rel.TargetSchemaID = rel.SourceSchemaID
		rel.Topology = "tree"
		if feature == "dag" || feature == "context-dag" {
			rel.Topology, rel.Cardinality = "dag", "N:M"
		}
		if feature == "context-tree" || feature == "context-dag" {
			rel.ContextSchemaID = f.second.Definition.ID
		}
	default:
		t.Fatal("unknown Link feature")
	}
	link := f.publishTestLink(t, c.Definition{ID: c.NewID(), TenantID: f.p.TenantID, Kind: c.KindLink, Name: "带属性关系", Link: rel})
	body := mixedLinkRequest(f, link)
	body.Operations[1].SchemaID = rel.TargetSchemaID
	edge := &body.Links[0]
	edge.LinkETag = link.ETag
	edge.Values = map[string]json.RawMessage{
		rel.Properties[0].ID: raw("9007199254740993.123456789012"),
		rel.Properties[1].ID: raw(false),
	}
	if rel.Temporal {
		edge.ValidFrom, edge.ValidTo = "2020-01-01T00:00:00.000000Z", "2020-02-01T00:00:00.000000Z"
	}
	if rel.ContextSchemaID != "" {
		body.Operations = append(body.Operations, transactionCreate(rel.ContextSchemaID, "object-context", "CONTEXT"))
		edge.ContextRef = &c.TransactionResultReference{ClientKey: "object-context"}
	}
	return f, link, body
}

func readComplexPropertyEdge(t *testing.T, f *transactionFixture, edge c.LinkInstance) c.LinkInstance {
	t.Helper()
	path := "/data/links/" + edge.LinkID + "/instances?direction=out&limit=10&instanceId=" + edge.SourceID
	if edge.ValidFrom != "" {
		path += "&asOf=" + edge.ValidFrom
	}
	if edge.ContextID != "" {
		path += "&contextId=" + edge.ContextID
	}
	page := mutationDecode[temporalPage](t, temporalHTTP(t, f, "GET", path, nil, "", 200))
	for _, actual := range page.Data {
		if actual.ID == edge.ID {
			return actual
		}
	}
	t.Fatal("committed edge not visible in its original scope")
	return c.LinkInstance{}
}

func TestTransactionComplexPropertiesMySQL(t *testing.T) {
	for _, feature := range []string{"ordered", "composition", "temporal", "tree", "dag", "context-tree", "context-dag"} {
		t.Run(feature, func(t *testing.T) {
			f, link, body := complexPropertyTransaction(t, feature)
			rel := link.Definition.Link
			base := "/data/links/" + link.Definition.ID
			path := base + "/write-capabilities"
			if rel.ContextSchemaID != "" {
				path += "?contextSchemaId=" + rel.ContextSchemaID
			}
			caps := mutationDecode[c.LinkWriteCapabilities](t, temporalHTTP(t, f, "GET", path, nil, "", 200))
			if caps.ContextSchemaID != rel.ContextSchemaID || caps.Ordered != rel.Ordered || caps.Temporal != rel.Temporal || !caps.CanQuery || !caps.CanCreate ||
				len(caps.ReadableFields) != len(rel.Properties) || !slices.Equal(caps.WritableFields, caps.ReadableFields) {
				t.Fatal("write capabilities lost feature or property access")
			}

			// Violate the feature's own constraint after the first edge has been inserted.
			failed := body
			failed.IdempotencyKey = c.NewID()
			conflict := body.Links[0]
			conflict.ClientKey = "conflict"
			want := "link_topology_conflict"
			switch {
			case rel.Ordered:
				want = "constraint_conflict"
			case rel.Temporal:
				want = "link_interval_conflict"
			case rel.Topology != "":
				conflict.Source, conflict.Target = conflict.Target, conflict.Source
			}
			failed.Links = []c.TransactionLinkCreate{body.Links[0], conflict}
			if code := checkContextRefRollback(t, f, failed); code != want {
				t.Fatalf("unexpected rollback code %s, want %s", code, want)
			}
			if rel.Composition {
				checkComplexPropertyOwners(t, f, link, 0)
			}

			if rel.Ordered {
				body.Operations = append(body.Operations, transactionCreate(rel.TargetSchemaID, "last", "LAST"))
				last := body.Links[0]
				last.ClientKey, last.Target.ClientKey, last.Values = "edge-last", "last", nil
				body.Links = append(body.Links, last)
			}
			got := f.transaction(body, false, 200)
			if !got.Committed || got.Replayed || len(got.Results) != len(body.Operations) || len(got.LinkResults) != len(body.Links) {
				t.Fatalf("combined property write failed: %+v", got.Error)
			}
			edge := got.LinkResults[0].Instance
			if edge.Values != nil || edge.SourceID != got.Results[0].ID || edge.TargetID != got.Results[1].ID ||
				edge.ValidFrom != body.Links[0].ValidFrom || edge.ValidTo != body.Links[0].ValidTo ||
				rel.ContextSchemaID != "" && edge.ContextID != got.Results[2].ID {
				t.Fatal("receipt leaked values or lost edge scope")
			}
			checkContextRefReplay(t, f, body, got)
			actual := readComplexPropertyEdge(t, f, edge)
			if digest(actual.Values) != digest(body.Links[0].Values) {
				t.Fatal("decimal, false or unset property changed")
			}
			actual.Values = nil
			if digest(actual) != digest(edge) {
				t.Fatal("read edge identity, validity or context differs from receipt")
			}
			if rel.Ordered {
				page := mutationDecode[c.LinkOrderPage](t, temporalHTTP(t, f, "GET", base+"/order?sourceId="+edge.SourceID, nil, "", 200))
				if !page.Complete || len(page.Data) != 2 || page.Data[0].ID != edge.ID || page.Data[1].ID != got.LinkResults[1].Instance.ID ||
					digest(page.Data[0].Values) != digest(body.Links[0].Values) || len(page.Data[1].Values) != 0 {
					t.Fatal("ordered append lost position or copied values to the unset edge")
				}
			}
			if rel.Composition {
				checkComplexPropertyOwners(t, f, link, 1)
			}
		})
	}
}

func checkComplexPropertyOwners(t *testing.T, f *transactionFixture, link c.CurrentDefinition, want int) {
	t.Helper()
	var count int
	if err := f.engine.DB().QueryRow("SELECT COUNT(*) FROM af_data_composition_owners WHERE tenant_id=? AND link_id=?", f.p.TenantID, link.Definition.ID).Scan(&count); err != nil || count != want {
		t.Fatalf("owner count %d want %d: %v", count, want, err)
	}
}

func TestTransactionComplexPropertiesMySQLAuthorizationAndETag(t *testing.T) {
	f, link, body := complexPropertyTransaction(t, "context-dag")
	fields := link.Definition.Link.Properties
	amount, confirmed, unset := fields[0].ID, fields[1].ID, fields[2].ID
	setGrant := func(allow bool, read, write []string) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.policy["link.query"] = c.Decision{Allow: true, State: "mutation-policy-1", LinkPropertyScope: true, ReadFields: read}
		f.policy["link.create"] = c.Decision{Allow: allow, State: "mutation-policy-1", LinkPropertyScope: true, WriteFields: write}
	}
	for _, tc := range []struct{ tag, code string }{
		{"", "missing_link_etag"},
		{"stale", "definition_changed"},
	} {
		rejected := body
		rejected.IdempotencyKey = c.NewID()
		rejected.Links = slices.Clone(body.Links)
		rejected.Links[0].LinkETag = tc.tag
		if code := checkContextRefRollback(t, f, rejected); code != tc.code {
			t.Fatalf("linkEtag rejection: got %s want %s", code, tc.code)
		}
	}
	// The false value is assigned and needs write access. The unset field does not.
	all := []string{amount, confirmed, unset}
	assigned := []string{amount, confirmed}
	setGrant(true, all, []string{amount})
	if code := checkContextRefRollback(t, f, body); code != "forbidden_field" {
		t.Fatalf("missing boolean write grant returned %s", code)
	}
	body.IdempotencyKey = c.NewID()
	setGrant(true, all, assigned)
	got := f.transaction(body, false, 200)
	if !got.Committed || len(got.LinkResults) != 1 || got.LinkResults[0].Instance.Values != nil {
		t.Fatalf("write with only assigned property grants failed: %+v", got.Error)
	}
	edge := got.LinkResults[0].Instance
	setGrant(true, []string{confirmed}, assigned)
	visible := readComplexPropertyEdge(t, f, edge)
	if len(visible.Values) != 1 || string(visible.Values[confirmed]) != "false" {
		t.Fatal("narrowed read leaked the decimal or hid false")
	}
	setGrant(true, all, []string{confirmed})
	checkContextRefRecoveryDenied(t, f, body, 403)
	setGrant(false, all, nil)
	checkContextRefRecoveryDenied(t, f, body, 403)
	setGrant(true, all, assigned)
	changed := body
	changed.Links = slices.Clone(body.Links)
	changed.Links[0].Values = map[string]json.RawMessage{amount: raw("2"), confirmed: raw(false)}
	checkContextRefRecoveryDenied(t, f, changed, 409)
	checkContextRefReplay(t, f, body, got)
	if digest(readComplexPropertyEdge(t, f, edge).Values) != digest(body.Links[0].Values) {
		t.Fatal("failed recovery changed the original property values")
	}
	// The original definition ETag must still match when recovering a receipt.
	updated := link
	updated.ETag = digest("changed-link")
	f.defs[link.Definition.ID] = updated
	checkContextRefRecoveryDenied(t, f, body, 409)
	f.defs[link.Definition.ID] = link
	checkContextRefReplay(t, f, body, got)
}
