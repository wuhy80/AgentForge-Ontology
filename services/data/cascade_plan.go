package data

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

type cascadePlan struct {
	Batch   bool `json:",omitempty"`
	Nodes   []c.CascadeDeleteNode
	Objects []string
	Edges   []string
	Scope   string
	Expires int64
}

type cascadeAccess struct {
	h          *handler
	operations []preparedTransactionOperation
	schemas    []c.CurrentDefinition
	links      []preparedTransactionLink
	read       map[string]c.Decision
	query      map[string]c.Decision
	parts      map[string]c.Decision
}

// The root check and the locked tree inspection must apply both row policies
// using the same platform as the eventual delete.
func (s *platformMutationStore) cascadeRow(ctx context.Context, id string, read c.Decision, decisions mutationDecisions) (c.Instance, error) {
	row, err := selectManagedInstance(ctx, s.tx, s.current.Definition, s.p.TenantID, id, read.RowFilter, false, s.postgres())
	if err != nil {
		return c.Instance{}, err
	}
	if err = mutationCheckOld(ctx, s, s.current.Definition.Schema, row, decisions.relevant("instance.delete"), false); err != nil {
		return c.Instance{}, err
	}
	return row, nil
}

func (h *handler) checkCascadeSession(ctx context.Context, p c.Principal, session string) error {
	actual, err := h.executionTransactionPrincipal(ctx, c.SessionCheck{Method: http.MethodGet, SessionFingerprint: session})
	if err != nil {
		return err
	}
	if actual.Subject != p.Subject || actual.TenantID != p.TenantID {
		return problem(403, "unauthenticated", "请重新登录后预览")
	}
	return nil
}

// Check root visibility before examining the tenant's composition registry.
func (h *handler) cascadeRoot(ctx context.Context, p c.Principal, root c.CascadeDeleteNode, etag string) error {
	current, decisions, err := h.prepareMutation(ctx, p, root.SchemaID, "delete", "")
	if err != nil {
		return err
	}
	read, err := h.authorize(ctx, p, "instance.read", root.SchemaID)
	if err != nil {
		return err
	}
	if current.Definition.ID != root.SchemaID || current.Definition.Schema.StorageBinding != nil || current.Definition.Schema.StorageLayout != "single" {
		return problem(422, "cascade_storage", "级联删除仅支持平台托管单表")
	}
	if h.platformPostgres() {
		if err := validatePostgresMutation(current.Definition); err != nil {
			return err
		}
	}
	return h.withCascadeTx(ctx, func(tx *sql.Tx) error {
		if err := h.readGate(ctx, tx, p, current); err != nil {
			return err
		}
		store := platformMutationStore{h: h, tx: tx, p: p, current: current}
		row, err := store.cascadeRow(ctx, root.ID, read, decisions)
		if err != nil {
			return err
		}
		if row.ETag != etag {
			return problem(412, "precondition_failed", "整体已变化，请重新读取")
		}
		return nil
	})
}

func cascadeIntent(plan cascadePlan) c.WriteTransactionRequest {
	body := c.WriteTransactionRequest{}
	for i, n := range plan.Nodes {
		// Preview uses identity-shaped provisional tags only to validate the
		// request structure. No mutation is run until all actual tags are signed.
		tag := n.ID
		if len(plan.Objects) != 0 {
			tag = plan.Objects[i]
		}
		body.Operations = append(body.Operations, c.TransactionOperation{ClientKey: "object-" + strconv.Itoa(i), Operation: "delete", SchemaID: n.SchemaID, ID: n.ID, IfMatch: strconv.Quote(tag)})
		if i != 0 {
			edgeTag := n.EdgeID
			if len(plan.Edges) != 0 {
				edgeTag = plan.Edges[i-1]
			}
			body.LinkDeletes = append(body.LinkDeletes, c.TransactionLinkDelete{ClientKey: "edge-" + strconv.Itoa(i), LinkID: n.LinkID, ID: n.EdgeID, IfMatch: strconv.Quote(edgeTag)})
		}
	}
	return body
}

