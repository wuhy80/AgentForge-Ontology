package data

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func lifecycleRoutingFor(l *c.SchemaLifecycle, id string) *c.LifecycleRouting {
	for _, stage := range l.Stages {
		if stage.ID == id {
			return stage.Routing
		}
	}
	return nil
}

// Check every exit, including ones the current record will not take.
func validateRoutingStage(schema *c.Schema, stage string, routing *c.LifecycleRouting) error {
	l := schema.Lifecycle
	if _, err := c.LifecycleRoutingFields(schema, routing, true); err != nil {
		return problem(422, "invalid_lifecycle_routing", "条件分支不合法")
	}
	for _, definition := range l.Stages {
		if definition.ID == stage && (definition.Approval != nil || definition.ComputeFunctionID != "" || len(definition.NotifyAccountIDs) > 0 || stage == l.InitialStageID) {
			return problem(422, "invalid_lifecycle_routing", "自动分支阶段包含不支持的配置")
		}
	}
	ids := []string{routing.DefaultTransitionID}
	for _, branch := range routing.Branches {
		ids = append(ids, branch.TransitionID)
	}
	used := map[string]bool{}
	for _, id := range ids {
		move, ok := lifecycleTransition(l, id)
		if !ok || move.From != stage || used[id] || !stageKnown(l, move.To) {
			return problem(422, "invalid_lifecycle_routing", "自动分支需要不同的有效出站流转")
		}
		used[id] = true
	}
	return nil
}

// Compile every branch before matching so unreadable later conditions cannot
// silently turn into a default route. Record values stay in the database.
func (h *handler) selectLifecycleBranch(ctx context.Context, tx *sql.Tx, p c.Principal, d c.Definition, record string, routing *c.LifecycleRouting) (string, error) {
	read, err := h.authorize(ctx, p, "instance.read", d.ID)
	if err != nil {
		return "", err
	}
	compiler := expressionCompiler{schema: d.Schema, allowed: read.ReadFields}
	clauses := []string{"CASE"}
	var args []any
	for i, branch := range routing.Branches {
		condition, values, err := compiler.compile(&branch.When, 0)
		if err != nil {
			return "", err
		}
		clauses = append(clauses, fmt.Sprintf("WHEN COALESCE((%s),FALSE) THEN %d", condition, i))
		args = append(args, values...)
	}
	clauses = append(clauses, "ELSE -1 END")
	authCompiler := expressionCompiler{schema: d.Schema, allowed: []string{"*"}}
	auth, authArgs, err := authCompiler.compile(read.RowFilter, 0)
	if err != nil {
		return "", err
	}
	args = append(args, p.TenantID, record)
	args = append(args, authArgs...)
	var matched int
	query := "SELECT " + strings.Join(clauses, " ") + " FROM " + quote(tableName(d.ID)) + " WHERE tenant_id=? AND id=? AND (" + auth + ")"
	err = tx.QueryRowContext(ctx, h.managedSQL(query), args...).Scan(&matched)
	if err == sql.ErrNoRows {
		return "", problem(404, "not_found", "记录不可访问")
	}
	if err != nil {
		return "", err
	}
	if err = h.recheck(ctx, p, "instance.read", d.ID, read); err != nil {
		return "", err
	}
	if matched < 0 {
		return routing.DefaultTransitionID, nil
	}
	return routing.Branches[matched].TransitionID, nil
}

func (h *handler) planLifecycleTransitions(ctx context.Context, tx *sql.Tx, p c.Principal, d c.Definition, record string, first c.LifecycleTransition) ([]c.LifecycleTransition, error) {
	path := []c.LifecycleTransition{first}
	seen := map[string]bool{}
	for {
		stage := path[len(path)-1].To
		routing := lifecycleRoutingFor(d.Schema.Lifecycle, stage)
		if routing == nil {
			return path, nil
		}
		if seen[stage] || len(path) > c.MaxLifecycleRouteHops {
			return nil, problem(422, "lifecycle_routing_cycle", "连续自动分支循环或超过8层")
		}
		seen[stage] = true
		if err := validateRoutingStage(d.Schema, stage, routing); err != nil {
			return nil, err
		}
		id, err := h.selectLifecycleBranch(ctx, tx, p, d, record, routing)
		if err != nil {
			return nil, err
		}
		move, ok := lifecycleTransition(d.Schema.Lifecycle, id)
		if !ok || move.From != stage {
			return nil, problem(422, "invalid_lifecycle_routing", "自动分支引用了其他阶段的流转")
		}
		path = append(path, move)
	}
}
