package metadata

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func compositionDefinition() c.Definition {
	d := validLinkMappingDefinition()
	d.Link.Composition = true
	d.Link.Cardinality = "1:N"
	d.Link.StorageBinding = &c.LinkStorageBinding{Mode: "managed"}
	return d
}

func TestLinkRequiredOwnerPublication(t *testing.T) {
	old := compositionDefinition()
	next := cloneLinkDefinition(old)
	next.Link.RequiredOwner = true
	if err := canonicalDefinition(&next, false); err != nil {
		t.Fatal(err)
	}
	if digestDefinition(next) == digestDefinition(old) {
		t.Fatal("ownership change would skip Data preparation")
	}
	before, candidate := cloneLinkDefinition(old), cloneLinkDefinition(next)
	if err := compatibleUpdate(old, next); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(old, before) || !reflect.DeepEqual(next, candidate) {
		t.Fatal("compatibility check changed its inputs")
	}
	renamed := cloneLinkDefinition(next)
	renamed.Link.ReverseName = "所属整体"
	if err := compatibleUpdate(next, renamed); err != nil {
		t.Fatal(err)
	}
	if err := compatibleUpdate(next, old); err == nil {
		t.Fatal("ordinary edit removed required ownership")
	}
	ordinary := cloneLinkDefinition(old)
	ordinary.Link.Composition = false
	if err := compatibleUpdate(ordinary, next); err == nil {
		t.Fatal("ordinary Link converted to composition")
	}
	ordinary.Link.RequiredOwner = true
	if err, ok := canonicalDefinition(&ordinary, false).(*apiError); !ok || err.status != 422 || err.code != "invalid_link_topology" {
		t.Fatalf("unexpected non-composition validation: %v", err)
	}
	for _, change := range []func(*c.Link){
		func(l *c.Link) { l.SourceSchemaID = "other" },
		func(l *c.Link) { l.TargetSchemaID = "other" },
		func(l *c.Link) { l.Cardinality = "1:1" },
		func(l *c.Link) { l.StorageBinding = nil },
		func(l *c.Link) { l.Properties = []c.LinkProperty{{ID: c.NewID(), Name: "备注", DataType: "string"}} },
	} {
		changed := cloneLinkDefinition(next)
		change(changed.Link)
		if err := compatibleUpdate(old, changed); err == nil {
			t.Fatalf("ownership upgrade hid structural change: %+v", changed.Link)
		}
	}
}

func TestLinkRequiredOwnerRoots(t *testing.T) {
	parts := map[string][]string{"A": {"B"}, "B": {"A"}}
	required := map[string]bool{"A": true, "B": true}
	if err, ok := validateOwnerRoots(parts, required).(*apiError); !ok || err.status != 422 || err.code != "composition_without_root" {
		t.Fatalf("unexpected root rejection: %v", err)
	}
	parts["C"] = []string{"A"}
	if err := validateOwnerRoots(parts, required); err != nil {
		t.Fatal(err)
	}
}

type ownerRejectionTransport struct {
	status int
	code   string
}

func (tr ownerRejectionTransport) RoundTrip(*http.Request) (*http.Response, error) {
	body, _ := json.Marshal(c.Error{Code: tr.code, Message: "private Data details", FieldID: "hidden"})
	return &http.Response{StatusCode: tr.status, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
}

func TestLinkCompositionOrphansAllowlist(t *testing.T) {
	link := compositionDefinition()
	link.Link.RequiredOwner = true
	for _, tc := range []struct {
		name       string
		d          c.Definition
		status     int
		code       string
		restore    bool
		wantStatus int
		wantCode   string
	}{
		{"restore", link, 422, "composition_orphans", true, 422, "composition_orphans"},
		{"other rejection", link, 422, "internal_detail", true, 503, "link_lifecycle_unavailable"},
		{"other status", link, 409, "composition_orphans", true, 503, "link_lifecycle_unavailable"},
		{"schema", validSchema(), 422, "composition_orphans", true, 503, "link_lifecycle_unavailable"},
		{"disable", link, 422, "composition_orphans", false, 503, "link_lifecycle_unavailable"},
		{"existing budget", link, 422, "saved_query_impact_budget", true, 422, "saved_query_impact_budget"},
		{"existing conflict", link, 409, "mapping_unavailable", true, 409, "mapping_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := handler{
				cfg:    Config{DataURL: "http://data.invalid", ServiceToken: strings.Repeat("s", 32)},
				client: &http.Client{Transport: ownerRejectionTransport{tc.status, tc.code}},
			}
			for _, preview := range []bool{true, false} {
				_, err := h.checkManagedStorage(context.Background(), tc.d, "managed-storage-lifecycle", c.ManagedLinkLifecycle{Restore: tc.restore, Preview: preview})
				if err == nil {
					t.Fatal("accepted a rejected lifecycle change")
				}
				w := httptest.NewRecorder()
				writeProblem(w, err)
				var failure c.Error
				if json.Unmarshal(w.Body.Bytes(), &failure) != nil || w.Code != tc.wantStatus || failure.Code != tc.wantCode ||
					failure.FieldID != "" || strings.Contains(w.Body.String(), "private Data details") {
					t.Fatalf("unexpected lifecycle rejection: %d %s", w.Code, w.Body.String())
				}
				if failure.Code == "composition_orphans" && failure.Message != "已有部件缺少组合归属，请先为所有部件建立归属" {
					t.Fatalf("unexpected public message: %s", failure.Message)
				}
			}
			if !tc.restore {
				return
			}
			for _, route := range []string{"preview", "prepare"} {
				err := h.dataCall(context.Background(), tc.d.TenantID, "/internal/publications/"+route, c.PrepareRequest{Definition: tc.d})
				rejected, ok := err.(*prepareRejection)
				if !ok || rejected.compositionOrphans(tc.d) != (tc.wantCode == "composition_orphans") || strings.Contains(err.Error(), "private Data details") {
					t.Fatalf("unexpected %s rejection: %v", route, err)
				}
			}
		})
	}
}