func (h *handler) cascadeAccess(ctx context.Context, p c.Principal, plan cascadePlan) (cascadeAccess, string, error) {
	a := cascadeAccess{h: h, read: map[string]c.Decision{}, query: map[string]c.Decision{}, parts: map[string]c.Decision{}}
	body := cascadeIntent(plan)
	var err error
	a.operations, a.schemas, err = h.prepareWriteTransaction(ctx, p, body)
	if err != nil {
		return a, "", err
	}
	a.links, a.schemas, err = h.prepareTransactionLinks(ctx, p, body, a.operations, a.schemas)
	if err != nil {
		return a, "", err
	}
	targets := map[string]bool{}
	for _, m := range a.schemas {
		targets[m.Definition.ID] = true
	}
	scope := map[string]string{}
	state := a.operations[0].decisions["instance.delete"].State
	for _, m := range a.schemas {
		id := m.Definition.ID
		if m.Definition.Schema.StorageBinding != nil || m.Definition.Schema.StorageLayout != "single" {
			return a, "", cascadeBlocked()
		}
		if h.platformPostgres() {
			if err := validatePostgresMutation(m.Definition); err != nil {
				return a, "", err
			}
		}
		decision, err := h.authorize(ctx, p, "instance.read", id)
		if err != nil {
			return a, "", err
		}
		if err = validateWriteContext(m, []c.Decision{decision}, targets); err != nil {
			return a, "", err
		}
		if decision.State != state {
			return a, "", cascadeChanged()
		}
		a.read[id] = decision
		scope["schema:"+id] = m.ETag
	}
	for i, op := range a.operations {
		scope["operation:"+strconv.Itoa(i)] = digest(op.decisions)
	}
	for i, link := range a.links {
		d := link.current.Definition
		n := plan.Nodes[i+1]
		if !d.Link.Composition || !d.Link.CascadeDeleteParts || d.Link.SourceSchemaID != n.ParentSchemaID || d.Link.TargetSchemaID != n.SchemaID {
			return a, "", cascadeBlocked()
		}
		// A preview enumerates related records, so apply the same collection
		// visibility as a forward relationship query in addition to per-row reads.
		if _, ok := a.parts[n.SchemaID]; !ok {
			part, err := h.authorize(ctx, p, "instance.query", n.SchemaID)
			if err != nil {
				return a, "", err
			}
			if err = validateWriteContext(link.plan.target, []c.Decision{part}, targets); err != nil {
				return a, "", err
			}
			if part.State != state {
				return a, "", cascadeChanged()
			}
			a.parts[n.SchemaID] = part
		}
		scope["edge:"+strconv.Itoa(i)] = digest(transactionLinkAuthorization(link))
		scope["link:"+d.ID] = link.current.ETag
		if _, ok := a.query[d.ID]; ok {
			continue
		}
		decision, err := h.authorizeLink(ctx, p, "link.query", d.ID)
		if err != nil {
			return a, "", err
		}
		if err = validateWriteContext(link.plan.source, []c.Decision{decision}, targets); err != nil {
			return a, "", err
		}
		if decision.State != state {
			return a, "", cascadeChanged()
		}
		a.query[d.ID] = decision
	}
	return a, digest([]any{scope, a.read, a.query, a.parts}), nil
}

// Link receipt replay has already checked endpoint identities and individual
// read rights. Check collection visibility for historical and recreated parts.
func (a cascadeAccess) checkHistoricalParts(ctx context.Context, tx *sql.Tx, p c.Principal, saved transactionSaved) error {
	for i, edge := range saved.LinkDeletes {
		model := a.links[i].plan.target
		filter := a.parts[model.Definition.ID].RowFilter
		if filter == nil {
			continue
		}
		store := &platformMutationStore{h: a.h, tx: tx, p: p, current: model}
		if err := checkMutationRow(ctx, store, model.Definition.Schema, edge.Target.Values, filter); err != nil {
			return err
		}
		current, ok, err := store.Lookup(ctx, mutationMatch{ID: edge.Target.ID})
		if err != nil {
			return err
		}
		if ok {
			if err = checkMutationRow(ctx, store, model.Definition.Schema, current.Values, filter); err != nil {
				return err
			}
		}
	}
	return nil
}

func (h *handler) cascadeRecheck(ctx context.Context, p c.Principal, session string, a cascadeAccess) error {
	if err := h.recheckWriteTransaction(ctx, p, a.operations, nil); err != nil {
		return err
	}
	if err := h.recheckTransactionLinks(ctx, p, a.links); err != nil {
		return err
	}
	for id, decision := range a.read {
		if err := h.recheck(ctx, p, "instance.read", id, decision); err != nil {
			return err
		}
	}
	for id, decision := range a.parts {
		if err := h.recheck(ctx, p, "instance.query", id, decision); err != nil {
			return err
		}
	}
	for id, decision := range a.query {
		if err := h.recheckLink(ctx, p, "link.query", id, decision); err != nil {
			return err
		}
	}
	return h.checkCascadeSession(ctx, p, session)
}

func (h *handler) cascadeGates(ctx context.Context, tx *sql.Tx, p c.Principal, a cascadeAccess, preview bool) error {
	for _, current := range append(append([]c.CurrentDefinition{}, a.schemas...), transactionLinkGates(a.links)...) {
		if err := h.checkGate(ctx, tx, p, current, preview); err != nil {
			return err
		}
	}
	return nil
}

