package metadata

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"sort"
	"strings"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

type schemaFamilyPublication struct {
	pub       publicationRow
	manifest  c.SchemaFamilyMigration
	ancestors []c.CurrentDefinition
	planETag  string
	rootDraft string
	actor     string
}

type familyReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func familyHash(v any) string {
	raw, _ := json.Marshal(v)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func schemaFamilyPlanETag(f schemaFamilyPublication) string {
	members := append([]c.SchemaFamilyMigrationMember(nil), f.manifest.Members...)
	sort.Slice(members, func(i, j int) bool { return members[i].Definition.ID < members[j].Definition.ID })
	version := "schema-family-addition-v1"
	if f.manifest.ChangeKind == c.SchemaFamilyMetadataV1 {
		version = "schema-family-metadata-v1"
	} else if f.manifest.ChangeKind == c.SchemaFamilyAlterationV1 {
		version = "schema-family-alteration-v1"
	} else if f.manifest.ChangeKind == c.SchemaFamilyRetirementV1 {
		version = "schema-family-retirement-v1"
	} else if f.manifest.ChangeKind == c.SchemaFamilyRemovalV1 {
		version = "schema-family-removal-v1"
	} else if f.manifest.ChangeKind == c.SchemaFamilyCopyV1 {
		version = "schema-family-copy-v1"
	} else if f.manifest.ChangeKind == c.SchemaFamilyAbstractV1 {
		version = "schema-family-abstract-v1"
	} else if f.manifest.ChangeKind == c.SchemaFamilyReparentV1 {
		version = "schema-family-reparent-v1"
	}
	stamp := []any{version, members[0].Definition.TenantID, f.manifest.RootID, f.rootDraft}
	if f.manifest.ChangeKind != "" {
		stamp = append(stamp, f.manifest.ChangeKind)
	}
	for _, member := range members {
		stamp = append(stamp, []any{member.Definition.ID, member.Previous.ETag, member.Previous.Status, member.Digest})
		if f.manifest.ChangeKind == c.SchemaFamilyCopyV1 {
			stamp = append(stamp, member.Copies)
		}
	}
	for _, ancestor := range f.ancestors {
		stamp = append(stamp, []any{ancestor.Definition.ID, ancestor.ETag, ancestor.Status})
	}
	return familyHash(stamp)
}

func familyEmptyBody(r *http.Request) error {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1025))
	if err != nil || len(bytes.TrimSpace(raw)) != 0 {
		return problem(400, "invalid_schema_family_request", "此接口不接受请求正文")
	}
	return nil
}

func familyUnavailable() error {
	return problem(403, "schema_family_forbidden", "继承族范围无权访问或不可用")
}

func (h *handler) authorizeFamily(ctx context.Context, p c.Principal, f *schemaFamilyPublication, publish bool) error {
	for _, item := range f.manifest.Members {
		for _, operation := range []string{"definition.read", "definition.edit"} {
			if err := h.authorize(ctx, p, operation, item.Definition.ID, c.KindSchema); err != nil {
				var ae *apiError
				if errors.As(err, &ae) && ae.status == 403 {
					return familyUnavailable()
				}
				return err
			}
		}
		if publish {
			if err := h.authorize(ctx, p, "definition.publish", item.Definition.ID, c.KindSchema); err != nil {
				var ae *apiError
				if errors.As(err, &ae) && ae.status == 403 {
					return familyUnavailable()
				}
				return err
			}
		}
		if f.manifest.ChangeKind == c.SchemaFamilyRemovalV1 {
			raw, _ := json.Marshal(item.Previous.Definition)
			if err := h.authorizeSchemaDataChange(ctx, p, sql.NullString{String: string(raw), Valid: true}, item.Definition); err != nil {
				return err
			}
		}
		if f.manifest.ChangeKind == c.SchemaFamilyCopyV1 {
			sources := map[string]bool{}
			for _, instruction := range item.Copies {
				sources[instruction.SourceFieldID] = true
			}
			if err := h.authorizeSchemaBackfillSources(ctx, p, item.Definition.ID, sources); err != nil {
				return err
			}
		}
	}
	for _, ancestor := range f.ancestors {
		if err := h.authorize(ctx, p, "definition.read", ancestor.Definition.ID, c.KindSchema); err != nil {
			var ae *apiError
			if errors.As(err, &ae) && ae.status == 403 {
				return familyUnavailable()
			}
			return err
		}
	}
	return nil
}

func localFamilyDefinition(d c.Definition) c.Definition {
	return c.LocalSchemaDeclarations(d)
}

