package data

import (
	"slices"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

type pgNeighborhoodFixture struct {
	*managedRelationFixture
	tree *managedRelationFixture
	meta *transactionLinkFixture
}

func newPGNeighborhood(t *testing.T, scoped bool) *pgNeighborhoodFixture {
	t.Helper()
	engine := isolatedPlatformTestEngine(t, "postgresql", "DATA_POSTGRES_MANAGED_TEST_DSN")
	model, scope := testDefinition(), testDefinition()
	model.ID, model.TenantID, model.CategoryID, model.GroupID = c.NewID(), c.NewID(), c.NewID(), c.NewID()
	scope.ID, scope.Name = c.NewID(), "上下文"
	scope.TenantID, scope.CategoryID, scope.GroupID = model.TenantID, model.CategoryID, model.GroupID
	createManagedReadTable(t, engine, model)
	if scoped {
		createManagedReadTable(t, engine, scope)
	}

	meta := newTransactionLinkFixture(t)
	meta.p.TenantID = model.TenantID
	meta.h.cfg.Engine = engine
	meta.definitions = map[string]c.CurrentDefinition{}
	register := func(d c.Definition) {
		meta.definitions[d.ID] = c.CurrentDefinition{Definition: d, Status: "active", ETag: digest(d)}
	}
	register(model)
	register(scope)
	reader := &managedReadFixture{engine: engine, d: model}
	relation := func(name, cardinality, topology string) *managedRelationFixture {
		d := pgDDLTestLink(cardinality)
		d.Name, d.TenantID, d.CategoryID, d.GroupID = name, model.TenantID, model.CategoryID, model.GroupID
		d.Link.SourceSchemaID, d.Link.TargetSchemaID, d.Link.Topology = model.ID, model.ID, topology
		d.Link.ForwardName, d.Link.ReverseName = name+"下级", name+"上级"
		if scoped {
			d.Link.ContextSchemaID = scope.ID
		}
		f := &managedRelationFixture{managedReadFixture: reader, left: model, right: scope, edge: d}
		f.createLink(t, d)
		register(d)
		return f
	}
	dag, tree := relation("依赖", "N:M", "dag"), relation("分类", "1:N", "tree")
	reader.app = NewHandler(meta.h.cfg)
	return &pgNeighborhoodFixture{managedRelationFixture: dag, tree: tree, meta: meta}
}

func (f *pgNeighborhoodFixture) get(t *testing.T, path string) c.LinkNeighborhood {
	t.Helper()
	var out c.LinkNeighborhood
	headers := f.request(t, "GET", path, nil, nil, 200, &out)
	if headers.Get("Cache-Control") != "no-store" {
		t.Fatal("neighborhood must not be cached")
	}
	return out
}

func (f *pgNeighborhoodFixture) reject(t *testing.T, path string, status int, code string) {
	t.Helper()
	var failure c.Error
	f.call(t, "GET", path, nil, status, &failure)
	if failure.Code != code {
		t.Fatalf("neighborhood error %q, want %q", failure.Code, code)
	}
}

func TestPostgreSQLNeighborhoodTraversal(t *testing.T) {
	f := newPGNeighborhood(t, false)
	root, a, b, leaf, tail := c.NewID(), c.NewID(), c.NewID(), c.NewID(), c.NewID()
	if a > b {
		a, b = b, a
	}
	for _, id := range []string{root, a, b, leaf, tail} {
		f.add(t, f.left, id, id, "D", nil)
	}
	dagEdges := [][2]string{{root, b}, {root, a}, {b, leaf}, {a, leaf}}
	for _, pair := range dagEdges {
		f.connect(t, c.LinkInstance{SourceID: pair[0], TargetID: pair[1]})
	}
	// The same physical tables contain an unrelated tenant with overlapping IDs.
	other := &managedRelationFixture{managedReadFixture: f.managedReadFixture, left: f.left, edge: f.edge}
	other.left.TenantID = c.NewID()
	for _, id := range []string{root, tail} {
		other.add(t, other.left, id, id, "D", nil)
	}
	other.connect(t, c.LinkInstance{SourceID: root, TargetID: tail})

	base := "/data/links/" + f.edge.ID + "/neighborhood?instanceId=" + root + "&direction=out"
	out := f.get(t, base+"&depth=2&limit=10")
	want := []c.LinkNeighborhoodNode{{ID: root}, {ID: a, Depth: 1}, {ID: b, Depth: 1}, {ID: leaf, Depth: 2}}
	if !slices.Equal(out.Nodes, want) || out.Truncated || !slices.Equal(out.Edges, []c.LinkNeighborhoodEdge{
		{SourceID: root, TargetID: a}, {SourceID: root, TargetID: b},
		{SourceID: a, TargetID: leaf}, {SourceID: b, TargetID: leaf},
	}) {
		t.Fatal("DAG traversal lost an edge, repeated a node or crossed tenants")
	}
	if out := f.get(t, base+"&depth=1&limit=10"); out.Truncated || !slices.Equal(out.Nodes, want[:3]) || len(out.Edges) != 2 {
		t.Fatal("depth bound should stop expansion without reporting truncation")
	}
	if out := f.get(t, base+"&depth=2&limit=1"); !out.Truncated || !slices.Equal(out.Nodes, want[:2]) || len(out.Edges) != 1 {
		t.Fatal("node limit should exclude the anchor and omit edges to truncated nodes")
	}
	// The displayed neighborhood cannot contain both siblings and the leaf
	// with this limit. Path search must still traverse the full visible graph.
	to := base + "&depth=2&limit=2&targetInstanceId="
	assertNeighborhoodPath(t, f.get(t, to+leaf), "found", "out", root, a, leaf)
	assertNeighborhoodPath(t, f.get(t, to+tail), "unreachable", "out", root)
	assertNeighborhoodPath(t, f.get(t, to+root), "found", "out", root)
	assertNeighborhoodPath(t, f.get(t, base+"&depth=1&limit=1&targetInstanceId="+leaf), "depth_limit", "out", root)

	// The union has a parallel edge and a cycle, although each Link is acyclic.
	treeEdges := [][2]string{{root, a}, {leaf, tail}, {tail, root}}
	for _, pair := range treeEdges {
		f.tree.connect(t, c.LinkInstance{SourceID: pair[0], TargetID: pair[1]})
	}
	path := base + "&depth=4&limit=10&additionalLinkId=" + f.tree.edge.ID
	shortest := f.get(t, path+"&targetInstanceId="+tail)
	assertNeighborhoodPath(t, shortest, "found", "out", root, a, leaf, tail)
	if shortest.Edges[1].LinkID != f.edge.ID || shortest.Edges[2].LinkID != f.tree.edge.ID {
		t.Fatal("shortest path lost the identities of the traversed Links")
	}
	out = f.get(t, path)
	if len(out.Nodes) != 5 || out.Nodes[4].ID != tail || out.Nodes[4].Depth != 3 || len(out.Edges) != 7 || out.Truncated {
		t.Fatal("merged traversal did not follow the tree once through the DAG")
	}
	seen := map[[3]string]bool{}
	for _, edge := range out.Edges {
		seen[[3]string{edge.LinkID, edge.SourceID, edge.TargetID}] = true
	}
	for linkID, pairs := range map[string][][2]string{f.edge.ID: dagEdges, f.tree.edge.ID: treeEdges} {
		for _, pair := range pairs {
			if !seen[[3]string{linkID, pair[0], pair[1]}] {
				t.Fatal("merged edge missing or attributed to the wrong Link")
			}
		}
	}
}

func TestPostgreSQLNeighborhoodContextAndRowFilters(t *testing.T) {
	f := newPGNeighborhood(t, true)
	one, two := c.NewID(), c.NewID()
	f.add(t, f.right, one, "one", "open", nil)
	f.add(t, f.right, two, "two", "closed", nil)
	root, middle, leaf, noRead, noQuery := c.NewID(), c.NewID(), c.NewID(), c.NewID(), c.NewID()
	for _, id := range []string{root, middle, leaf} {
		f.add(t, f.left, id, id, "D", nil)
	}
	f.add(t, f.left, noRead, "other", "private", nil)
	f.add(t, f.left, noQuery, "excluded", "D", nil)
	for _, id := range []string{middle, noRead, noQuery} {
		f.connect(t, c.LinkInstance{SourceID: root, TargetID: id, ContextID: one})
		f.connect(t, c.LinkInstance{SourceID: id, TargetID: leaf, ContextID: one})
	}
	f.connect(t, c.LinkInstance{SourceID: root, TargetID: leaf, ContextID: two})
	base := "/data/links/" + f.edge.ID + "/neighborhood?depth=2&limit=10&instanceId="
	forward := base + root + "&direction=out"
	f.reject(t, forward, 422, "invalid_link_context")
	f.reject(t, forward+"&contextId=bad", 422, "invalid_link_context")
	if out := f.get(t, forward+"&contextId="+two); len(out.Nodes) != 2 || out.Nodes[1].ID != leaf || len(out.Edges) != 1 {
		t.Fatal("context query included another hierarchy")
	}

	allow := f.meta.authorize
	f.meta.authorize = func(req c.AuthorizationRequest) c.Decision {
		d := allow(req)
		switch {
		case req.Operation == "instance.read" && req.ResourceID == f.right.ID:
			d.RowFilter = &c.Expression{Op: "eq", Field: testFieldDept, Value: raw("open")}
		case req.Operation == "instance.read" && req.ResourceID == f.left.ID:
			d.RowFilter = &c.Expression{Op: "eq", Field: testFieldDept, Value: raw("D")}
		case req.Operation == "instance.query" && req.ResourceID == f.left.ID:
			d.RowFilter = &c.Expression{Op: "ne", Field: testFieldCode, Value: raw("excluded")}
		}
		return d
	}
	f.reject(t, forward+"&contextId="+two, 404, "not_found")
	f.reject(t, forward+"&contextId="+two+"&targetInstanceId="+leaf, 404, "not_found")
	for _, id := range []string{noRead, noQuery, c.NewID()} {
		f.reject(t, base+id+"&direction=out&contextId="+one, 404, "not_found")
		assertNeighborhoodPath(t, f.get(t, forward+"&contextId="+one+"&targetInstanceId="+id), "unreachable", "out", root)
	}
	for _, tc := range []struct{ from, to, direction string }{{root, leaf, "out"}, {leaf, root, "in"}} {
		path := base + tc.from + "&direction=" + tc.direction + "&contextId=" + one
		assertNeighborhoodPath(t, f.get(t, path+"&targetInstanceId="+tc.to), "found", tc.direction, tc.from, middle, tc.to)
		out := f.get(t, path)
		if !slices.Equal(out.Nodes, []c.LinkNeighborhoodNode{{ID: tc.from}, {ID: middle, Depth: 1}, {ID: tc.to, Depth: 2}}) ||
			len(out.Edges) != 2 || out.Truncated {
			t.Fatalf("%s traversal ignored a context or endpoint row filter", tc.direction)
		}
	}
}

func TestPostgreSQLNeighborhoodAuthorization(t *testing.T) {
	f := newPGNeighborhood(t, true)
	root, child, leaf, scope := c.NewID(), c.NewID(), c.NewID(), c.NewID()
	for _, id := range []string{root, child, leaf} {
		f.add(t, f.left, id, id, "D", nil)
	}
	f.add(t, f.right, scope, "scope", "D", nil)
	f.connect(t, c.LinkInstance{SourceID: root, TargetID: child, ContextID: scope})
	f.tree.connect(t, c.LinkInstance{SourceID: child, TargetID: leaf, ContextID: scope})
	path := "/data/links/" + f.edge.ID + "/neighborhood?direction=out&depth=2&limit=10&instanceId=" + root +
		"&contextId=" + scope + "&additionalLinkId=" + f.tree.edge.ID
	if out := f.get(t, path); len(out.Nodes) != 3 || out.Nodes[2].ID != leaf {
		t.Fatal("expected authorized traversal across both scoped Links")
	}
	allow := f.meta.authorize
	for _, tc := range []struct{ op, id string }{
		{"link.query", f.edge.ID}, {"link.query", f.tree.edge.ID},
		{"instance.read", f.left.ID}, {"instance.query", f.left.ID}, {"instance.read", f.right.ID},
	} {
		for _, revokeAt := range []int{1, 2} {
			checks := 0
			f.meta.authorize = func(req c.AuthorizationRequest) c.Decision {
				if req.Operation == tc.op && req.ResourceID == tc.id {
					checks++
					if checks == revokeAt {
						return c.Decision{}
					}
				}
				return allow(req)
			}
			f.reject(t, path, 403, "forbidden")
			if checks != revokeAt {
				t.Fatalf("%s was not checked at authorization stage %d", tc.op, revokeAt)
			}
			checks = 0
			f.reject(t, path+"&targetInstanceId="+leaf, 403, "forbidden")
			if checks != revokeAt {
				t.Fatalf("%s path check did not reach authorization stage %d", tc.op, revokeAt)
			}
		}
	}
	// A grant can change at delivery even if it still allows the operation.
	checks := 0
	f.meta.authorize = func(req c.AuthorizationRequest) c.Decision {
		d := allow(req)
		if req.Operation == "link.query" && req.ResourceID == f.tree.edge.ID {
			checks++
			if checks == 2 {
				d.State = "changed"
			}
		}
		return d
	}
	f.reject(t, path, 409, "authorization_changed")
	f.meta.authorize = allow
	if _, err := f.engine.DB().ExecContext(t.Context(), "UPDATE af_data_gates SET digest=$1 WHERE tenant_id=$2 AND definition_id=$3",
		digest(c.NewID()), f.left.TenantID, f.tree.edge.ID); err != nil {
		t.Fatalf("change additional Link gate: %T", err)
	}
	f.reject(t, path, 409, "mapping_unavailable")
}

func TestPostgreSQLNeighborhoodValidation(t *testing.T) {
	f := newPGNeighborhood(t, false)
	// These are metadata-only candidates. Rejection must precede gate and table reads.
	plain, other := pgDDLTestLink("N:M"), pgDDLTestLink("N:M")
	plain.Link.SourceSchemaID, plain.Link.TargetSchemaID = f.left.ID, f.left.ID
	other.Link.SourceSchemaID, other.Link.TargetSchemaID, other.Link.Topology = f.right.ID, f.right.ID, "dag"
	for _, d := range []c.Definition{plain, other} {
		d.TenantID = f.left.TenantID
		f.meta.definitions[d.ID] = c.CurrentDefinition{Definition: d, Status: "active", ETag: digest(d)}
	}
	base := "/data/links/" + f.edge.ID + "/neighborhood?instanceId=" + c.NewID()
	valid := "&direction=out&depth=2&limit=10"
	extra := "&additionalLinkId=" + f.tree.edge.ID
	tooMany := valid
	for range c.MaxNeighborhoodLinks {
		tooMany += "&additionalLinkId=" + c.NewID()
	}
	for _, suffix := range []string{
		"&direction=both&depth=2&limit=10", "&direction=out&depth=9&limit=10", "&direction=in&depth=1&limit=101",
		valid + "&depth=1", valid + "&unknown=1", valid + "&additionalLinkId=bad",
		valid + "&targetInstanceId=", valid + "&targetInstanceId=bad",
		valid + "&targetInstanceId=" + c.NewID() + "&targetInstanceId=" + c.NewID(),
		"&direction=out&depth=2&limit=1&targetInstanceId=" + c.NewID(),
		valid + "&additionalLinkId=" + f.edge.ID, valid + extra + extra, tooMany,
	} {
		f.reject(t, base+suffix, 422, "invalid_link_query")
	}
	f.reject(t, base+valid+"&contextId="+c.NewID(), 422, "invalid_link_context")
	for _, id := range []string{plain.ID, other.ID} {
		f.reject(t, base+valid+"&additionalLinkId="+id, 422, "unsupported_link_topology")
	}
}

func TestPostgreSQLNeighborhoodSharedEdgeBudget(t *testing.T) {
	f := newPGNeighborhood(t, false)
	root, tail := c.NewID(), c.NewID()
	f.add(t, f.left, root, "root", "D", nil)
	f.add(t, f.left, tail, "tail", "D", nil)
	// Fill exactly one Link's allowance in two bulk inserts. A small response
	// limit must not bypass the combined edge budget.
	seed := "WITH children AS (INSERT INTO public." + pgManagedIdent(tableName(f.left.ID)) +
		" (tenant_id,id,etag," + pgManagedIdent(columnName(testFieldCode)) + "," + pgManagedIdent(columnName(testFieldDept)) + ")" +
		" SELECT $1,gen_random_uuid()::text,gen_random_uuid()::text,n::text,'D' FROM generate_series(1,$2::int) AS seq(n)" +
		" RETURNING tenant_id,id) INSERT INTO public." + pgManagedIdent(linkTableName(f.edge.ID)) +
		" (tenant_id,id,source_id,target_id,etag) SELECT tenant_id,gen_random_uuid()::text,$3,id,gen_random_uuid()::text FROM children"
	if _, err := f.engine.DB().ExecContext(t.Context(), seed, f.left.TenantID, maxTopologyEdges, root); err != nil {
		t.Fatalf("seed edge budget: %T", err)
	}
	path := "/data/links/" + f.edge.ID + "/neighborhood?direction=out&depth=1&limit=1&instanceId=" + root
	if out := f.get(t, path); !out.Truncated || len(out.Nodes) != 2 || len(out.Edges) != 1 {
		t.Fatal("expected a truncated neighborhood at the exact edge budget")
	}
	f.tree.connect(t, c.LinkInstance{SourceID: root, TargetID: tail})
	f.reject(t, path+"&additionalLinkId="+f.tree.edge.ID, 422, "link_topology_budget")
	f.reject(t, path+"&additionalLinkId="+f.tree.edge.ID+"&targetInstanceId="+tail, 422, "link_topology_budget")
}
