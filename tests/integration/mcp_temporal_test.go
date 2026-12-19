package integration_test

import (
	"encoding/json"
	"reflect"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

// All intervals are finite and historical. The two visible tags overlap for
// one microsecond, so paging at the overlap cannot fall back to wall time.
const (
	mcpTagStart = "2020-01-01T00:00:00.000000Z"
	mcpOverlap  = "2020-01-02T00:00:00.123456Z"
	mcpFirstEnd = "2020-01-02T00:00:00.123457Z"
	mcpTagEnd   = "2020-01-03T00:00:00.000000Z"
)

type mcpTemporalFixture struct {
	link, notes, tags, rank, amount, secret                 string
	visible, invisible, first, second, hidden, hiddenParent string
}

func (f *mcpTemporalFixture) publish(admin *executionHTTP, metaURL, dataURL, category, group string) {
	admin.t.Helper()
	current := publishExecutionDefinition(admin, metaURL, category, group, c.Definition{Kind: c.KindLink, Name: "限期笔记标签", Link: &c.Link{
		SourceSchemaID: f.notes, TargetSchemaID: f.tags, ForwardName: "限期标记", ReverseName: "限期所属笔记",
		Temporal: true, Cardinality: "N:M", OnDelete: "restrict", StorageBinding: &c.LinkStorageBinding{Mode: "managed"},
	}})
	f.link = current.Definition.ID
	for _, edge := range []c.LinkWriteRequest{
		{SourceID: f.visible, TargetID: f.first, ValidFrom: mcpTagStart, ValidTo: mcpFirstEnd},
		{SourceID: f.visible, TargetID: f.second, ValidFrom: mcpOverlap, ValidTo: mcpTagEnd},
		// At mcpTagEnd the only remaining outgoing edge points to a hidden row.
		{SourceID: f.visible, TargetID: f.hidden, ValidFrom: mcpTagStart, ValidTo: "2020-01-04T00:00:00Z"},
		{SourceID: f.invisible, TargetID: f.hiddenParent, ValidFrom: mcpTagStart, ValidTo: mcpTagEnd},
	} {
		admin.request("POST", dataURL+"/data/links/"+f.link+"/instances", edge, nil, 201, nil)
	}
}

// No Data cursor is passed to Node. Each client must use its own first page.
type mcpTemporalCase struct {
	Name    string         `json:"name"`
	Query   c.QuerySpec    `json:"query"`
	Status  int            `json:"status"`
	Result  *c.QueryResult `json:"result,omitempty"`
	Resume  bool           `json:"resume,omitempty"`
	recheck bool
}

func (f mcpTemporalFixture) direct(t *testing.T, user *executionHTTP, dataURL string) []mcpTemporalCase {
	t.Helper()
	tags := c.QuerySpec{From: c.Source{SchemaID: f.tags}, Select: []string{f.rank},
		OrderBy: []c.Order{{Field: f.rank, Direction: "asc"}}, Page: c.Page{Limit: 10}}
	notes := c.QuerySpec{From: c.Source{SchemaID: f.notes}, Select: []string{f.amount}, Page: c.Page{Limit: 10}}
	out := tags
	out.Via = &c.LinkTraversal{LinkID: f.link, Direction: "out", InstanceID: f.visible}
	in := notes
	in.Via = &c.LinkTraversal{LinkID: f.link, Direction: "in", InstanceID: f.first}
	values := map[string]string{
		f.visible: "123456789012345678.901", f.first: "9007199254740993",
		f.second: "9007199254740994", f.hiddenParent: "9007199254740995",
	}
	var cases []mcpTemporalCase
	var cursor string
	// The fixture is the independent oracle for Data. Only after checking it
	// do we use Data's full response (including fields and ETags) for MCP.
	page := func(tc mcpTemporalCase, at string, want ...string) {
		t.Helper()
		q := tc.Query
		if tc.Resume {
			if cursor == "" {
				t.Fatal("missing direct temporal cursor")
			}
			q.Page.Cursor = cursor
		}
		if tc.Status != 200 {
			user.request("POST", dataURL+"/data/query", q, nil, tc.Status, nil)
		} else {
			var result c.QueryResult
			user.request("POST", dataURL+"/data/query", q, nil, 200, &result)
			more := len(want) > q.Page.Limit
			if more {
				want = want[:q.Page.Limit]
			}
			if result.AsOf != at || result.HasMore != more || (result.NextCursor != "") != more ||
				result.RowMode || result.AggregateMode || len(result.Fields) != 1 || result.Fields[0].ID != q.Select[0] ||
				result.Data == nil || len(result.Data) != len(want) {
				t.Fatalf("direct temporal page differs from fixture: %s", tc.Name)
			}
			for i, id := range want {
				row := result.Data[i]
				expected := map[string]json.RawMessage{q.Select[0]: raw(values[id])}
				if row.ID != id || row.SchemaID != q.From.SchemaID || row.ETag == "" || !reflect.DeepEqual(row.Values, expected) {
					t.Fatalf("direct temporal projection differs from fixture: %s row %d", tc.Name, i)
				}
			}
			if more {
				cursor, result.NextCursor = result.NextCursor, ""
			}
			tc.Result = &result
		}
		cases = append(cases, tc)
	}
	for _, step := range []struct {
		name, at string
		want     []string
	}{
		{"before", "2019-12-31T23:59:59.999999Z", nil},
		{"start", mcpTagStart, []string{f.first}},
		{"before-overlap", "2020-01-02T00:00:00.123455Z", []string{f.first}},
		{"overlap", mcpOverlap, []string{f.first, f.second}},
		{"first-end", mcpFirstEnd, []string{f.second}},
		{"hidden-only", mcpTagEnd, nil},
	} {
		out.AsOf = step.at
		page(mcpTemporalCase{Name: step.name, Query: out, Status: 200, recheck: step.at == mcpOverlap}, step.at, step.want...)
	}
	in.AsOf = mcpOverlap
	page(mcpTemporalCase{Name: "reverse", Query: in, Status: 200}, mcpOverlap, f.visible)
	in.AsOf = mcpFirstEnd
	page(mcpTemporalCase{Name: "reverse-expired", Query: in, Status: 200}, mcpFirstEnd)
	in.Via = &c.LinkTraversal{LinkID: f.link, Direction: "in", InstanceID: f.hiddenParent}
	page(mcpTemporalCase{Name: "reverse-hidden-note", Query: in, Status: 200}, mcpFirstEnd)
	in.Via = &c.LinkTraversal{LinkID: f.link, Direction: "in", InstanceID: f.hidden}
	page(mcpTemporalCase{Name: "hidden-anchor", Query: in, Status: 404}, "")

	for _, op := range []string{"exists", "not_exists"} {
		notes.Relation = &c.RelationFilter{LinkID: f.link, Direction: "out", Operator: op}
		notes.AsOf = mcpOverlap
		var active, expired []string
		var reverse []string
		if op == "exists" {
			active = []string{f.visible}
			reverse = []string{f.second}
		} else {
			expired = []string{f.visible}
			reverse = []string{f.first, f.hiddenParent}
		}
		page(mcpTemporalCase{Name: op + "-active", Query: notes, Status: 200, recheck: true}, mcpOverlap, active...)
		notes.AsOf = mcpTagEnd
		page(mcpTemporalCase{Name: op + "-hidden-only", Query: notes, Status: 200}, mcpTagEnd, expired...)
		tags.AsOf = mcpFirstEnd
		tags.Relation = &c.RelationFilter{LinkID: f.link, Direction: "in", Operator: op}
		page(mcpTemporalCase{Name: op + "-reverse", Query: tags, Status: 200}, mcpFirstEnd, reverse...)
	}
	notes.Relation = &c.RelationFilter{LinkID: f.link, Direction: "out", Operator: "exists", Where: &c.Expression{Op: "isNotNull", Field: f.secret}}
	notes.AsOf = mcpOverlap
	page(mcpTemporalCase{Name: "hidden-predicate", Query: notes, Status: 403}, "")

	out.Page.Limit = 1
	out.AsOf = "2020-01-02T08:00:00.123456+08:00"
	page(mcpTemporalCase{Name: "first-page", Query: out, Status: 200}, mcpOverlap, f.first, f.second)
	out.AsOf = mcpFirstEnd
	page(mcpTemporalCase{Name: "changed-time", Query: out, Status: 422, Resume: true}, "")
	out.AsOf = ""
	page(mcpTemporalCase{Name: "frozen-page", Query: out, Status: 200, Resume: true}, mcpOverlap, f.second)
	return cases
}

// Use the same restricted account as the MCP connections. Only the current
// policy changes; neither the historical instant nor the data has changed.
func recheckMCPTemporal(user *executionHTTP, dataURL string, cases []mcpTemporalCase, status int, controlLink string) []mcpTemporalCase {
	user.t.Helper()
	var checks []mcpTemporalCase
	for _, tc := range cases {
		if !tc.recheck {
			continue
		}
		if controlLink != "" && tc.Query.Via != nil {
			// The regular Link has the same visible endpoints at the overlap.
			control := tc
			control.Name = "ordinary-link-control"
			via := *tc.Query.Via
			via.LinkID = controlLink
			control.Query.Via = &via
			checks = append(checks, control)
		}
		if status == 403 {
			tc.Status, tc.Result = 403, nil
		}
		checks = append(checks, tc)
	}
	for _, tc := range checks {
		if tc.Status == 403 {
			user.request("POST", dataURL+"/data/query", tc.Query, nil, 403, nil)
			continue
		}
		var result c.QueryResult
		user.request("POST", dataURL+"/data/query", tc.Query, nil, 200, &result)
		if !reflect.DeepEqual(&result, tc.Result) {
			user.t.Fatalf("direct temporal recheck differs from baseline: %s", tc.Name)
		}
	}
	return checks
}