// Called with the tenant guard held. Current and draft descendants must both
// participate in discovery: an unpublished or disabled child is not invisible.
func (h *handler) buildSchemaFamily(ctx context.Context, tx *metadataTx, p c.Principal, id string, r *http.Request) (schemaFamilyPublication, error) {
	f := schemaFamilyPublication{actor: p.Subject}
	var count, size int64
	predicate := `tenant_id=? AND kind='schema' AND status<>'deleted' AND (id=? OR ` + tx.currentOrDraftDescendant() + `)`
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*),COALESCE(SUM(OCTET_LENGTH(current_json)),0)+COALESCE(SUM(OCTET_LENGTH(draft_json)),0) FROM af_meta_definitions WHERE "+predicate, p.TenantID, id, id, id).Scan(&count, &size); err != nil {
		return f, err
	}
	if count < 1 {
		return f, sql.ErrNoRows
	}
	if count > c.MaxSchemaFamily || size > c.MaxDataResponseBytes {
		return f, problem(422, "schema_family_budget", "继承族超过当前迁移预算")
	}
	rows, err := tx.QueryContext(ctx, "SELECT "+definitionColumns+" FROM af_meta_definitions WHERE "+predicate+" ORDER BY id FOR UPDATE", p.TenantID, id, id, id)
	if err != nil {
		return f, err
	}
	var records []definitionRow
	for rows.Next() {
		row, e := scanDefinition(rows)
		if e != nil {
			rows.Close()
			return f, e
		}
		records = append(records, row)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return f, err
	}
	var root *definitionRow
	current := map[string]c.Definition{}
	for i := range records {
		row := &records[i]
		for _, operation := range []string{"definition.read", "definition.edit"} {
			if err = h.authorize(ctx, p, operation, row.d.ID, c.KindSchema); err != nil {
				var ae *apiError
				if errors.As(err, &ae) && ae.status == 403 {
					return f, familyUnavailable()
				}
				return f, err
			}
		}
		if row.status != "active" || !row.current.Valid || row.d.ID != id && row.draft.Valid {
			return f, problem(409, "schema_family_context_changed", "继承族含未生效、停用或待处理的后代草稿，请先处理后重新预览")
		}
		old, e := parseDefinition(row.current)
		if e != nil || old.ID != row.d.ID || old.TenantID != p.TenantID || old.Schema == nil || digestDefinition(old) != row.currentDigest {
			return f, problem(503, "invalid_schema_family", "继承族当前快照不一致")
		}
		current[old.ID] = old
		if row.d.ID == id {
			root = row
		}
	}
	if root == nil || !root.draft.Valid {
		return f, problem(409, "schema_family_draft_required", "请先保存根模型的修改草稿")
	}
	if err = matchHeader(r, root.draftDigest); err != nil {
		return f, err
	}
	oldRoot := current[id]
	for _, ancestorID := range oldRoot.Schema.AncestorIDs {
		var raw sql.NullString
		var a c.CurrentDefinition
		if err = tx.QueryRowContext(ctx, "SELECT current_json,current_digest,status FROM af_meta_definitions WHERE tenant_id=? AND id=? AND status='active'", p.TenantID, ancestorID).Scan(&raw, &a.ETag, &a.Status); err != nil {
			return f, problem(409, "schema_family_context_changed", "外部祖先当前状态已改变")
		}
		a.Definition, err = parseDefinition(raw)
		if err != nil || a.Definition.ID != ancestorID || a.Definition.TenantID != p.TenantID || a.Definition.Schema == nil || digestDefinition(a.Definition) != a.ETag {
			return f, problem(503, "invalid_schema_family", "祖先快照不一致")
		}
		f.ancestors = append(f.ancestors, a)
	}
	// Verify the old effective snapshots against their authoritative parents.
	for _, row := range records {
		old := current[row.d.ID]
		if err = h.canonicalInheritedDefinition(ctx, tx, p, &old, false); err != nil {
			return f, err
		}
		if digestDefinition(old) != row.currentDigest {
			return f, problem(409, "schema_family_context_changed", "现有继承快照已漂移，请先修复")
		}
	}
	nextRoot, err := parseDefinition(root.draft)
	if err != nil || nextRoot.ID != id || nextRoot.TenantID != p.TenantID || nextRoot.Schema == nil {
		return f, problem(409, "draft_identity_mismatch", "根草稿身份与当前模型不一致")
	}
	if err = h.canonicalInheritedDefinition(ctx, tx, p, &nextRoot, false); err != nil {
		return f, err
	}
	if digestDefinition(nextRoot) != root.draftDigest {
		return f, problem(409, "schema_family_context_changed", "根草稿依赖已改变，请重新保存")
	}
	oldEnvelope, nextEnvelope := oldRoot, nextRoot
	oldEnvelope.Schema, nextEnvelope.Schema = nil, nil
	oldSchema, nextSchema := *oldRoot.Schema, *nextRoot.Schema
	oldSchema.Properties, oldSchema.Indexes, nextSchema.Properties, nextSchema.Indexes = nil, nil, nil, nil
	// Only a proven removal may change the root's local tombstone list.
	_, rootRemovalErr := c.ValidateSchemaFamilyRemoval(oldRoot, nextRoot)
	rootAbstractErr := c.ValidateSchemaFamilyAbstract(oldRoot, nextRoot, true)
	reparent := !reflect.DeepEqual(oldRoot.Schema.BaseSchemaRef, nextRoot.Schema.BaseSchemaRef)
	if reparent {
		if _, err = c.ValidateSchemaFamilyReparent(oldRoot, nextRoot); err != nil {
			return f, problem(422, "schema_family_reparent_unsupported", err.Error())
		}
		oldSchema.BaseSchemaRef, nextSchema.BaseSchemaRef = nil, nil
		oldSchema.AncestorIDs, nextSchema.AncestorIDs = nil, nil
		oldSchema.InheritedDroppedFields, nextSchema.InheritedDroppedFields = nil, nil
		oldSchema.RetainedDeclarations, nextSchema.RetainedDeclarations = nil, nil
		f.ancestors = nil
		contextIDs := map[string]bool{}
		for _, ancestorID := range append(append([]string(nil), oldRoot.Schema.AncestorIDs...), nextRoot.Schema.AncestorIDs...) {
			if contextIDs[ancestorID] {
				continue
			}
			contextIDs[ancestorID] = true
			var raw sql.NullString
			var a c.CurrentDefinition
			var draft bool
			if err = tx.QueryRowContext(ctx, "SELECT current_json,current_digest,status,draft_json IS NOT NULL FROM af_meta_definitions WHERE tenant_id=? AND id=? AND kind='schema'", p.TenantID, ancestorID).Scan(&raw, &a.ETag, &a.Status, &draft); err != nil || a.Status != "active" || draft {
				return f, problem(409, "schema_family_context_changed", "新旧祖先须已生效且没有未处理草稿")
			}
			a.Definition, err = parseDefinition(raw)
			if err != nil || a.Definition.ID != ancestorID || a.Definition.TenantID != p.TenantID || a.Definition.Schema == nil || digestDefinition(a.Definition) != a.ETag {
				return f, problem(503, "invalid_schema_family", "新旧祖先快照不一致")
			}
			f.ancestors = append(f.ancestors, a)
		}
		c.SortSchemaFamilyContext(f.ancestors)
		if err = checkReparentTargetFamilyBudget(ctx, tx, p.TenantID, nextRoot, records); err != nil {
			return f, err
		}
	}
	if rootRemovalErr == nil {
		oldSchema.DroppedFieldIDs, nextSchema.DroppedFieldIDs = nil, nil
	}
	if rootAbstractErr == nil {
		oldSchema.Abstract, nextSchema.Abstract = false, false
	}
	if !reflect.DeepEqual(oldEnvelope, nextEnvelope) || !reflect.DeepEqual(oldSchema, nextSchema) {
		return f, problem(422, "schema_family_addition_unsupported", "继承族更新不能混合修改模型名称、目录或其他运行配置")
	}
	f.rootDraft = root.draftDigest
	f.manifest = c.SchemaFamilyMigration{OperationID: c.NewID(), RootID: id}
	copies := c.SchemaFamilyCopies(oldRoot, nextRoot)
	if reparent {
		f.manifest.ChangeKind = c.SchemaFamilyReparentV1
		f.manifest.Context = append([]c.CurrentDefinition(nil), f.ancestors...)
	} else if rootAbstractErr == nil {
		f.manifest.ChangeKind = c.SchemaFamilyAbstractV1
	} else if len(copies) > 0 {
		if _, err = c.ValidateSchemaFamilyCopy(oldRoot, nextRoot, copies); err != nil {
			return f, problem(422, "schema_family_copy_unsupported", err.Error())
		}
		f.manifest.ChangeKind = c.SchemaFamilyCopyV1
	} else if _, err = c.ValidateSchemaFamilyAddition(oldRoot, nextRoot); err != nil {
		if err = c.ValidateSchemaFamilyMetadata(oldRoot, nextRoot); err != nil {
			if _, err = c.ValidateSchemaFamilyAlteration(oldRoot, nextRoot); err != nil {
				if _, err = c.ValidateSchemaFamilyRetirement(oldRoot, nextRoot); err == nil {
					f.manifest.ChangeKind = c.SchemaFamilyRetirementV1
				} else if rootRemovalErr == nil {
					f.manifest.ChangeKind = c.SchemaFamilyRemovalV1
				} else {
					return f, problem(422, "schema_family_change_unsupported", "继承族变更不在当前支持范围，请分别预览追加、定义更新、扩型、退役或移除计划")
				}
			} else {
				f.manifest.ChangeKind = c.SchemaFamilyAlterationV1
			}
		} else {
			f.manifest.ChangeKind = c.SchemaFamilyMetadataV1
		}
	}
	next := map[string]c.Definition{id: nextRoot}
	ordered := append([]definitionRow(nil), records...)
	sort.Slice(ordered, func(i, j int) bool {
		a, b := len(current[ordered[i].d.ID].Schema.AncestorIDs), len(current[ordered[j].d.ID].Schema.AncestorIDs)
		if a == b {
			return ordered[i].d.ID < ordered[j].d.ID
		}
		return a < b
	})
	for _, row := range ordered {
		old := current[row.d.ID]
		target := next[old.ID]
		if old.ID != id {
			if old.Schema.BaseSchemaRef == nil {
				return f, problem(409, "invalid_schema_family", "继承子树缺少父成员")
			}
			parent, ok := next[old.Schema.BaseSchemaRef.ID]
			if !ok {
				return f, problem(409, "invalid_schema_family", "继承子树缺少父成员")
			}
			target, err = c.CompileSchemaInheritance(localFamilyDefinition(old), &parent)
			if err != nil {
				return f, problem(422, "invalid_schema_family", "候选声明与后代现有字段或索引冲突")
			}
			if err = canonicalDefinition(&target, false); err != nil {
				return f, err
			}
			next[old.ID] = target
		}
		if f.manifest.ChangeKind == c.SchemaFamilyReparentV1 {
			_, err = c.ValidateSchemaFamilyReparent(old, target)
		} else if f.manifest.ChangeKind == c.SchemaFamilyAbstractV1 {
			err = c.ValidateSchemaFamilyAbstract(old, target, old.ID == id)
		} else if f.manifest.ChangeKind == c.SchemaFamilyCopyV1 {
			_, err = c.ValidateSchemaFamilyCopy(old, target, copies)
		} else if f.manifest.ChangeKind == c.SchemaFamilyMetadataV1 {
			err = c.ValidateSchemaFamilyMetadata(old, target)
		} else if f.manifest.ChangeKind == c.SchemaFamilyAlterationV1 {
			_, err = c.ValidateSchemaFamilyAlteration(old, target)
		} else if f.manifest.ChangeKind == c.SchemaFamilyRetirementV1 {
			_, err = c.ValidateSchemaFamilyRetirement(old, target)
		} else if f.manifest.ChangeKind == c.SchemaFamilyRemovalV1 {
			_, err = c.ValidateSchemaFamilyRemoval(old, target)
		} else {
			_, err = c.ValidateSchemaFamilyAddition(old, target)
		}
		if err != nil {
			return f, problem(422, "schema_family_addition_unsupported", err.Error())
		}
		if err = validateOrg(ctx, tx, target); err != nil {
			return f, err
		}
		if err = validateReferences(ctx, tx, target, nil); err != nil {
			return f, err
		}
		member := c.SchemaFamilyMigrationMember{OperationID: c.NewID(), Previous: c.CurrentDefinition{Definition: old, ETag: row.currentDigest, Status: row.status}, Definition: target, Digest: digestDefinition(target)}
		if f.manifest.ChangeKind == c.SchemaFamilyCopyV1 {
			member.Copies = append([]c.SchemaFamilyCopy(nil), copies...)
		}
		f.manifest.Members = append(f.manifest.Members, member)
	}
	sort.Slice(f.manifest.Members, func(i, j int) bool { return f.manifest.Members[i].Definition.ID < f.manifest.Members[j].Definition.ID })
	f.manifest.ManifestDigest = c.SchemaFamilyMigrationDigest(f.manifest)
	if err = c.ValidateSchemaFamilyMigration(f.manifest); err != nil {
		return f, problem(422, "invalid_schema_family", err.Error())
	}
	if err = h.authorizeFamily(ctx, p, &f, false); err != nil {
		return f, err
	}
	if err = h.metadataSchemaFamilyImpact(ctx, tx, &f, false); err != nil {
		return f, err
	}
	f.planETag = schemaFamilyPlanETag(f)
	encoded, _ := json.Marshal(f.manifest)
	if len(encoded) > c.MaxDataResponseBytes {
		return f, problem(422, "schema_family_budget", "继承族迁移清单超过当前预算")
	}
	f.pub = publicationRow{p: c.Publication{ID: f.manifest.OperationID, TenantID: p.TenantID, DefinitionID: id, Status: "preparing"}, candidate: nextRoot, digest: f.rootDraft, previous: root.currentDigest, canReject: true}
	return f, nil
}

