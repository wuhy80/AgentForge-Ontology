package data

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestSavedQuerySnapshotBudgetAndCanceledLease(t *testing.T) {
	f := newSavedQueriesFixture(t)
	group := c.SessionGroup{ID: c.NewID(), Name: "验收组"}
	user := c.User{ID: "saved-owner", TenantID: f.tenant, Enabled: true, SessionGroups: []c.SessionGroup{group}}
	f.config.SessionChecker = savedQueryTestSession(func(context.Context, c.SessionCheck) (c.Session, error) {
		return c.Session{User: user, ExpiresAt: time.Now().Add(time.Hour).Unix()}, nil
	})
	f.app = NewHandler(f.config)
	saved := mutationDecode[c.SavedQuery](t, f.own("POST", "/data/saved-queries", "", f.input, 201))
	template := "/data/saved-queries/" + saved.ID
	f.own("PUT", template+"/sharing", saved.ETag, c.SavedQuerySharing{GroupID: group.ID}, 204)
	saved = mutationDecode[c.SavedQuery](t, f.own("GET", template, "", nil, 200))
	path := template + "/snapshot"
	req := c.SavedQuerySnapshotInput{IntervalMinutes: 1, Parameters: map[string]json.RawMessage{"state": raw("A")}}
	rows := make([][]any, maxSnapshotRows)
	for i := range rows {
		rows[i] = []any{"A", nil}
	}
	insertAggregateRows(t, f.mappedIntegrationFixture, f.definition, rows)
	initial := mutationDecode[c.SavedQuerySnapshot](t, f.own("POST", path, saved.ETag, req, 201))
	result := mutationDecode[c.QueryResult](t, f.own("GET", path+"/result", "", nil, 200))
	if len(result.Data) != maxSnapshotRows || result.HasMore {
		t.Fatal("snapshot truncated to template page size")
	}
	due := func() {
		t.Helper()
		if _, err := f.engine.DB().Exec("UPDATE af_data_saved_query_snapshots SET due_at=UTC_TIMESTAMP(6) WHERE tenant_id=? AND template_id=?", f.tenant, saved.ID); err != nil {
			t.Fatal(err)
		}
	}
	due()
	unchangedWorker := &handler{cfg: f.config, client: f.config.HTTPClient}
	if err := unchangedWorker.refreshSnapshotBatch(f.ctx, f.tenant); err != nil {
		t.Fatal(err)
	}
	unchanged := mutationDecode[c.SavedQuerySnapshot](t, f.own("GET", path, "", nil, 200))
	if unchanged.ResultRevision != 1 {
		t.Fatal("observation time alone incremented content revision")
	}
	f.own("GET", path+"/result", "", nil, 200)
	cfg := f.config
	entered, resume := make(chan struct{}), make(chan struct{})
	cfg.SessionChecker = savedQueryTestSession(func(ctx context.Context, check c.SessionCheck) (c.Session, error) {
		select {
		case <-entered:
		default:
			close(entered)
		}
		select {
		case <-resume:
		case <-ctx.Done():
			return c.Session{}, ctx.Err()
		}
		return f.config.SessionChecker.CheckSession(ctx, check)
	})
	h := &handler{cfg: cfg, client: cfg.HTTPClient}
	due()
	done := make(chan error, 1)
	go func() { done <- h.refreshSnapshotBatch(f.ctx, f.tenant) }()
	defer func() {
		select {
		case <-resume:
		default:
			close(resume)
		}
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("worker did not claim due subscription")
	}
	f.own("DELETE", path, initial.ID, nil, 204)
	next := mutationDecode[c.SavedQuerySnapshot](t, f.own("POST", path, saved.ETag, req, 201))
	close(resume)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	status := mutationDecode[c.SavedQuerySnapshot](t, f.own("GET", path, "", nil, 200))
	if status.ID != next.ID || !status.CheckedAt.Equal(next.CheckedAt) || status.ResultRevision != 1 {
		t.Fatal("old lease overwrote the new subscription")
	}
	insertAggregateRows(t, f.mappedIntegrationFixture, f.definition, [][]any{{"A", nil}})
	due()
	if err := h.refreshSnapshotBatch(f.ctx, f.tenant); err != nil {
		t.Fatal(err)
	}
	status = mutationDecode[c.SavedQuerySnapshot](t, f.own("GET", path, "", nil, 200))
	if !status.Failed {
		t.Fatal("over-budget refresh was marked successful")
	}
	var size int
	if err := f.engine.DB().QueryRow("SELECT OCTET_LENGTH(payload) FROM af_data_saved_query_snapshots WHERE tenant_id=? AND template_id=?", f.tenant, saved.ID).Scan(&size); err != nil || size != 0 {
		t.Fatal("failed refresh retained business data")
	}
	f.own("GET", path+"/result", "", nil, 422)
	f.own("DELETE", path, next.ID, nil, 204)
	f.own("POST", path, saved.ETag, req, 422)
}
