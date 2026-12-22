package data

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

type csvChunkTarget struct {
	SchemaID string                    `json:"schemaId"`
	ETag     string                    `json:"schemaEtag"`
	Mapped   *mappedCSVTarget          `json:"mapped,omitempty"`
	Links    []c.TransactionLinkCreate `json:"links,omitempty"`
}

type csvTargetPlan struct {
	Chunks []csvChunkTarget `json:"chunks"`
}

const csvClearCurrentLinksSQL = "JSON_REMOVE(mapped_target,CONCAT('$.chunks[',next_chunk,'].links'))"

// Remove only business inputs: the per-model directory and source identities
// must remain available for pending receipt recovery and job filtering. The
// bounded paths also leave legacy single-source JSON and SQL NULL unchanged.
var csvClearAllLinksSQL = func() string {
	paths := make([]string, maxCSVImportChunks)
	for i := range paths {
		paths[i] = fmt.Sprintf("'$.chunks[%d].links'", i)
	}
	return "JSON_REMOVE(mapped_target," + strings.Join(paths, ",") + ")"
}()

// Old mapped jobs store a single source identity object. Old managed jobs
// use SQL NULL. Both continue using the original request and receipt keys.
func csvTargetAt(raw []byte, index int, schema, etag string) (csvChunkTarget, error) {
	target := csvChunkTarget{SchemaID: schema, ETag: etag}
	if len(raw) == 0 {
		return target, nil
	}
	var plan csvTargetPlan
	if err := json.Unmarshal(raw, &plan); err != nil {
		return target, err
	}
	if plan.Chunks != nil {
		if index < 0 || index >= len(plan.Chunks) {
			return target, errors.New("invalid CSV target index")
		}
		target = plan.Chunks[index]
		if !uuidPattern.MatchString(target.SchemaID) || target.ETag == "" {
			return target, errors.New("invalid CSV target schema")
		}
	} else {
		if err := json.Unmarshal(raw, &target.Mapped); err != nil {
			return target, err
		}
		if target.Mapped == nil {
			return target, errors.New("invalid CSV target")
		}
	}
	if target.Mapped != nil && (!uuidPattern.MatchString(target.Mapped.SourceID) || len(target.Mapped.Identity) != 64) {
		return target, errors.New("invalid CSV source binding")
	}
	return target, nil
}

func (h *handler) bindCSVTargets(ctx context.Context, tx *sql.Tx, p c.Principal, input c.CSVImportRequest) ([]byte, error) {
	if !input.MultiSource && len(input.Links) == 0 {
		target, err := h.checkCSVImportTarget(ctx, tx, p, input.SchemaID, input.ETag)
		if err != nil || target == nil {
			return nil, err
		}
		return json.Marshal(target)
	}
	// Acquire all model gates in stable order, before accepting any data.
	etags := map[string]string{}
	var ids []string
	for _, chunk := range input.Chunks {
		first := chunk[0]
		if previous, ok := etags[first.SchemaID]; ok {
			if previous != first.SchemaETag {
				return nil, problem(422, "invalid_csv_import", "同一模型各块须使用相同定义摘要")
			}
		} else {
			ids = append(ids, first.SchemaID)
			etags[first.SchemaID] = first.SchemaETag
		}
	}
	sort.Strings(ids)
	targets := map[string]*mappedCSVTarget{}
	for _, id := range ids {
		target, err := h.checkCSVImportTarget(ctx, tx, p, id, etags[id])
		if err != nil {
			return nil, err
		}
		targets[id] = target
	}
	plan := csvTargetPlan{}
	for i, chunk := range input.Chunks {
		first := chunk[0]
		var links []c.TransactionLinkCreate
		if len(input.Links) > 0 {
			links = input.Links[i]
		}
		if len(links) > 0 {
			if targets[first.SchemaID] != nil {
				return nil, problem(422, "import_links_unsupported", "来源映射导入暂不支持附带托管关系")
			}
			if err := h.validateCSVLinks(ctx, tx, p, chunk, links, true); err != nil {
				return nil, err
			}
		}
		plan.Chunks = append(plan.Chunks, csvChunkTarget{SchemaID: first.SchemaID, ETag: first.SchemaETag, Mapped: targets[first.SchemaID], Links: links})
	}
	return json.Marshal(plan)
}

func validateCSVLinkShape(chunk []c.TransactionOperation, links []c.TransactionLinkCreate) error {
	if len(chunk)+len(links) > c.MaxBulkWriteItems {
		return problem(422, "invalid_import_links", "对象与关系每块合计最多100项")
	}
	keys := map[string]bool{}
	for _, row := range chunk {
		keys[row.ClientKey] = true
	}
	for _, link := range links {
		if link.LinkETag != "" || link.Values != nil {
			return problem(422, "invalid_import_links", "文件导入不支持关系属性和关系定义标记")
		}
		if link.ContextID != "" || link.ContextRef != nil || (link.Source.ClientKey == "") == (link.Target.ClientKey == "") {
			return problem(422, "invalid_import_links", "导入关系须连接本块新对象和一个已有对象")
		}
		newEnd, oldEnd := link.Source, link.Target
		if newEnd.ClientKey == "" {
			newEnd, oldEnd = oldEnd, newEnd
		}
		if !keys[newEnd.ClientKey] || newEnd.ID != "" || oldEnd.ClientKey != "" || !uuidPattern.MatchString(oldEnd.ID) {
			return problem(422, "invalid_import_links", "导入关系端点无效或不属于本块")
		}
	}
	return nil
}

func (h *handler) validateCSVLinks(ctx context.Context, tx *sql.Tx, p c.Principal, chunk []c.TransactionOperation, links []c.TransactionLinkCreate, visible bool) error {
	if err := validateCSVLinkShape(chunk, links); err != nil {
		return err
	}
	if len(links) == 0 {
		return nil
	}
	body := c.WriteTransactionRequest{Operations: chunk, Links: links}
	operations, schemas, err := h.prepareWriteTransaction(ctx, p, body)
	if err != nil {
		return err
	}
	prepared, schemas, err := h.prepareTransactionLinks(ctx, p, body, operations, schemas)
	if err != nil {
		return err
	}
	if h.platformPostgres() {
		// Match transaction admission for both the new and existing endpoints.
		for _, model := range schemas {
			if err := validatePostgresMutation(model.Definition); err != nil {
				return err
			}
		}
	}
	for _, link := range prepared {
		definition := link.current.Definition.Link
		if definition.ContextSchemaID != "" || definition.Topology != "" || definition.Ordered || len(definition.Properties) > 0 {
			return problem(422, "import_links_unsupported", "导入关系不能包含上下文、拓扑、业务顺序或关系属性")
		}
		if !visible {
			continue
		}
		id, current, decision := link.request.Source.ID, link.plan.source, link.sourceDecision
		if id == "" {
			id, current, decision = link.request.Target.ID, link.plan.target, link.targetDecision
		}
		_, err := selectManagedInstance(ctx, tx, current.Definition, p.TenantID, id, decision.RowFilter, false, link.plan.postgres)
		if err != nil {
			return err
		}
	}
	return h.recheckTransactionLinks(ctx, p, prepared)
}

func csvSetChunkLinks(raw []byte, index int, chunks [][]c.TransactionOperation, schema, etag string, links []c.TransactionLinkCreate) ([]byte, error) {
	plan := csvTargetPlan{}
	for i := range chunks {
		target, err := csvTargetAt(raw, i, schema, etag)
		if err != nil {
			return nil, err
		}
		if i == index {
			target.Links = links
		}
		plan.Chunks = append(plan.Chunks, target)
	}
	return json.Marshal(plan)
}