func (h *handler) loadSchemaFamily(ctx context.Context, reader familyReader, tenant, id string) (schemaFamilyPublication, error) {
	var f schemaFamilyPublication
	var manifest, ancestors string
	err := reader.QueryRowContext(ctx, "SELECT plan_etag,root_draft_digest,manifest_json,ancestors_json,actor FROM af_meta_schema_family_publications WHERE tenant_id=? AND operation_id=?", tenant, id).Scan(&f.planETag, &f.rootDraft, &manifest, &ancestors, &f.actor)
	if err != nil {
		return f, err
	}
	if json.Unmarshal([]byte(manifest), &f.manifest) != nil || json.Unmarshal([]byte(ancestors), &f.ancestors) != nil || c.ValidateSchemaFamilyMigration(f.manifest) != nil || f.manifest.OperationID != id {
		return f, problem(503, "invalid_schema_family", "持久继承族计划不一致")
	}
	f.pub, err = scanPublication(reader.QueryRowContext(ctx, "SELECT "+publicationColumns+" FROM af_meta_publications WHERE tenant_id=? AND id=?", tenant, id))
	if err == nil && (f.pub.p.DefinitionID != f.manifest.RootID || f.pub.digest != f.rootDraft || f.manifest.Members[0].Definition.TenantID != tenant) {
		err = problem(503, "invalid_schema_family", "继承族发布记录不一致")
	}
	if err != nil {
		return f, err
	}
	for _, member := range f.manifest.Members {
		if member.Definition.ID != f.manifest.RootID {
			continue
		}
		if member.Digest != f.rootDraft || member.Previous.ETag != f.pub.previous || digestDefinition(f.pub.candidate) != member.Digest || f.manifest.ChangeKind != c.SchemaFamilyReparentV1 && len(f.ancestors) != len(member.Previous.Definition.Schema.AncestorIDs) || f.manifest.ChangeKind == c.SchemaFamilyReparentV1 && !reflect.DeepEqual(f.ancestors, f.manifest.Context) {
			return f, problem(503, "invalid_schema_family", "继承族根发布证据不一致")
		}
		for i, ancestor := range f.ancestors {
			if f.manifest.ChangeKind != c.SchemaFamilyReparentV1 && ancestor.Definition.ID != member.Previous.Definition.Schema.AncestorIDs[i] || ancestor.Definition.TenantID != tenant || ancestor.Status != "active" || ancestor.Definition.Schema == nil || digestDefinition(ancestor.Definition) != ancestor.ETag {
				return f, problem(503, "invalid_schema_family", "继承族祖先证据不一致")
			}
		}
	}
	if schemaFamilyPlanETag(f) != f.planETag {
		return f, problem(503, "invalid_schema_family", "继承族计划摘要不一致")
	}
	return f, err
}

