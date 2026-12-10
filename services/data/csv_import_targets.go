package data

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

type csvChunkTarget struct {
	SchemaID string           `json:"schemaId"`
	ETag     string           `json:"schemaEtag"`
	Mapped   *mappedCSVTarget `json:"mapped,omitempty"`
}

type csvTargetPlan struct {
	Chunks []csvChunkTarget `json:"chunks"`
}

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
	if !input.MultiSource {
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
	for _, chunk := range input.Chunks {
		first := chunk[0]
		plan.Chunks = append(plan.Chunks, csvChunkTarget{SchemaID: first.SchemaID, ETag: first.SchemaETag, Mapped: targets[first.SchemaID]})
	}
	return json.Marshal(plan)
}