func TestLinkCascadeDeletePublication(t *testing.T) {
	optional := compositionDefinition()
	cascade := cloneLinkDefinition(optional)
	cascade.Link.CascadeDeleteParts = true
	if err := canonicalDefinition(&cascade, false); err != nil {
		t.Fatal(err)
	}
	if digestDefinition(cascade) == digestDefinition(optional) {
		t.Fatal("cascade setting missing from definition digest")
	}
	both := cloneLinkDefinition(cascade)
	both.Link.RequiredOwner = true
	both.Link.ForwardName = "直接部件"
	if err := canonicalDefinition(&both, false); err != nil {
		t.Fatal(err)
	}
	if err := compatibleUpdate(cascade, both); err != nil {
		t.Fatalf("unchanged cascade must allow strengthening ownership: %v", err)
	}
	for _, pair := range [][2]c.Definition{{optional, cascade}, {cascade, optional}, {optional, both}} {
		if err, ok := compatibleUpdate(pair[0], pair[1]).(*apiError); !ok || err.status != 422 || err.code != "migration_required" {
			t.Fatalf("published cascade change was not blocked: %v", err)
		}
	}
	invalid := cloneLinkDefinition(cascade)
	invalid.Link.Composition = false
	if err, ok := canonicalDefinition(&invalid, false).(*apiError); !ok || err.status != 422 || err.code != "invalid_link_topology" {
		t.Fatalf("ordinary Link accepted cascade: %v", err)
	}
}

func TestLinkRequiredOwnerDirectoryAuthorization(t *testing.T) {
	d := compositionDefinition()
	d.Link.RequiredOwner = true
	optional := cloneLinkDefinition(d)
	optional.ID = "optional"
	optional.Link.RequiredOwner = false
	d.Link.CascadeDeleteParts = true
	p := c.Principal{Subject: "reader", TenantID: d.TenantID}
	for _, tc := range []struct{ start, other, direction, name, cardinality string }{
		{"source", "target", "out", d.Link.ForwardName, "1:N"},
		{"target", "source", "in", d.Link.ReverseName, "N:1"},
	} {
		for _, deny := range []string{"", d.ID, tc.other} {
			h := &handler{}
			h.cfg.Authorizer = authorizerFunc(func(_ context.Context, caller c.Principal, req c.AuthorizationRequest) (c.Decision, error) {
				kind := c.KindLink
				if req.ResourceID == tc.other {
					kind = c.KindSchema
				}
				if caller.Subject != p.Subject || caller.TenantID != p.TenantID || req.Operation != "definition.read" || req.Kind != kind {
					t.Fatalf("unexpected authorization: %+v", req)
				}
				return c.Decision{Allow: req.ResourceID != deny}, nil
			})
			w := httptest.NewRecorder()
			r := httptest.NewRequest("GET", "/metadata/schemas/"+tc.start+"/links", nil)
			if err := h.writeLinkDirectory(w, r, p, tc.start, false, []c.Definition{d, optional}); err != nil {
				t.Fatal(err)
			}
			var result struct{ Data []map[string]any }
			if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			want := []c.Definition{d, optional}
			if deny == d.ID {
				want = want[1:]
			} else if deny == tc.other {
				want = nil
			}
			if len(result.Data) != len(want) {
				t.Fatalf("direction %s, denied %q: %+v", tc.direction, deny, result.Data)
			}
			for i, item := range result.Data {
				if !reflect.DeepEqual(item["linkRef"], map[string]any{"id": want[i].ID}) ||
					item["direction"] != tc.direction || item["name"] != tc.name || item["cardinality"] != tc.cardinality ||
					item["sourceSchemaId"] != tc.start || item["targetSchemaId"] != tc.other ||
					item["composition"] != true || item["requiredOwner"] != want[i].Link.RequiredOwner ||
					item["cascadeDeleteParts"] != want[i].Link.CascadeDeleteParts {
					t.Fatalf("wrong navigation: %+v", item)
				}
			}
		}
	}
}