func familyPublicResult(f schemaFamilyPublication) c.SchemaFamilyPublication {
	out := c.SchemaFamilyPublication{ID: f.pub.p.ID, TenantID: f.pub.p.TenantID, RootID: f.manifest.RootID, PlanETag: f.planETag, ChangeKind: f.manifest.ChangeKind, Status: f.pub.p.Status, Error: f.pub.p.Error, Members: []c.SchemaFamilyMemberResult{}}
	for _, m := range f.manifest.Members {
		out.Members = append(out.Members, c.SchemaFamilyMemberResult{DefinitionID: m.Definition.ID, Name: m.Definition.Name, PreviousETag: m.Previous.ETag, ETag: m.Digest, Status: f.pub.p.Status})
	}
	out.Ancestors = familyPublicAncestors(f)
	return out
}

func familyPublicAncestors(f schemaFamilyPublication) []c.SchemaFamilyAncestor {
	if f.manifest.ChangeKind != c.SchemaFamilyReparentV1 {
		return nil
	}
	oldIDs, newIDs := map[string]bool{}, map[string]bool{}
	for _, member := range f.manifest.Members {
		if member.Definition.ID == f.manifest.RootID {
			for _, id := range member.Previous.Definition.Schema.AncestorIDs {
				oldIDs[id] = true
			}
			for _, id := range member.Definition.Schema.AncestorIDs {
				newIDs[id] = true
			}
		}
	}
	var out []c.SchemaFamilyAncestor
	for _, context := range f.manifest.Context {
		role := "old-ancestor"
		if newIDs[context.Definition.ID] {
			role = "new-ancestor"
			if oldIDs[context.Definition.ID] {
				role = "shared-ancestor"
			}
		}
		out = append(out, c.SchemaFamilyAncestor{DefinitionID: context.Definition.ID, Name: context.Definition.Name, ETag: context.ETag, Role: role})
	}
	return out
}