// All involved Schema gates are held. Recompute the complete scope and check
// real FK references before deleting anything. Preview makes no trial writes.
func inspectCascade(ctx context.Context, tx *sql.Tx, p c.Principal, a cascadeAccess, plan cascadePlan, etag string) (cascadePlan, error) {
	postgres := a.h.platformPostgres()
	nodes, err := cascadeTree(ctx, tx, p.TenantID, plan.Nodes[0], plan.Batch, postgres)
	if err != nil {
		return plan, err
	}
	if digest(nodes) != digest(plan.Nodes) {
		return plan, cascadeChanged()
	}
	observed := cascadePlan{Nodes: nodes, Expires: plan.Expires, Scope: plan.Scope, Batch: plan.Batch}
	budget := jsonBudget{remaining: c.MaxDataResponseBytes - 1}
	for i, op := range a.operations {
		n := nodes[i]
		store := platformMutationStore{h: a.h, tx: tx, p: p, current: op.current}
		row, err := store.cascadeRow(ctx, n.ID, a.read[n.SchemaID], op.decisions)
		if err != nil {
			return plan, err
		}
		if i == 0 && row.ETag != etag {
			return plan, problem(412, "precondition_failed", "整体已变化，请重新读取")
		}
		if err = budget.add(row); err != nil {
			return plan, err
		}
		if err = cascadeComputation(ctx, tx, p.TenantID, op.current.Definition, n.ID, postgres); err != nil {
			return plan, err
		}
		observed.Objects = append(observed.Objects, row.ETag)
		if i > 0 {
			if err = checkMutationRow(ctx, &store, op.current.Definition.Schema, row.Values, a.parts[n.SchemaID].RowFilter); err != nil {
				return plan, err
			}
			var source, target, tag string
			lookup := "SELECT source_id,target_id,etag FROM " + quote(linkTableName(n.LinkID)) + " WHERE tenant_id=? AND id=?"
			err = scanWrite(ctx, tx, managedSQL(lookup, postgres), []any{p.TenantID, n.EdgeID}, &source, &target, &tag)
			if errors.Is(err, sql.ErrNoRows) || err == nil && (source != n.ParentID || target != n.ID) {
				return plan, cascadeBlocked()
			}
			if err != nil {
				return plan, err
			}
			observed.Edges = append(observed.Edges, tag)
		}
	}
	if err = cascadeReferences(ctx, tx, p.TenantID, nodes, postgres); err != nil {
		return plan, err
	}
	return observed, nil
}

func (h *handler) previewCascade(ctx context.Context, p c.Principal, session string, root c.CascadeDeleteNode, etag string) (c.CascadeDeletePreview, error) {
	return h.previewCascadeMode(ctx, p, session, root, etag, false)
}

func (h *handler) previewCascadeMode(ctx context.Context, p c.Principal, session string, root c.CascadeDeleteNode, etag string, batch bool) (c.CascadeDeletePreview, error) {
	var result c.CascadeDeletePreview
	if err := h.cascadeRoot(ctx, p, root, etag); err != nil {
		return result, err
	}
	nodes, err := cascadeTree(ctx, h.cfg.Engine.DB(), p.TenantID, root, batch, h.platformPostgres())
	if err != nil {
		return result, err
	}
	if batch && len(nodes) <= c.MaxCascadeAtomicObjects {
		return result, problem(409, "cascade_batch_unneeded", "当前范围已可单笔删除，请重新预览完整范围")
	}
	plan := cascadePlan{Nodes: nodes, Batch: batch}
	a, scope, err := h.cascadeAccess(ctx, p, plan)
	if err != nil {
		return result, err
	}
	plan.Scope = scope
	err = h.withCascadeTx(ctx, func(tx *sql.Tx) error {
		if err := h.cascadeGates(ctx, tx, p, a, true); err != nil {
			return err
		}
		inspectCtx := ctx
		if !h.platformPostgres() && len(nodes) > 1 {
			inspectCtx = withWriteStatements(ctx, tx)
		}
		inspected, err := inspectCascade(inspectCtx, tx, p, a, plan, etag)
		if err != nil {
			return err
		}
		if err = h.cascadeRecheck(ctx, p, session, a); err != nil {
			return err
		}
		plan = inspected
		return nil
	})
	if err != nil {
		return result, err
	}
	expires := time.Now().UTC().Add(5 * time.Minute)
	plan.Expires = expires.Unix()
	confirmation, err := h.signCascade(p, session, plan)
	if err != nil {
		return result, err
	}
	if len(confirmation) > maxCascadeConfirmation {
		return result, cascadeBudget()
	}
	result = c.CascadeDeletePreview{ObjectCount: len(nodes), LinkCount: len(nodes) - 1, MaxDepth: nodes[len(nodes)-1].Depth, Objects: nodes, Confirmation: confirmation, ExpiresAt: expires.Format(time.RFC3339)}
	if batch {
		result.BatchObjectCount = len(nodes) - c.MaxCascadeAtomicObjects
		result.BatchLinkCount = result.BatchObjectCount
	}
	return result, nil
}
