package integration_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strconv"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func ontologyEdgeProperties() []c.LinkProperty {
	return []c.LinkProperty{
		{ID: c.NewID(), Name: "金额", DataType: "decimal"},
		{ID: c.NewID(), Name: "数量", DataType: "int64"},
		{ID: c.NewID(), Name: "标志", DataType: "boolean"},
		{ID: c.NewID(), Name: "备注", DataType: "string"},
		{ID: c.NewID(), Name: "未填写", DataType: "string"},
	}
}

func seedOntologyProperties(t *testing.T, site graphSite, create func(c.Definition) string, a, b, first, second string) (string, []c.LinkProperty, string) {
	t.Helper()
	props := ontologyEdgeProperties()
	link := create(c.Definition{Kind: c.KindLink, Name: "映射附加信息", Link: &c.Link{SourceSchemaID: a, TargetSchemaID: b,
		ForwardName: "信息指向", ReverseName: "信息来源", Cardinality: "1:N", OnDelete: "restrict",
		StorageBinding: &c.LinkStorageBinding{Mode: "managed"}, Properties: props}})
	var sourceEdge c.LinkInstance
	site.admin.request("POST", site.data.URL+"/data/links/"+link+"/instances", c.LinkWriteRequest{
		SourceID: first, TargetID: second, Values: ontologyEdgeValues(props),
	}, nil, 201, &sourceEdge)
	if sourceEdge.ID == "" {
		t.Fatal("missing source property edge identity")
	}
	return link, props, sourceEdge.ID
}

func ontologyEdgeValues(props []c.LinkProperty) map[string]json.RawMessage {
	return map[string]json.RawMessage{
		props[0].ID: raw("9007199254740993.123456789012"), props[1].ID: raw("-9223372036854775808"),
		props[2].ID: raw(false), props[3].ID: raw("原样文本"),
	}
}

func verifyOntologyPropertyPreview(t *testing.T, site graphSite, base, oldLink, link, a, b string,
	props []c.LinkProperty, path string, preview ontologyGraphReport) []c.LinkProperty {
	t.Helper()
	graph, err := os.ReadFile(path)
	if err != nil {
		t.Fatal("read property facts")
	}
	for i, token := range []string{`"9007199254740993.123456789012"^^<http://www.w3.org/2001/XMLSchema#decimal>`,
		`"-9223372036854775808"^^<http://www.w3.org/2001/XMLSchema#long>`, `"false"^^<http://www.w3.org/2001/XMLSchema#boolean>`,
		`"原样文本"^^<http://www.w3.org/2001/XMLSchema#string>`, "<" + base + "vocab/unset/string>"} {
		if bytes.Count(graph, []byte("<"+base+"linkProperty/"+oldLink+"/"+props[i].ID+"> "+token+" .")) != 1 {
			t.Fatal("incomplete or imprecise relationship properties")
		}
	}
	if oldLink == link {
		return props
	}
	if link == "" || preview.Mapping[base+"link/"+oldLink] != link {
		t.Fatal("missing property Link mapping")
	}
	var current c.CurrentDefinition
	site.admin.request("GET", site.meta.URL+"/metadata/definitions/"+link, nil, nil, 200, &current)
	l := current.Definition.Link
	if current.Status != "active" || current.ETag == "" || current.ETag != preview.ETags[link] ||
		current.Definition.ID != link || current.Definition.CategoryID != preview.CategoryID || current.Definition.TenantID != site.tenant ||
		l == nil || l.SourceSchemaID != a || l.TargetSchemaID != b || l.Cardinality != "1:N" || l.Temporal ||
		l.StorageBinding == nil || l.StorageBinding.Mode != "managed" || len(l.Properties) != len(props) {
		t.Fatal("property Link definition or pinned ETag mismatch")
	}
	seen := make(map[string]bool)
	for i, original := range props {
		p := l.Properties[i]
		if p.Name != original.Name || p.DataType != original.DataType || p.ID == "" || seen[p.ID] ||
			slices.ContainsFunc(props, func(src c.LinkProperty) bool { return src.ID == p.ID }) ||
			preview.Mapping[base+"linkProperty/"+oldLink+"/"+original.ID] != p.ID {
			t.Fatal("property binding or declaration order changed")
		}
		seen[p.ID] = true
	}
	return l.Properties
}