func writeFamilyAuthorizationFailure(w http.ResponseWriter, f schemaFamilyPublication, err error) error {
	var ae *apiError
	if !errors.As(err, &ae) {
		return err
	}
	// An operation may already exist when authorization changes. Preserve the
	// recovery identity without delivering member details from an older grant.
	out := familyPublicResult(f)
	out.Members = []c.SchemaFamilyMemberResult{}
	out.Ancestors = nil
	w.Header().Set("ETag", etagHeader(f.planETag))
	writeJSON(w, ae.status, map[string]any{"publication": out, "error": c.Error{Code: ae.code, Message: ae.message}})
	return nil
}

func (h *handler) previewSchemaFamily(w http.ResponseWriter, r *http.Request, p c.Principal) error {
	if err := familyEmptyBody(r); err != nil {
		return err
	}
	id, err := h.definitionWriteID(r.Context(), p.TenantID, r.PathValue("id"))
	if err != nil {
		return err
	}
	var f schemaFamilyPublication
	err = h.withTenantTx(r.Context(), p.TenantID, "", func(tx *metadataTx) error {
		var e error
		f, e = h.buildSchemaFamily(r.Context(), tx, p, id, r)
		return e
	})
	if err != nil {
		return err
	}
	result, err := h.familyDataExchange(r.Context(), p.TenantID, "preview", f.manifest)
	if err != nil {
		var rejection *prepareRejection
		if errors.As(err, &rejection) {
			return problem(rejection.status, "schema_family_preview_rejected", "继承族追加预检未通过，未执行迁移")
		}
		return problem(503, "schema_family_preview_unavailable", "无法完成继承族迁移预览，未执行迁移")
	}
	// Re-read under the same serial boundary after the remote physical preview.
	err = h.withTenantTx(r.Context(), p.TenantID, "", func(tx *metadataTx) error {
		latest, e := h.buildSchemaFamily(r.Context(), tx, p, id, r)
		if e != nil {
			return e
		}
		if latest.planETag != f.planETag {
			return problem(409, "schema_family_context_changed", "继承族在预览期间改变，请重新预览")
		}
		return nil
	})
	if err != nil {
		return err
	}
	w.Header().Set("ETag", etagHeader(f.planETag))
	writeJSON(w, 200, c.SchemaFamilyPreview{RootID: id, ETag: f.planETag, ChangeKind: f.manifest.ChangeKind, Members: result.Members, Ancestors: familyPublicAncestors(f)})
	return nil
}

func (h *handler) beginSchemaFamily(ctx context.Context, p c.Principal, id string, plan string, r *http.Request) (schemaFamilyPublication, error) {
	var f schemaFamilyPublication
	err := h.db.WithTx(ctx, func(tx *metadataTx) error {
		if err := tx.lockTenant(ctx, p.TenantID); err != nil {
			return err
		}
		var active string
		if err := tx.QueryRowContext(ctx, "SELECT publication_id FROM af_meta_tenant_guards WHERE tenant_id=? FOR UPDATE", p.TenantID).Scan(&active); err != nil {
			return err
		}
		if active != "" {
			var err error
			f, err = h.loadSchemaFamily(ctx, tx, p.TenantID, active)
			if errors.Is(err, sql.ErrNoRows) {
				return problem(409, "publication_in_progress", "租户已有其他未完成发布")
			}
			if err != nil {
				return err
			}
			if f.manifest.RootID != id || f.planETag != plan {
				return problem(409, "schema_family_context_changed", "存在不同的未完成继承族计划")
			}
			if err = matchHeader(r, f.rootDraft); err != nil {
				return err
			}
			return h.authorizeFamily(ctx, p, &f, true)
		}
		var hasDraft bool
		if err := tx.QueryRowContext(ctx, "SELECT draft_json IS NOT NULL FROM af_meta_definitions WHERE tenant_id=? AND id=?", p.TenantID, id).Scan(&hasDraft); err != nil {
			return err
		}
		if !hasDraft {
			var operation string
			if err := tx.QueryRowContext(ctx, `SELECT f.operation_id FROM af_meta_schema_family_publications f JOIN af_meta_publications p ON p.id=f.operation_id AND p.tenant_id=f.tenant_id WHERE f.tenant_id=? AND f.root_id=? AND f.plan_etag=? AND p.status='succeeded' ORDER BY f.operation_id DESC LIMIT 1`, p.TenantID, id, plan).Scan(&operation); err != nil {
				return problem(409, "schema_family_draft_required", "请先保存根模型修改草稿或使用原发布恢复入口")
			}
			var err error
			f, err = h.loadSchemaFamily(ctx, tx, p.TenantID, operation)
			if err != nil {
				return err
			}
			if err = matchHeader(r, f.rootDraft); err != nil {
				return err
			}
			if err = h.verifyFamilyCurrents(ctx, tx, &f, true); err != nil {
				return err
			}
			return h.authorizeFamily(ctx, p, &f, true)
		}
		var err error
		f, err = h.buildSchemaFamily(ctx, tx, p, id, r)
		if err != nil {
			return err
		}
		if f.planETag != plan {
			return problem(409, "schema_family_context_changed", "继承族计划已改变，请重新预览")
		}
		if err = h.authorizeFamily(ctx, p, &f, true); err != nil {
			return err
		}
		// Authorize uses another connection and may read-lock the identity
		// tenant. Finish it before taking the policy impact write lock below.
		if err = h.metadataSchemaFamilyImpact(ctx, tx, &f, true); err != nil {
			return err
		}
		raw, _ := json.Marshal(f.pub.candidate)
		if _, err = tx.ExecContext(ctx, "INSERT INTO af_meta_publications (id,tenant_id,definition_id,candidate_json,candidate_digest,previous_digest,status,error_text) VALUES (?,?,?,?,?,?,'preparing','')", f.pub.p.ID, p.TenantID, id, string(raw), f.pub.digest, f.pub.previous); err != nil {
			return err
		}
		manifest, _ := json.Marshal(f.manifest)
		ancestors, _ := json.Marshal(f.ancestors)
		if _, err = tx.ExecContext(ctx, "INSERT INTO af_meta_schema_family_publications (tenant_id,operation_id,root_id,plan_etag,root_draft_digest,manifest_json,ancestors_json,actor) VALUES (?,?,?,?,?,?,?,?)", p.TenantID, f.pub.p.ID, id, f.planETag, f.rootDraft, string(manifest), string(ancestors), f.actor); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "UPDATE af_meta_tenant_guards SET publication_id=? WHERE tenant_id=?", f.pub.p.ID, p.TenantID)
		return err
	})
	return f, err
}

