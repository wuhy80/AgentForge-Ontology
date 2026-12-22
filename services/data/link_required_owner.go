package data

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/go-sql-driver/mysql"
	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

// Project the target from the authoritative gate, including preparing and
// prepared gates. No second registry can get out of sync after a crash.
const compositionPartSQL = `IF(JSON_VALID(definition),
 IF(JSON_EXTRACT(definition,'$.link.composition')=TRUE,
 JSON_UNQUOTE(JSON_EXTRACT(definition,'$.link.targetSchemaId')),NULL),NULL)`

type ownerReader interface {
	compositionReader
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func requiresOwner(ctx context.Context, tx *sql.Tx, tenant, model string) (bool, error) {
	return requiresPlatformOwner(ctx, tx, tenant, model, false)
}

// Endpoint gates serialize this READ COMMITTED lookup with publication and
// lifecycle changes, without taking any additional Link locks out of order.
func requiresPlatformOwner(ctx context.Context, tx *sql.Tx, tenant, model string, postgres bool) (bool, error) {
	required := `JSON_EXTRACT(definition,'$.link.requiredOwner')=TRUE`
	if postgres {
		// As for composition_part, guard the cast and match only JSON true.
		required = `CASE WHEN definition IS JSON OBJECT THEN
			(definition::json #> '{link,requiredOwner}')::text COLLATE "C" = 'true'
		END`
	}
	q := `SELECT EXISTS(SELECT 1 FROM af_data_gates WHERE tenant_id=? AND composition_part=?
 AND status<>'lifecycle_paused' AND ` + required + ")"
	var yes bool
	err := tx.QueryRowContext(ctx, managedSQL(q, postgres), tenant, model).Scan(&yes)
	if !postgres && missingPartColumn(err) {
		// Older installations can still execute ordinary writes before migration.
		err = tx.QueryRowContext(ctx, strings.Replace(q, "composition_part", compositionPartSQL, 1), tenant, model).Scan(&yes)
	}
	return yes, err
}

func missingPartColumn(err error) bool {
	var db *mysql.MySQLError
	return errors.As(err, &db) && db.Number == 1054
}

func requireCompositionError() error {
	return problem(409, "composition_required", "部件必须有整体，请在同一事务内建立或转移组合关系，或同时删除部件")
}

func preventOrphan(ctx context.Context, tx *sql.Tx, tenant, model string) error {
	return preventPlatformOrphan(ctx, tx, tenant, model, false)
}

func preventPlatformOrphan(ctx context.Context, tx *sql.Tx, tenant, model string, postgres bool) error {
	required, err := requiresPlatformOwner(ctx, tx, tenant, model, postgres)
	if err != nil {
		return err
	}
	if required {
		return requireCompositionError()
	}
	return nil
}

func checkFinalOwners(ctx context.Context, tx *sql.Tx, tenant string, saved *transactionSaved, links []preparedTransactionLink) error {
	return checkPlatformFinalOwners(ctx, tx, tenant, saved, links, false)
}

// Only creates and deleted composition edges can introduce new orphans.
// Deleted parts no longer appear in the final entity table. An ordinary edge
// cannot satisfy the requirement, even if it has the same endpoints.
func checkPlatformFinalOwners(ctx context.Context, tx *sql.Tx, tenant string, saved *transactionSaved, links []preparedTransactionLink, postgres bool) error {
	affected := map[string][]string{}
	for _, batch := range saved.Items {
		for _, item := range batch.Items {
			if item.Outcome == "created" {
				model := item.Instance.SchemaID
				affected[model] = append(affected[model], item.Instance.ID)
			}
		}
	}
	compositionDeletes := map[string]string{}
	for _, link := range links {
		if link.deletion != nil && link.current.Definition.Link.Composition {
			compositionDeletes[link.current.Definition.ID] = link.current.Definition.Link.TargetSchemaID
		}
	}
	for _, deleted := range saved.LinkDeletes {
		edge := deleted.Result.Instance
		if model, ok := compositionDeletes[edge.LinkID]; ok {
			affected[model] = append(affected[model], edge.TargetID)
		}
	}
	for model, ids := range affected {
		required, err := requiresPlatformOwner(ctx, tx, tenant, model, postgres)
		if err != nil {
			return err
		}
		if !required {
			continue
		}
		missing, err := unownedParts(ctx, tx, tenant, model, ids, postgres)
		if err != nil {
			return err
		}
		if missing {
			return requireCompositionError()
		}
	}
	return nil
}

func unownedParts(ctx context.Context, db ownerReader, tenant, model string, ids []string, postgres bool) (bool, error) {
	q := "SELECT EXISTS(SELECT 1 FROM " + quote(tableName(model)) + ` p LEFT JOIN af_data_composition_owners o
 ON o.tenant_id=p.tenant_id AND o.part_schema=? AND o.part_id=p.id
 WHERE p.tenant_id=? AND o.part_id IS NULL`
	args := []any{model, tenant}
	if len(ids) != 0 {
		q += " AND p.id IN (?" + strings.Repeat(",?", len(ids)-1) + ")"
		for _, id := range ids {
			args = append(args, id)
		}
	}
	var missing bool
	err := db.QueryRowContext(ctx, managedSQL(q+")", postgres), args...).Scan(&missing)
	return missing, err
}

func compatibleOwnerSignature(d c.Definition, previous string) bool {
	if previous == linkStorageSignature(d) {
		return true
	}
	if !d.Link.RequiredOwner {
		return false
	}
	// Allow only a one-way strengthening of an existing composition.
	copyLink := *d.Link
	copyLink.RequiredOwner = false
	d.Link = &copyLink
	return previous == linkStorageSignature(d)
}

// Every required model must be reachable from a model that can stand alone.
// A self-link or a cycle is viable when another composition supplies a root.
func rootedCompositions(rules map[string]*c.Link) bool {
	required := map[string]bool{}
	children := map[string][]string{}
	for _, l := range rules {
		if l.RequiredOwner {
			required[l.TargetSchemaID] = true
		}
		children[l.SourceSchemaID] = append(children[l.SourceSchemaID], l.TargetSchemaID)
	}
	return c.CompositionRootsReachable(children, required)
}

func compositionRules(ctx context.Context, db ownerReader, d c.Definition, removing, postgres bool) (map[string]*c.Link, error) {
	const q = `SELECT definition FROM af_data_gates WHERE tenant_id=? AND composition_part IS NOT NULL
 AND definition_id<>? AND status<>'lifecycle_paused' LIMIT ?`
	rows, err := db.QueryContext(ctx, managedSQL(q, postgres), d.TenantID, d.ID, maxTopologyEdges+1)
	if !postgres && missingPartColumn(err) {
		if d.Link.RequiredOwner {
			return nil, problem(422, "composition_unavailable", "强制归属需要先执行 Data 迁移 048")
		}
		rows, err = db.QueryContext(ctx, strings.Replace(q, "composition_part", compositionPartSQL, 1), d.TenantID, d.ID, maxTopologyEdges+1)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	rules := map[string]*c.Link{}
	if !removing {
		rules[d.ID] = d.Link
	}
	for rows.Next() {
		var raw []byte
		var def c.Definition
		if err = rows.Scan(&raw); err != nil {
			return nil, err
		}
		if json.Unmarshal(raw, &def) != nil || def.TenantID != d.TenantID || def.Link == nil || !def.Link.Composition ||
			postgres && def.Link.CascadeDeleteParts || validateLinkDefinition(def) != nil {
			return nil, ownershipDrift()
		}
		rules[def.ID] = def.Link
		if len(rules) > maxTopologyEdges {
			return nil, problem(422, "link_topology_budget", "组合关系定义超出归属校验预算")
		}
	}
	return rules, rows.Err()
}

func validateOwnerChange(ctx context.Context, db ownerReader, d c.Definition, removing, preview bool) error {
	return validatePlatformOwnerChange(ctx, db, d, removing, preview, false)
}

// The caller holds the target Schema gate, then the Link gate (if present).
// Previews use a read-only, non-binding snapshot. Mutating calls serialize
// changes across Links before checking the final set of required models.
func validatePlatformOwnerChange(ctx context.Context, db ownerReader, d c.Definition, removing, preview, postgres bool) error {
	if !d.Link.Composition || (!removing && !d.Link.RequiredOwner) {
		return nil
	}
	if !preview {
		tx, ok := db.(*sql.Tx)
		if !ok {
			return errors.New("composition change requires a transaction")
		}
		if err := lockPlatformComposition(ctx, tx, d.TenantID, postgres); err != nil {
			return err
		}
	}
	rules, err := compositionRules(ctx, db, d, removing, postgres)
	if err != nil {
		return err
	}
	if !rootedCompositions(rules) {
		return problem(422, "composition_without_root", "强制归属必须保留可独立创建的整体来源")
	}
	if removing {
		return nil
	}
	missing, err := unownedParts(ctx, db, d.TenantID, d.Link.TargetSchemaID, nil, postgres)
	if err != nil {
		return err
	}
	if missing {
		return problem(422, "composition_orphans", "已有部件缺少组合归属，请先为所有部件建立归属")
	}
	return verifyPartOwners(ctx, db, d, rules, postgres)
}

// Check actual edge identities across all contributing Links. A stale
// registration must never turn a previously unowned object into a valid part.
func verifyPartOwners(ctx context.Context, db ownerReader, d c.Definition, rules map[string]*c.Link, postgres bool) error {
	const lookup = `SELECT DISTINCT link_id FROM af_data_composition_owners
 WHERE tenant_id=? AND part_schema=? LIMIT ?`
	rows, err := db.QueryContext(ctx, managedSQL(lookup, postgres), d.TenantID, d.Link.TargetSchemaID, maxTopologyEdges+1)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return err
	}
	if len(ids) > maxTopologyEdges {
		return problem(422, "link_topology_budget", "组合归属超出校验预算")
	}
	for _, id := range ids {
		link := rules[id]
		if link == nil || link.TargetSchemaID != d.Link.TargetSchemaID {
			return ownershipDrift()
		}
		var drift bool
		q := `SELECT EXISTS(SELECT 1 FROM af_data_composition_owners o LEFT JOIN ` + quote(linkTableName(id)) + ` e
 ON e.tenant_id=o.tenant_id AND e.id=o.edge_id AND e.source_id=o.whole_id AND e.target_id=o.part_id
 WHERE o.tenant_id=? AND o.link_id=? AND (o.whole_schema<>? OR o.part_schema<>? OR e.id IS NULL))`
		if err = db.QueryRowContext(ctx, managedSQL(q, postgres), d.TenantID, id, link.SourceSchemaID, link.TargetSchemaID).Scan(&drift); err != nil {
			return err
		}
		if drift {
			return ownershipDrift()
		}
	}
	return nil
}

func lockOwnerTarget(ctx context.Context, tx *sql.Tx, d c.Definition) error {
	return lockPlatformOwnerTarget(ctx, tx, d, false)
}

// Acquire the part gate before the Link gate on restore/activation, just as
// prepareLink does. Recheck the digest under the Link lock afterwards.
func lockPlatformOwnerTarget(ctx context.Context, tx *sql.Tx, d c.Definition, postgres bool) error {
	if d.Link == nil || !d.Link.Composition {
		return nil
	}
	var id string
	const lookup = "SELECT definition_id FROM af_data_gates WHERE tenant_id=? AND definition_id=? FOR UPDATE"
	err := tx.QueryRowContext(ctx, managedSQL(lookup, postgres), d.TenantID, d.Link.TargetSchemaID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return ownershipDrift()
	}
	return err
}