// Transaction receipts carry identities only. Both directions must expose
// the same persisted edge, with the fifth field readable but actually unset.
func readOntologyPropertyEdge(t *testing.T, site graphSite, link, source, target, original string, props []c.LinkProperty) c.LinkInstance {
	t.Helper()
	var fields []string
	for _, p := range props {
		fields = append(fields, p.ID)
	}
	var found c.LinkInstance
	for _, side := range []struct{ direction, id string }{{"out", source}, {"in", target}} {
		var page struct {
			Data           []c.LinkInstance
			ReadableFields []string
			HasMore        bool
			NextCursor     string
		}
		site.admin.request("GET", site.data.URL+"/data/links/"+link+"/instances?limit=10&direction="+side.direction+"&instanceId="+side.id, nil, nil, 200, &page)
		if len(page.Data) != 1 || page.HasMore || page.NextCursor != "" || !slices.Equal(page.ReadableFields, fields) {
			t.Fatal("missing, duplicate or partially readable property edge")
		}
		edge := page.Data[0]
		if edge.ID == "" || edge.ID == original || edge.ETag == "" || edge.LinkID != link ||
			edge.SourceID != source || edge.TargetID != target || edge.ValidFrom != "" || edge.ValidTo != "" ||
			!reflect.DeepEqual(edge.Values, ontologyEdgeValues(props)) {
			t.Fatal("property edge identity, endpoints, precision or unset field mismatch")
		}
		if side.direction == "in" && !reflect.DeepEqual(found, edge) {
			t.Fatal("property edge differs between outgoing and incoming reads")
		}
		found = edge
	}
	return found
}

// Only the shared-site fixture exposes the policy administration routes.
// The reader already has definition.read. Keep the Link readable throughout
// the write revocation, then separately revoke one property read grant.
func verifyOntologyPropertyRevocation(t *testing.T, site graphSite, reader c.User, link string, props []c.LinkProperty,
	preview func() string, reject func(plan, reason string)) {
	t.Helper()
	if len(reader.RoleIDs) != 1 || reader.TenantID != site.tenant || reader.Administrator {
		t.Fatal("expected the isolated graph reader")
	}
	path := site.meta.URL + "/metadata/admin/policy"
	var original c.PolicyRecord
	site.admin.request("GET", path, nil, nil, 200, &original)
	publish := func(extra ...c.PermissionRule) {
		t.Helper()
		var latest c.PolicyRecord
		site.admin.request("GET", path, nil, nil, 200, &latest)
		policy := original.Current
		policy.Rules = append(slices.Clone(policy.Rules), extra...)
		headers := site.admin.request("PUT", path, policy, map[string]string{"If-Match": strconv.Quote(latest.ETag)}, 200, nil)
		site.admin.request("POST", path+"/publish", nil, map[string]string{"If-Match": headers.Get("ETag")}, 200, nil)
	}
	var ids []string
	for _, prop := range props {
		ids = append(ids, prop.ID)
	}
	read := c.PermissionRule{ID: c.NewID(), RoleID: reader.RoleIDs[0], Effect: "allow", Operation: "link.query",
		ResourceID: link, LinkPropertyScope: true, ReadFields: ids}
	write := c.PermissionRule{ID: c.NewID(), RoleID: reader.RoleIDs[0], Effect: "allow", Operation: "link.create",
		ResourceID: link, LinkPropertyScope: true, WriteFields: ids[:4]}
	publish(read, write)
	defer publish()
	checkGrants := func() {
		t.Helper()
		client := &publicSecurityHTTP{t: t, client: site.admin.client}
		var session c.Session
		headers := client.request("POST", site.meta.URL+"/metadata/auth/login", c.LoginRequest{
			Tenant: site.tenant, Username: reader.Username, Password: site.password,
		}, nil, 200, &session)
		response := http.Response{Header: headers}
		client.cookies, client.csrf = response.Cookies(), session.CSRFToken
		defer client.request("POST", site.meta.URL+"/metadata/auth/logout", nil, nil, 204, nil)
		var caps c.LinkWriteCapabilities
		client.request("GET", site.data.URL+"/data/links/"+link+"/write-capabilities", nil, nil, 200, &caps)
		if session.User.ID != reader.ID || caps.LinkID != link || !caps.CanQuery || !caps.CanCreate ||
			!slices.Equal(caps.ReadableFields, read.ReadFields) || !slices.Equal(caps.WritableFields, write.WriteFields) {
			t.Fatal("target property grants differ from the published reader policy")
		}
	}
	checkGrants()
	plan := preview()
	// false is a supplied value, not an omitted field.
	write.WriteFields = []string{ids[0], ids[1], ids[3]}
	publish(read, write)
	checkGrants()
	reject(plan, "无权建立关系或写入所选关系属性，未提交事务")
	read.ReadFields, write.WriteFields = ids[:4], ids[:4]
	publish(read, write)
	checkGrants()
	reject(plan, "关系属性不可完整读取或声明已变化")
}