func (h *handler) verifyFamilyCurrents(ctx context.Context, tx *metadataTx, f *schemaFamilyPublication, target bool) error {
	for _, m := range f.manifest.Members {
		row, err := scanDefinition(tx.QueryRowContext(ctx, "SELECT "+definitionColumns+" FROM af_meta_definitions WHERE tenant_id=? AND id=? FOR UPDATE", f.pub.p.TenantID, m.Definition.ID))
		if err != nil {
			return err
		}
		want := m.Previous.ETag
		if target {
			want = m.Digest
		}
		if row.currentDigest != want || row.status != "active" || !target && (m.Definition.ID == f.manifest.RootID && row.draftDigest != f.rootDraft || m.Definition.ID != f.manifest.RootID && row.draft.Valid) {
			return problem(409, "schema_family_context_changed", "继承族当前定义或草稿与发布记录不一致")
		}
	}
	for _, ancestor := range f.ancestors {
		var digest, status string
		var draft bool
		if err := tx.QueryRowContext(ctx, "SELECT current_digest,status,draft_json IS NOT NULL FROM af_meta_definitions WHERE tenant_id=? AND id=?", f.pub.p.TenantID, ancestor.Definition.ID).Scan(&digest, &status, &draft); err != nil {
			return err
		}
		if digest != ancestor.ETag || status != ancestor.Status || f.manifest.ChangeKind == c.SchemaFamilyReparentV1 && draft {
			return problem(409, "schema_family_context_changed", "外部祖先与发布计划不一致")
		}
	}
	return nil
}

func (h *handler) commitSchemaFamily(ctx context.Context, p c.Principal, f *schemaFamilyPublication) error {
	return h.withPublicationTx(ctx, &f.pub, func(tx *metadataTx, stored *publicationRow) error {
		if stored.p.Status == "committed" || stored.p.Status == "activation_pending" {
			return nil
		}
		if err := h.authorizeFamily(ctx, p, f, true); err != nil {
			return err
		}
		if err := h.verifyFamilyCurrents(ctx, tx, f, false); err != nil {
			return err
		}
		if err := h.metadataSchemaFamilyImpact(ctx, tx, f, true); err != nil {
			return err
		}
		for _, m := range f.manifest.Members {
			if err := validateReferences(ctx, tx, m.Definition, nil); err != nil {
				return err
			}
			raw, _ := json.Marshal(m.Definition)
			if _, err := tx.ExecContext(ctx, "UPDATE af_meta_definitions SET current_json=?,current_digest=? WHERE tenant_id=? AND id=?", string(raw), m.Digest, p.TenantID, m.Definition.ID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "DELETE FROM af_meta_dependencies WHERE tenant_id=? AND source_id=?", p.TenantID, m.Definition.ID); err != nil {
				return err
			}
			for _, dependency := range dependencyIDs(m.Definition) {
				if _, err := tx.ExecContext(ctx, "INSERT INTO af_meta_dependencies (tenant_id,source_id,target_id) VALUES (?,?,?)", p.TenantID, m.Definition.ID, dependency); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO af_meta_outbox (id,tenant_id,event_type,object_id,payload) VALUES (?,?,'definition.activated',?,?)", m.OperationID, p.TenantID, m.Definition.ID, string(raw)); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, "UPDATE af_meta_definitions SET draft_json=NULL,draft_digest='' WHERE tenant_id=? AND id=?", p.TenantID, f.manifest.RootID); err != nil {
			return err
		}
		payload, _ := json.Marshal(map[string]any{"actor": f.actor, "resumedBy": p.Subject, "rootId": f.manifest.RootID, "planETag": f.planETag, "manifestDigest": f.manifest.ManifestDigest, "members": familyPublicResult(*f).Members})
		if _, err := tx.ExecContext(ctx, "INSERT INTO af_meta_outbox (id,tenant_id,event_type,object_id,payload) VALUES (?,?,'schema.family_activated',?,?)", f.pub.p.ID, p.TenantID, f.manifest.RootID, string(payload)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE af_meta_publications SET status='committed',error_text='' WHERE tenant_id=? AND id=?", p.TenantID, f.pub.p.ID); err != nil {
			return err
		}
		stored.p.Status, stored.p.Error = "committed", ""
		return nil
	})
}

func (h *handler) familyDataExchange(ctx context.Context, tenant, action string, manifest c.SchemaFamilyMigration) (c.SchemaFamilyMigrationResult, error) {
	var result c.SchemaFamilyMigrationResult
	if h.cfg.DataURL == "" || h.cfg.ServiceToken == "" {
		return result, fmt.Errorf("family coordination unavailable")
	}
	raw, _ := json.Marshal(manifest)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(h.cfg.DataURL, "/")+"/internal/schema-families/"+action, bytes.NewReader(raw))
	if err != nil {
		return result, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+h.cfg.ServiceToken)
	req.Header.Set("X-Tenant-ID", tenant)
	response, err := h.client.Do(req)
	if err != nil {
		return result, fmt.Errorf("family coordination unavailable")
	}
	defer response.Body.Close()
	raw, err = io.ReadAll(io.LimitReader(response.Body, c.MaxDataResponseBytes+1))
	if err != nil || len(raw) > c.MaxDataResponseBytes {
		return result, fmt.Errorf("invalid family acknowledgement")
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		var failure c.Error
		if json.Unmarshal(raw, &failure) != nil {
			return result, fmt.Errorf("invalid family rejection")
		}
		return result, &prepareRejection{status: response.StatusCode, code: failure.Code}
	}
	if json.Unmarshal(raw, &result) != nil || result.OperationID != manifest.OperationID || len(result.Members) != len(manifest.Members) {
		return result, fmt.Errorf("invalid family acknowledgement")
	}
	validStatus := action == "preview" && result.Status == "preview" || action == "prepare" && (result.Status == "prepared" || result.Status == "ready" || result.Status == "succeeded") || action == "activate" && (result.Status == "ready" || result.Status == "succeeded")
	if !validStatus {
		return result, fmt.Errorf("incomplete family acknowledgement")
	}
	expected := map[string]c.SchemaFamilyMigrationMember{}
	for _, m := range manifest.Members {
		expected[m.Definition.ID] = m
	}
	for i := range result.Members {
		entry := &result.Members[i]
		m, ok := expected[entry.DefinitionID]
		if !ok || entry.ETag != m.Digest || entry.PreviousETag != m.Previous.ETag || entry.Status != result.Status || manifest.ChangeKind == c.SchemaFamilyMetadataV1 && len(entry.Statements) != 0 {
			return result, fmt.Errorf("family member acknowledgement mismatch")
		}
		entry.Name = m.Definition.Name
		delete(expected, entry.DefinitionID)
	}
	sort.Slice(result.Members, func(i, j int) bool { return result.Members[i].DefinitionID < result.Members[j].DefinitionID })
	return result, nil
}

