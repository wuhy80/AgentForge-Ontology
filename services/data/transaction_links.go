package data

import (
	"context"
	"database/sql"
	"sort"
	"strings"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

type preparedTransactionLink struct {
	request                                  c.TransactionLinkCreate
	deletion                                 *c.TransactionLinkDelete
	current                                  c.CurrentDefinition
	plan                                     *linkPlan
	decision, sourceDecision, targetDecision c.Decision
}

// Endpoint snapshots remain private in the same budgeted receipt. Replay checks
// both historical and current row visibility before returning relation identity.
type transactionSavedLink struct {
	Result        c.TransactionLinkResult `json:"result"`
	Source        c.Instance              `json:"source"`
	Target        c.Instance              `json:"target"`
	Authorization map[string]string       `json:"authorization,omitempty"`
}

func transactionEndpoint(endpoint c.TransactionEndpoint, schemaID string, operations map[string]c.TransactionOperation) (c.TransactionEndpoint, error) {
	if (endpoint.ID == "") == (endpoint.ClientKey == "") {
		return endpoint, problem(422, "invalid_transaction_endpoint", "关系端点须选择实例 ID 或对象操作 clientKey")
	}
	if endpoint.ID != "" {
		if !uuidPattern.MatchString(endpoint.ID) {
			return endpoint, problem(422, "invalid_transaction_endpoint", "关系端点须为 UUID")
		}
		endpoint.ID = strings.ToLower(endpoint.ID)
		return endpoint, nil
	}
	op, found := operations[endpoint.ClientKey]
	if !validWriteKey(endpoint.ClientKey) || !found || op.SchemaID != schemaID || op.Operation != "create" && op.Operation != "upsert" {
		return endpoint, problem(422, "invalid_transaction_endpoint", "关系端点引用须指向对应模型的 create/upsert 项")
	}
	return endpoint, nil
}

func (h *handler) prepareTransactionLinks(ctx context.Context, p c.Principal, body c.WriteTransactionRequest, mutations []preparedTransactionOperation, schemas []c.CurrentDefinition) ([]preparedTransactionLink, []c.CurrentDefinition, error) {
	if len(body.Links)+len(body.LinkDeletes) == 0 {
		return nil, schemas, nil
	}
	operations := map[string]c.TransactionOperation{}
	clients, targets := map[string]bool{}, map[string]bool{}
	definitions := map[string]c.CurrentDefinition{}
	state := ""
	for _, op := range body.Operations {
		operations[op.ClientKey], clients[op.ClientKey], targets[op.SchemaID] = op, true, true
	}
	for _, current := range schemas {
		definitions[current.Definition.ID] = current
	}
	for _, mutation := range mutations {
		for _, decision := range mutation.decisions {
			state = decision.State
		}
	}
	requests := append([]c.TransactionLinkCreate(nil), body.Links...)
	for _, deletion := range body.LinkDeletes {
		requests = append(requests, c.TransactionLinkCreate{LinkID: deletion.LinkID, ClientKey: deletion.ClientKey, ContextID: deletion.ContextID})
	}
	deleted := map[string]bool{}
	links := make([]preparedTransactionLink, 0, len(requests))
	for i, request := range requests {
		var deletion *c.TransactionLinkDelete
		operation := "link.create"
		if i >= len(body.Links) {
			copy := body.LinkDeletes[i-len(body.Links)]
			deletion, operation = &copy, "link.delete"
			etag := bareETag(copy.IfMatch)
			if !uuidPattern.MatchString(copy.ID) || len(copy.IfMatch) != 38 || copy.IfMatch != `"`+etag+`"` || !uuidPattern.MatchString(etag) {
				return nil, nil, problem(422, "invalid_transaction_link_delete", "删除关系需要实例 UUID 和带引号的强 If-Match")
			}
			key := copy.LinkID + ":" + strings.ToLower(copy.ID)
			if deleted[key] {
				return nil, nil, problem(422, "duplicate_transaction_link", "同一关系实例不能重复删除")
			}
			deleted[key] = true
			deletion.ID = strings.ToLower(deletion.ID)
		}
		if !validWriteKey(request.ClientKey) || clients[request.ClientKey] {
			return nil, nil, problem(422, "invalid_client_key", "对象和关系项目的 clientKey 须在整笔事务内唯一")
		}
		clients[request.ClientKey] = true
		if !uuidPattern.MatchString(request.LinkID) {
			return nil, nil, problem(422, "invalid_transaction_link", "关系事务须使用稳定 Link ID")
		}
		current, err := h.currentLinkWithScope(ctx, p, request.LinkID, request.ContextID, request.ContextRef)
		if err != nil {
			return nil, nil, err
		}
		if current.Definition.ID != request.LinkID {
			return nil, nil, problem(503, "metadata_unavailable", "关系权威响应标识不匹配")
		}
		decision, err := h.authorizeLink(ctx, p, operation, request.LinkID)
		if err != nil {
			return nil, nil, err
		}
		if current.Definition.Link.StorageBinding.Mode != "managed" {
			return nil, nil, problem(422, "transaction_link_storage_unsupported", "关系事务仅支持默认平台 managed Link")
		}
		if deletion == nil {
			if len(request.Values) > 0 && request.LinkETag == "" {
				return nil, nil, problem(422, "missing_link_etag", "写入关系属性需要当前关系定义的 linkEtag")
			}
			if request.LinkETag != "" && request.LinkETag != current.ETag {
				return nil, nil, problem(409, "definition_changed", "目标关系定义已改变，请重新预检")
			}
			if request.LinkETag != "" {
				rel := current.Definition.Link
				if len(rel.Properties) == 0 {
					return nil, nil, problem(422, "unsupported_transaction_link_properties", "事务属性写入需要已声明属性的托管关系")
				}
				if err := validateCreateEdgeValues(current.Definition.Link, decision, request.Values); err != nil {
					return nil, nil, &transactionFieldError{cause: err, clientKey: request.ClientKey}
				}
			}
			request.ValidFrom, request.ValidTo, err = c.NormalizeLinkValidity(current.Definition.Link.Temporal, request.ValidFrom, request.ValidTo)
			if err != nil {
				return nil, nil, problem(422, "invalid_link_validity", err.Error())
			}
		}
		plan, err := h.linkPlanWithScope(ctx, p, current, request.ContextID, request.ContextRef)
		if err != nil {
			return nil, nil, err
		}
		sourceDecision, err := h.authorize(ctx, p, "instance.read", plan.source.Definition.ID)
		if err != nil {
			return nil, nil, err
		}
		targetDecision, err := h.authorize(ctx, p, "instance.read", plan.target.Definition.ID)
		if err != nil {
			return nil, nil, err
		}
		decisions := []c.Decision{decision, sourceDecision, targetDecision}
		if model := plan.contextModel; model != nil {
			if ref := request.ContextRef; ref != nil {
				if _, err := transactionEndpoint(c.TransactionEndpoint{ClientKey: ref.ClientKey}, model.Definition.ID, operations); err != nil {
					return nil, nil, err
				}
			}
			decisions = append(decisions, plan.contextDecision)
			if previous, found := definitions[model.Definition.ID]; found && previous.ETag != model.ETag {
				return nil, nil, problem(409, "definition_changed", "上下文模型已改变")
			}
			definitions[model.Definition.ID] = *model
			if err := validateWriteContext(*model, []c.Decision{plan.contextDecision}, targets); err != nil {
				return nil, nil, err
			}
		}
		for _, d := range decisions {
			if state != "" && state != d.State {
				return nil, nil, problem(409, "authorization_changed", "事务授权状态已改变")
			}
			state = d.State
		}
		for _, endpoint := range []struct {
			current  c.CurrentDefinition
			decision c.Decision
		}{{plan.source, sourceDecision}, {plan.target, targetDecision}} {
			if previous, found := definitions[endpoint.current.Definition.ID]; found && previous.ETag != endpoint.current.ETag {
				return nil, nil, problem(409, "definition_changed", "事务端点模型已改变")
			}
			definitions[endpoint.current.Definition.ID] = endpoint.current
			if err := validateWriteContext(endpoint.current, []c.Decision{decision, endpoint.decision}, targets); err != nil {
				return nil, nil, err
			}
		}
		if deletion == nil {
			request.Source, err = transactionEndpoint(request.Source, plan.source.Definition.ID, operations)
			if err == nil {
				request.Target, err = transactionEndpoint(request.Target, plan.target.Definition.ID, operations)
			}
		}
		if err != nil {
			return nil, nil, err
		}
		links = append(links, preparedTransactionLink{request: request, deletion: deletion, current: current, plan: plan, decision: decision, sourceDecision: sourceDecision, targetDecision: targetDecision})
	}
	schemas = make([]c.CurrentDefinition, 0, len(definitions))
	for _, current := range definitions {
		schemas = append(schemas, current)
	}
	sort.Slice(schemas, func(i, j int) bool { return schemas[i].Definition.ID < schemas[j].Definition.ID })
	return links, schemas, nil
}

// All endpoint Schema gates precede all Link gates, matching standalone Link
// writes/publication. Sorting every definition together would invert that order.
func transactionLinkGates(links []preparedTransactionLink) []c.CurrentDefinition {
	seen := map[string]bool{}
	gates := []c.CurrentDefinition{}
	for _, link := range links {
		if !seen[link.current.Definition.ID] {
			gates = append(gates, link.current)
			seen[link.current.Definition.ID] = true
		}
	}
	sort.Slice(gates, func(i, j int) bool { return gates[i].Definition.ID < gates[j].Definition.ID })
	return gates
}

func (h *handler) recheckTransactionLinks(ctx context.Context, p c.Principal, links []preparedTransactionLink) error {
	checked := map[string]bool{}
	for _, link := range links {
		operation := "link.create"
		if link.deletion != nil {
			operation = "link.delete"
		}
		if err := h.recheckLink(ctx, p, operation, link.current.Definition.ID, link.decision); err != nil {
			return err
		}
		for _, endpoint := range []struct {
			current  c.CurrentDefinition
			decision c.Decision
		}{{link.plan.source, link.sourceDecision}, {link.plan.target, link.targetDecision}} {
			if err := h.recheck(ctx, p, "instance.read", endpoint.current.Definition.ID, endpoint.decision); err != nil {
				return err
			}
		}
		models := []c.CurrentDefinition{link.current, link.plan.source, link.plan.target}
		if link.plan.contextModel != nil {
			models = append(models, *link.plan.contextModel)
			if err := h.recheckLinkContext(ctx, p, link.plan); err != nil {
				return err
			}
		}
		for _, before := range models {
			if checked[before.Definition.ID] {
				continue
			}
			fresh, err := h.current(ctx, p.TenantID, before.Definition.ID)
			if err != nil {
				return err
			}
			if fresh.Definition.ID != before.Definition.ID || fresh.ETag != before.ETag {
				return problem(409, "definition_changed", "事务关系或端点定义已改变")
			}
			checked[before.Definition.ID] = true
		}
	}
	return nil
}

func resolveTransactionEndpoint(endpoint c.TransactionEndpoint, schemaID string, completed map[string]c.Instance) (string, error) {
	if endpoint.ID != "" {
		return endpoint.ID, nil
	}
	instance, found := completed[endpoint.ClientKey]
	if !found || instance.SchemaID != schemaID || !uuidPattern.MatchString(instance.ID) {
		return "", problem(500, "transaction_reference_unresolved", "无法核对事务关系端点引用")
	}
	return instance.ID, nil
}

// The result stored for the referenced operation already contains the
// historical context row. Reuse it rather than duplicating it per edge.
// Never cache the resolved ID on the plan: a transaction retry may create
// a different row, and the request must keep its original fingerprint.
func (link preparedTransactionLink) resolveContext(ctx context.Context, tx *sql.Tx, p c.Principal, completed map[string]c.Instance) (string, error) {
	ref := link.request.ContextRef
	if ref == nil {
		return link.request.ContextID, nil
	}
	historical, ok := completed[ref.ClientKey]
	model := link.plan.contextModel
	if !ok || model == nil || historical.SchemaID != model.Definition.ID || !uuidPattern.MatchString(historical.ID) {
		return "", problem(500, "transaction_reference_unresolved", "无法核对上下文对象引用")
	}
	for _, field := range storedProperties(model.Definition.Schema.Properties) {
		if _, ok := historical.Values[field.ID]; !ok {
			return "", problem(409, "definition_changed", "上下文模型已改变，不能交付旧关系回执")
		}
	}
	filter := link.plan.contextDecision.RowFilter
	if err := checkPlatformRow(ctx, tx, model.Definition.Schema, historical.Values, filter, link.plan.postgres); err != nil {
		return "", err
	}
	if _, err := selectManagedFields(ctx, tx, model.Definition, nil, p.TenantID, historical.ID, filter, true, link.plan.postgres); err != nil {
		return "", err
	}
	return historical.ID, nil
}

func applyTransactionLinks(ctx context.Context, tx *sql.Tx, p c.Principal, links []preparedTransactionLink, saved *transactionSaved) ([]c.TransactionLinkResult, error) {
	completed := map[string]c.Instance{}
	for _, mutation := range saved.Items {
		if len(mutation.Items) == 1 {
			completed[mutation.Items[0].ClientKey] = mutation.Items[0].Instance
		}
	}
	results := make([]c.TransactionLinkResult, 0, len(links))
	for _, link := range links {
		if link.deletion != nil {
			continue
		}
		sourceID, err := resolveTransactionEndpoint(link.request.Source, link.plan.source.Definition.ID, completed)
		if err != nil {
			return nil, err
		}
		targetID, err := resolveTransactionEndpoint(link.request.Target, link.plan.target.Definition.ID, completed)
		if err != nil {
			return nil, err
		}
		postgres := link.plan.postgres
		source, err := selectManagedInstance(ctx, tx, link.plan.source.Definition, p.TenantID, sourceID, link.sourceDecision.RowFilter, true, postgres)
		if err != nil {
			return nil, err
		}
		target, err := selectManagedInstance(ctx, tx, link.plan.target.Definition, p.TenantID, targetID, link.targetDecision.RowFilter, true, postgres)
		if err != nil {
			return nil, err
		}
		contextID, err := link.resolveContext(ctx, tx, p, completed)
		if err != nil {
			return nil, err
		}
		out := c.LinkInstance{ValidFrom: link.request.ValidFrom, ValidTo: link.request.ValidTo, ID: c.NewID(), LinkID: link.current.Definition.ID, SourceID: sourceID, TargetID: targetID, ContextID: contextID, ETag: c.NewID()}
		if err = checkPlatformTopology(ctx, tx, link.current.Definition, contextID, &topologyEdge{sourceID, targetID}, true, postgres); err != nil {
			return nil, &transactionFieldError{cause: err, clientKey: link.request.ClientKey}
		}
		if err = checkPlatformTemporalEdge(ctx, tx, p, link.current.Definition.Link, out, postgres); err != nil {
			return nil, &transactionFieldError{cause: err, clientKey: link.request.ClientKey}
		}
		if err = claimComposition(ctx, tx, link.current.Definition, out); err != nil {
			return nil, &transactionFieldError{cause: err, clientKey: link.request.ClientKey}
		}
		// Only the storage write receives values. Receipts and events expose
		// edge identity, even for a caller with write-only fields.
		edge := out
		edge.Values = link.request.Values
		if err = insertPlatformEdge(ctx, tx, p, edge, link.current.Definition.Link.Ordered, 0, postgres); err != nil {
			return nil, err
		}
		if err = emitLink(ctx, tx, p, link.plan, "link.created", out); err != nil {
			return nil, err
		}
		result := c.TransactionLinkResult{ClientKey: link.request.ClientKey, Instance: out}
		saved.Links = append(saved.Links, transactionSavedLink{Result: result, Source: source, Target: target})
		budget := jsonBudget{remaining: c.MaxDataResponseBytes - 1}
		if err = budget.add(saved); err != nil {
			return nil, err
		}
		results = append(results, result)
	}
	return results, nil
}

func replayTransactionLinks(ctx context.Context, tx *sql.Tx, p c.Principal, links []preparedTransactionLink, saved transactionSaved) ([]c.TransactionLinkResult, error) {
	creates := []preparedTransactionLink{}
	for _, link := range links {
		if link.deletion == nil {
			creates = append(creates, link)
		}
	}
	if len(creates) != len(saved.Links) {
		return nil, problem(500, "idempotency_corrupt", "无法核对原事务关系结果")
	}
	results := make([]c.TransactionLinkResult, 0, len(links))
	completed := map[string]c.Instance{}
	for _, mutation := range saved.Items {
		if len(mutation.Items) == 1 {
			completed[mutation.Items[0].ClientKey] = mutation.Items[0].Instance
		}
	}
	for i, link := range creates {
		postgres := link.plan.postgres
		history := saved.Links[i]
		out := history.Result.Instance
		if out.Values != nil {
			return nil, problem(500, "idempotency_corrupt", "事务关系回执不应含有属性值")
		}
		if out.ValidFrom != link.request.ValidFrom || out.ValidTo != link.request.ValidTo {
			return nil, problem(500, "idempotency_corrupt", "无法核对原事务关系有效时间")
		}
		sourceID, sourceErr := resolveTransactionEndpoint(link.request.Source, link.plan.source.Definition.ID, completed)
		targetID, targetErr := resolveTransactionEndpoint(link.request.Target, link.plan.target.Definition.ID, completed)
		contextID, err := link.resolveContext(ctx, tx, p, completed)
		if err != nil {
			return nil, err
		}
		if sourceErr != nil || targetErr != nil || !uuidPattern.MatchString(out.ID) || !uuidPattern.MatchString(out.ETag) || sourceID != out.SourceID || targetID != out.TargetID || out.ContextID != contextID || history.Result.ClientKey != link.request.ClientKey || out.LinkID != link.current.Definition.ID || history.Source.ID != out.SourceID || history.Target.ID != out.TargetID || history.Source.SchemaID != link.plan.source.Definition.ID || history.Target.SchemaID != link.plan.target.Definition.ID {
			return nil, problem(500, "idempotency_corrupt", "无法核对原事务关系结果")
		}
		for _, endpoint := range []struct {
			current    c.CurrentDefinition
			decision   c.Decision
			historical c.Instance
		}{{link.plan.source, link.sourceDecision, history.Source}, {link.plan.target, link.targetDecision, history.Target}} {
			for _, property := range storedProperties(endpoint.current.Definition.Schema.Properties) {
				if _, exists := endpoint.historical.Values[property.ID]; !exists {
					return nil, problem(409, "definition_changed", "端点模型已改变，不能交付旧关系回执")
				}
			}
			if err := checkPlatformRow(ctx, tx, endpoint.current.Definition.Schema, endpoint.historical.Values, endpoint.decision.RowFilter, postgres); err != nil {
				return nil, err
			}
			if _, err := selectManagedInstance(ctx, tx, endpoint.current.Definition, p.TenantID, endpoint.historical.ID, endpoint.decision.RowFilter, true, postgres); err != nil {
				return nil, err
			}
		}
		actualEdge, err := lockedPlatformEdge(ctx, tx, p, out.LinkID, out.ID, contextID, postgres)
		if err != nil {
			return nil, err
		}
		if actualEdge.SourceID != out.SourceID || actualEdge.TargetID != out.TargetID || actualEdge.ETag != out.ETag {
			return nil, problem(409, "link_changed", "关系实例已改变，不能交付旧回执")
		}
		if link.current.Definition.Link.Temporal {
			actual := c.LinkInstance{LinkID: out.LinkID, ID: out.ID}
			if err = readPlatformEdgeValidity(ctx, tx, p, &actual, false, postgres); err != nil {
				return nil, err
			}
			if actual.ValidFrom != out.ValidFrom || actual.ValidTo != out.ValidTo {
				return nil, problem(409, "link_changed", "关系有效时间已改变，不能交付旧回执")
			}
		}
		results = append(results, history.Result)
	}
	return results, nil
}