func (h *handler) runSchemaFamily(w http.ResponseWriter, r *http.Request, p c.Principal, f schemaFamilyPublication) error {
	if err := h.authorizeFamily(r.Context(), p, &f, true); err != nil {
		return writeFamilyAuthorizationFailure(w, f, err)
	}
	if f.pub.p.Status == "succeeded" || f.pub.p.Status == "rejected" {
		w.Header().Set("ETag", etagHeader(f.planETag))
		writeJSON(w, 200, familyPublicResult(f))
		return nil
	}
	if f.pub.p.Status != "committed" && f.pub.p.Status != "activation_pending" {
		if _, err := h.familyDataExchange(r.Context(), p.TenantID, "prepare", f.manifest); err != nil {
			release := false
			var rejection *prepareRejection
			if errors.As(err, &rejection) && rejection.status == 422 && rejection.code == "schema_family_rejected" {
				release = true
			}
			f.pub.p.Status, f.pub.p.Error = "prepare_failed", "继承族准备未完成，全部成员保持暂停；请按原计划恢复"
			if release {
				f.pub.p.Status, f.pub.p.Error = "rejected", "继承族预检拒绝，尚未暂停成员；请修正草稿并重新预览"
			}
			if err = h.savePublicationFailure(r.Context(), &f.pub, release); err != nil {
				return err
			}
			if f.pub.p.Status != "committed" && f.pub.p.Status != "activation_pending" && f.pub.p.Status != "succeeded" {
				status := 503
				if release {
					status = 422
				}
				w.Header().Set("ETag", etagHeader(f.planETag))
				writeJSON(w, status, map[string]any{"publication": familyPublicResult(f), "error": c.Error{Code: "schema_family_not_completed", Message: f.pub.p.Error}})
				return nil
			}
		}
		if err := h.commitSchemaFamily(r.Context(), p, &f); err != nil {
			f.pub.p.Status, f.pub.p.Error = "prepare_failed", "继承族已完成准备，当前定义提交尚未确认；请按原计划恢复"
			if saveErr := h.savePublicationFailure(r.Context(), &f.pub, false); saveErr != nil {
				return saveErr
			}
			if authErr := h.authorizeFamily(r.Context(), p, &f, true); authErr != nil {
				return writeFamilyAuthorizationFailure(w, f, authErr)
			}
			// A commit acknowledgement may be lost after the transaction has
			// actually committed. Read the persisted state before deciding.
			if f.pub.p.Status != "committed" && f.pub.p.Status != "activation_pending" && f.pub.p.Status != "succeeded" {
				w.Header().Set("ETag", etagHeader(f.planETag))
				writeJSON(w, 503, map[string]any{"publication": familyPublicResult(f), "error": c.Error{Code: "schema_family_commit_pending", Message: f.pub.p.Error}})
				return nil
			}
		}
	}
	if f.pub.p.Status != "committed" && f.pub.p.Status != "activation_pending" && f.pub.p.Status != "succeeded" {
		w.Header().Set("ETag", etagHeader(f.planETag))
		writeJSON(w, 409, map[string]any{"publication": familyPublicResult(f), "error": c.Error{Code: "schema_family_not_completed", Message: "该继承族操作未进入激活阶段"}})
		return nil
	}
	if f.pub.p.Status != "succeeded" {
		if err := h.authorizeFamily(r.Context(), p, &f, true); err != nil {
			return writeFamilyAuthorizationFailure(w, f, err)
		}
		if _, err := h.familyDataExchange(r.Context(), p.TenantID, "activate", f.manifest); err != nil {
			f.pub.p.Status, f.pub.p.Error = "activation_pending", "继承族当前定义已提交，全部成员尚待激活；请按原计划恢复"
			if err = h.savePublicationFailure(r.Context(), &f.pub, false); err != nil {
				return err
			}
			if f.pub.p.Status != "succeeded" {
				w.Header().Set("ETag", etagHeader(f.planETag))
				writeJSON(w, 503, map[string]any{"publication": familyPublicResult(f), "error": c.Error{Code: "schema_family_activation_pending", Message: f.pub.p.Error}})
				return nil
			}
		} else if err = h.withPublicationTx(r.Context(), &f.pub, func(tx *metadataTx, stored *publicationRow) error {
			if _, err := tx.ExecContext(r.Context(), "UPDATE af_meta_publications SET status='succeeded',error_text='' WHERE tenant_id=? AND id=?", p.TenantID, f.pub.p.ID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(r.Context(), "UPDATE af_meta_tenant_guards SET publication_id='' WHERE tenant_id=? AND publication_id=?", p.TenantID, f.pub.p.ID); err != nil {
				return err
			}
			stored.p.Status, stored.p.Error = "succeeded", ""
			return nil
		}); err != nil {
			return err
		}
	}
	w.Header().Set("ETag", etagHeader(f.planETag))
	writeJSON(w, 200, familyPublicResult(f))
	return nil
}

func (h *handler) publishSchemaFamily(w http.ResponseWriter, r *http.Request, p c.Principal) error {
	var input c.SchemaFamilyPublishRequest
	if err := decode(r, &input); err != nil {
		return err
	}
	if len(input.PlanETag) != 64 {
		return problem(400, "invalid_schema_family_request", "需要预览返回的计划摘要")
	}
	id, err := h.definitionWriteID(r.Context(), p.TenantID, r.PathValue("id"))
	if err != nil {
		return err
	}
	f, err := h.beginSchemaFamily(r.Context(), p, id, input.PlanETag, r)
	if err != nil {
		return err
	}
	return h.runSchemaFamily(w, r, p, f)
}

// A caller that lost the original response can identify a persisted operation
// by the approved plan. Never choose a winner across repeated submissions.
func (h *handler) lookupSchemaFamilyPublication(w http.ResponseWriter, r *http.Request, p c.Principal) error {
	if err := familyEmptyBody(r); err != nil {
		return err
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	plan := query.Get("planETag")
	if err != nil || len(query) != 1 || len(query["planETag"]) != 1 || len(plan) != 64 ||
		strings.Trim(plan, "0123456789abcdef") != "" {
		return problem(400, "invalid_schema_family_request", "请提供唯一的继承族计划摘要")
	}
	ctx := r.Context()
	root, err := h.definitionWriteID(ctx, p.TenantID, r.PathValue("id"))
	if err != nil {
		return err
	}
	for _, op := range []string{"definition.read", "definition.edit"} {
		if err := h.authorize(ctx, p, op, root, c.KindSchema); err != nil {
			return err
		}
	}
	var count int
	var operation sql.NullString
	err = h.db.QueryRowContext(ctx, `SELECT COUNT(*), MIN(operation_id) FROM
		(SELECT operation_id FROM af_meta_schema_family_publications
		 WHERE tenant_id=? AND root_id=? AND plan_etag=? LIMIT 2) AS matches`, p.TenantID, root, plan).Scan(&count, &operation)
	if err != nil {
		return err
	}
	if count == 0 {
		return sql.ErrNoRows
	}
	if count != 1 {
		return problem(409, "schema_family_ambiguous", "存在多条匹配的继承族发布记录，请按操作标识核对")
	}
	f, err := h.loadSchemaFamily(ctx, h.db, p.TenantID, operation.String)
	if err != nil {
		return err
	}
	if f.manifest.RootID != root || f.planETag != plan {
		return problem(503, "invalid_schema_family", "继承族发布记录不一致")
	}
	return h.writeSchemaFamilyPublication(w, r, p, f)
}

func (h *handler) getSchemaFamilyPublication(w http.ResponseWriter, r *http.Request, p c.Principal) error {
	f, err := h.loadSchemaFamily(r.Context(), h.db, p.TenantID, r.PathValue("id"))
	if err != nil {
		return err
	}
	return h.writeSchemaFamilyPublication(w, r, p, f)
}

func (h *handler) writeSchemaFamilyPublication(w http.ResponseWriter, r *http.Request, p c.Principal, f schemaFamilyPublication) error {
	if err := h.authorizeFamily(r.Context(), p, &f, false); err != nil {
		return err
	}
	w.Header().Set("ETag", etagHeader(f.planETag))
	writeJSON(w, 200, familyPublicResult(f))
	return nil
}

func (h *handler) resumeSchemaFamilyPublication(w http.ResponseWriter, r *http.Request, p c.Principal) error {
	if err := familyEmptyBody(r); err != nil {
		return err
	}
	f, err := h.loadSchemaFamily(r.Context(), h.db, p.TenantID, r.PathValue("id"))
	if err != nil {
		return err
	}
	if err = matchHeader(r, f.planETag); err != nil {
		return err
	}
	return h.runSchemaFamily(w, r, p, f)
}

// Keep the family marker separate from ordinary publications so the ordinary
// prepare/activate coordinator cannot reopen just its root.
func isFamilyPublication(ctx context.Context, tx *metadataTx, tenant, id string) (bool, error) {
	var count int
	err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM af_meta_schema_family_publications WHERE tenant_id=? AND operation_id=?", tenant, id).Scan(&count)
	return count != 0, err
}
