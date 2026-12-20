package data

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

func newTransactionLinkSQLFixture(t *testing.T, cardinality string) (*transactionFixture, c.CurrentDefinition) {
	return newTransactionLinkTopologyFixture(t, cardinality, "")
}

func newTransactionLinkTopologyFixture(t *testing.T, cardinality, topology string) (*transactionFixture, c.CurrentDefinition) {
	t.Helper()
	f := newTransactionFixture(t)
	return f, f.addLinkDefinition(t, cardinality, topology)
}

func (f *transactionFixture) addLinkDefinition(t *testing.T, cardinality, topology string, properties ...c.LinkProperty) c.CurrentDefinition {
	t.Helper()
	d := c.Definition{ID: c.NewID(), TenantID: f.p.TenantID, Kind: c.KindLink, Name: "事务关系", Link: &c.Link{SourceSchemaID: f.current.Definition.ID, TargetSchemaID: f.second.Definition.ID, ForwardName: "明细", ReverseName: "主记录", Cardinality: cardinality, OnDelete: "restrict", StorageBinding: &c.LinkStorageBinding{Mode: "managed"}}}
	d.Link.Properties = properties
	if topology != "" {
		d.Link.Topology = topology
		d.Link.TargetSchemaID = d.Link.SourceSchemaID
	}
	return f.publishTestLink(t, d)
}
func (f *transactionFixture) publishTestLink(t *testing.T, d c.Definition) c.CurrentDefinition {
	t.Helper()
	current := c.CurrentDefinition{Definition: d, ETag: digest(d), Status: "active"}
	f.defs[d.ID] = current
	operationID := c.NewID()
	for _, step := range []struct {
		path string
		body any
	}{
		{"prepare", c.PrepareRequest{Definition: d, Digest: current.ETag, OperationID: operationID}},
		{"activate", c.ActivateRequest{DefinitionID: d.ID, Digest: current.ETag, OperationID: operationID}},
	} {
		r := httptest.NewRequest("POST", "/internal/publications/"+step.path, bytes.NewReader(mustMutationJSON(t, step.body)))
		r.Header.Set("Authorization", "Bearer "+f.core.cfg.ServiceToken)
		r.Header.Set("X-Tenant-ID", f.p.TenantID)
		w := httptest.NewRecorder()
		f.handler.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("Link %s failed: %d", step.path, w.Code)
		}
	}
	t.Cleanup(func() { _, _ = f.engine.DB().Exec("DROP TABLE IF EXISTS " + quote(linkTableName(d.ID))) })
	return current
}

func transactionLinkCounts(t *testing.T, f *transactionFixture, linkID string) [5]int {
	t.Helper()
	base := f.transactionCounts()
	var edges int
	if err := f.engine.DB().QueryRow("SELECT COUNT(*) FROM "+quote(linkTableName(linkID))+" WHERE tenant_id=?", f.p.TenantID).Scan(&edges); err != nil {
		t.Fatal("count transaction relations failed")
	}
	return [5]int{base[0], base[1], base[2], base[3], edges}
}

func mixedLinkRequest(f *transactionFixture, link c.CurrentDefinition) c.WriteTransactionRequest {
	return c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: []c.TransactionOperation{transactionCreate(f.current.Definition.ID, "master", "MASTER"), transactionCreate(f.second.Definition.ID, "detail", "DETAIL")}, Links: []c.TransactionLinkCreate{{LinkID: link.Definition.ID, ClientKey: "edge", Source: c.TransactionEndpoint{ClientKey: "master"}, Target: c.TransactionEndpoint{ClientKey: "detail"}}}}
}

func TestMySQLTransactionLinksCommitReplayAndRevocation(t *testing.T) {
	f, link := newTransactionLinkSQLFixture(t, "1:N")
	existing := f.create("EXISTING")
	body := mixedLinkRequest(f, link)
	body.Operations = append(body.Operations,
		c.TransactionOperation{SchemaID: f.current.Definition.ID, Operation: "upsert", ClientKey: "existing", Match: &c.WriteMatch{IndexID: f.current.Definition.Schema.Indexes[0].ID, Values: map[string]json.RawMessage{testFieldCode: raw("EXISTING")}}, IfMatch: `"` + existing.ETag + `"`, Values: map[string]json.RawMessage{testFieldDept: raw("D2")}},
		transactionCreate(f.second.Definition.ID, "other-detail", "OTHER_DETAIL"))
	body.Links = append(body.Links, c.TransactionLinkCreate{LinkID: link.Definition.ID, ClientKey: "other-edge", Source: c.TransactionEndpoint{ClientKey: "existing"}, Target: c.TransactionEndpoint{ClientKey: "other-detail"}})
	before := transactionLinkCounts(t, f, link.Definition.ID)
	result := f.transaction(body, false, 200)
	if !result.Committed || len(result.Results) != 4 || len(result.LinkResults) != 2 || result.LinkResults[0].Instance.SourceID != result.Results[0].ID || result.LinkResults[1].Instance.SourceID != existing.ID {
		t.Fatal("object and Link transaction lost actual endpoint identities")
	}
	for i, edge := range result.LinkResults {
		var sourceID, targetID string
		if err := f.engine.DB().QueryRow("SELECT source_id,target_id FROM "+quote(linkTableName(link.Definition.ID))+" WHERE tenant_id=? AND id=?", f.p.TenantID, edge.Instance.ID).Scan(&sourceID, &targetID); err != nil || sourceID != edge.Instance.SourceID || targetID != edge.Instance.TargetID || edge.ClientKey != body.Links[i].ClientKey || edge.Instance.ETag == "" {
			t.Fatal("committed Link does not match the result")
		}
	}
	after := transactionLinkCounts(t, f, link.Definition.ID)
	if after != [5]int{before[0] + 1, before[1] + 2, before[2] + 6, before[3] + 1, before[4] + 2} {
		t.Fatal("data, Link, outbox or receipt count incorrect")
	}
	for _, lookup := range []bool{true, false} {
		replayed := f.transaction(body, lookup, 200)
		if !replayed.Replayed || !replayed.Committed || digest(replayed.Results) != digest(result.Results) || digest(replayed.LinkResults) != digest(result.LinkResults) || transactionLinkCounts(t, f, link.Definition.ID) != after {
			t.Fatal("lost-response recovery reran objects or relations")
		}
	}
	changed := body
	changed.Links = append([]c.TransactionLinkCreate(nil), body.Links...)
	changed.Links[0].Target.ClientKey = "other-detail"
	f.transaction(changed, true, 409)
	f.transaction(changed, false, 409)
	// Current access revocation must preserve the committed receipt and return
	// no old relation identity, even when object writes remain allowed.
	f.mu.Lock()
	f.policy["link.create"] = c.Decision{Allow: false, State: "mutation-policy-1"}
	f.mu.Unlock()
	f.transaction(body, true, 403)
	f.mu.Lock()
	delete(f.policy, "link.create")
	f.mu.Unlock()
	if restored := f.transaction(body, true, 200); !restored.Committed || digest(restored.LinkResults) != digest(result.LinkResults) {
		t.Fatal("revocation replaced committed relation evidence")
	}
	other := f.p
	other.Subject = "another-user"
	if isolated, err := f.core.executeWriteTransaction(context.Background(), other, body, true); err != nil || isolated.Status != "not_found" || len(isolated.LinkResults) != 0 {
		t.Fatal("Link receipts leaked across subjects")
	}
}

func TestMySQLTransactionLinksAfterThrottling(t *testing.T) {
	for _, scenario := range []string{"queue_timeout", "queue_full", "revoked_before_retry"} {
		t.Run(scenario, func(t *testing.T) {
			f, link := newTransactionLinkSQLFixture(t, "1:N")
			body := mixedLinkRequest(f, link)
			before := transactionLinkCounts(t, f, link.Definition.ID)
			r := httptest.NewRequest("POST", "/data/transactions", bytes.NewReader(mustMutationJSON(t, body)))
			r = r.WithContext(platform.WithPrincipal(r.Context(), f.p))
			w := httptest.NewRecorder()
			// Reserve the process budget deterministically. Release it before
			// checking persistence or making any subsequent HTTP call.
			func() {
				dataServiceLimiter.slots <- struct{}{}
				defer func() { <-dataServiceLimiter.slots }()
				if scenario != "queue_timeout" {
					for range cap(dataServiceLimiter.pending) {
						dataServiceLimiter.pending <- struct{}{}
						defer func() { <-dataServiceLimiter.pending }()
					}
				}
				f.handler.ServeHTTP(w, r)
			}()
			requireBudgetError(t, w, 429, "data_busy")
			if w.Header().Get("Retry-After") != "1" || transactionLinkCounts(t, f, link.Definition.ID) != before {
				t.Fatal("throttled request changed storage or lacked retry guidance")
			}
			revoked := scenario == "revoked_before_retry"
			if revoked {
				f.mu.Lock()
				f.policy["link.create"] = c.Decision{Allow: false, State: "mutation-policy-1"}
				f.mu.Unlock()
			}
			time.Sleep(time.Second) // Honor Retry-After before a client retry.
			if revoked {
				// Without current permission, missing status must not be disclosed.
				f.transaction(body, true, 403)
			} else if absent := f.transaction(body, true, 200); absent.Status != "not_found" || absent.Committed || absent.Replayed {
				t.Fatal("throttled transaction unexpectedly has a receipt")
			}
			if transactionLinkCounts(t, f, link.Definition.ID) != before {
				t.Fatal("status lookup after throttling modified storage")
			}
			result := f.transaction(body, false, 200)
			want := before
			want[3]++ // Both final outcomes persist exactly one receipt.
			if revoked {
				if result.Committed || result.Status != "failed" || result.Error == nil || result.Error.Code != "forbidden" ||
					len(result.Results) != 0 || len(result.LinkResults) != 0 {
					t.Fatal("retry ignored revoked Link permission")
				}
			} else {
				want[0]++
				want[1]++
				want[2] += 3
				want[4]++
				if !result.Committed || len(result.Results) != 2 || len(result.LinkResults) != 1 ||
					result.LinkResults[0].Instance.SourceID != result.Results[0].ID || result.LinkResults[0].Instance.TargetID != result.Results[1].ID {
					t.Fatal("retry did not commit the full transaction")
				}
			}
			if result.Replayed || transactionLinkCounts(t, f, link.Definition.ID) != want {
				t.Fatal("first admitted request did not produce exactly one outcome")
			}
			for _, lookup := range []bool{true, false} {
				replay := f.transaction(body, lookup, 200)
				if !replay.Replayed || replay.Committed != result.Committed || replay.Status != result.Status ||
					digest(replay.Results) != digest(result.Results) || digest(replay.LinkResults) != digest(result.LinkResults) ||
					(revoked && (replay.Error == nil || replay.Error.Code != "forbidden")) ||
					transactionLinkCounts(t, f, link.Definition.ID) != want {
					t.Fatal("status or duplicate submission changed the original retry outcome")
				}
			}
		})
	}
}

func TestMySQLTransactionLinksRollbackOnEndpointAndCardinality(t *testing.T) {
	for _, failure := range []string{"missing_endpoint", "hidden_endpoint", "duplicate_pair", "cardinality", "precommit_guard"} {
		t.Run(failure, func(t *testing.T) {
			f, link := newTransactionLinkSQLFixture(t, "1:1")
			body := mixedLinkRequest(f, link)
			want := "not_found"
			switch failure {
			case "missing_endpoint":
				body.Links[0].Target = c.TransactionEndpoint{ID: c.NewID()}
			case "hidden_endpoint":
				f.mu.Lock()
				f.policy["instance.read"] = c.Decision{Allow: true, ReadFields: []string{"*"}, WriteFields: []string{"*"}, State: "mutation-policy-1", RowFilter: &c.Expression{Op: "eq", Field: testFieldDept, Value: raw("HIDDEN")}}
				f.mu.Unlock()
			case "duplicate_pair":
				second := body.Links[0]
				second.ClientKey = "duplicate"
				body.Links = append(body.Links, second)
				want = "constraint_conflict"
			case "cardinality":
				body.Operations = append(body.Operations, transactionCreate(f.second.Definition.ID, "other-detail", "OTHER_DETAIL"))
				second := body.Links[0]
				second.ClientKey, second.Target.ClientKey = "other-edge", "other-detail"
				body.Links = append(body.Links, second)
				want = "constraint_conflict"
			case "precommit_guard":
				want = "session_revoked"
			}
			before := transactionLinkCounts(t, f, link.Definition.ID)
			var failed c.WriteTransactionResult
			if failure == "precommit_guard" {
				calls := 0
				var err error
				failed, err = f.core.executeGuardedWriteTransaction(context.Background(), f.p, body, false, func(context.Context) error {
					calls++
					if calls > 1 {
						return problem(401, "session_revoked", "会话已撤销")
					}
					return nil
				})
				if err != nil || calls != 2 {
					t.Fatal("mixed transaction did not reach commit guard")
				}
			} else {
				failed = f.transaction(body, false, 200)
			}
			if failed.Committed || failed.Status != "failed" || failed.Error == nil || failed.Error.Code != want || len(failed.Results) != 0 || len(failed.LinkResults) != 0 {
				t.Fatal("failed mixed transaction exposed partial success")
			}
			after := transactionLinkCounts(t, f, link.Definition.ID)
			if after != [5]int{before[0], before[1], before[2], before[3] + 1, before[4]} {
				t.Fatal("failed mixed transaction retained objects, relations or outbox")
			}
			for _, lookup := range []bool{true, false} {
				replayed := f.transaction(body, lookup, 200)
				if !replayed.Replayed || replayed.Status != "failed" || len(replayed.LinkResults) != 0 || transactionLinkCounts(t, f, link.Definition.ID) != after {
					t.Fatal("failed relation recovery changed business data")
				}
			}
		})
	}
}

func TestMySQLTransactionLinksReplayChecksHistoricalAndCurrentRows(t *testing.T) {
	f, link := newTransactionLinkSQLFixture(t, "1:N")
	body := mixedLinkRequest(f, link)
	result := f.transaction(body, false, 200)
	if !result.Committed {
		t.Fatal("mixed transaction did not commit")
	}
	// Move both endpoints into D2 using the public single-schema transaction,
	// leaving historical D1 values in the relation receipt.
	for i, schema := range []string{f.current.Definition.ID, f.second.Definition.ID} {
		update := c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: []c.TransactionOperation{{SchemaID: schema, Operation: "update", ClientKey: "change", ID: result.Results[i].ID, IfMatch: `"` + result.Results[i].ETag + `"`, Values: map[string]json.RawMessage{testFieldDept: raw("D2")}}}}
		if !f.transaction(update, false, 200).Committed {
			t.Fatal("endpoint update failed")
		}
	}
	for _, visible := range []string{"D1", "D2"} {
		f.mu.Lock()
		f.policy["instance.read"] = c.Decision{Allow: true, ReadFields: []string{"*"}, WriteFields: []string{"*"}, State: "mutation-policy-1", RowFilter: &c.Expression{Op: "eq", Field: testFieldDept, Value: raw(visible)}}
		f.mu.Unlock()
		status := 403 // D2 rejects the historical D1 snapshot.
		if visible == "D1" {
			status = 404
		} // D1 rejects the current D2 endpoint.
		f.transaction(body, true, status)
	}
	f.mu.Lock()
	delete(f.policy, "instance.read")
	f.mu.Unlock()
	if restored := f.transaction(body, true, 200); !restored.Committed || digest(restored.LinkResults) != digest(result.LinkResults) {
		t.Fatal("row denial changed original Link receipt")
	}
}

func TestMySQLTransactionLinkPropertyWriteAndRecovery(t *testing.T) {
	f := newTransactionFixture(t)
	field := c.LinkProperty{ID: c.NewID(), Name: "用量", DataType: "decimal"}
	link := f.addLinkDefinition(t, "1:N", "", field)
	body := mixedLinkRequest(f, link)
	const amount = "9007199254740993.123456789012"
	body.Links[0].LinkETag = link.ETag
	body.Links[0].Values = map[string]json.RawMessage{field.ID: raw(amount)}
	setGrant := func(fields ...string) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.policy["link.create"] = c.Decision{Allow: true, State: "mutation-policy-1", LinkPropertyScope: true, WriteFields: fields}
		f.policy["link.query"] = c.Decision{Allow: false, State: "mutation-policy-1"}
	}
	setGrant(field.ID)
	before := transactionLinkCounts(t, f, link.Definition.ID)
	duplicate := body
	duplicate.IdempotencyKey = c.NewID()
	conflict := body.Links[0]
	conflict.ClientKey = "duplicate"
	duplicate.Links = []c.TransactionLinkCreate{body.Links[0], conflict}
	failed := f.transaction(duplicate, false, 200)
	before[3]++
	if failed.Status != "failed" || failed.Error == nil || failed.Error.Code != "constraint_conflict" || len(failed.LinkResults) > 0 || transactionLinkCounts(t, f, link.Definition.ID) != before {
		t.Fatal("duplicate edge did not roll back values, objects and events")
	}
	result := f.transaction(body, false, 200)
	if !result.Committed || len(result.LinkResults) != 1 || result.LinkResults[0].Instance.Values != nil {
		t.Fatal("write-only property was rejected or returned")
	}
	edge := result.LinkResults[0].Instance
	var payload []byte
	if err := f.engine.DB().QueryRow("SELECT edge_values FROM "+quote(linkTableName(edge.LinkID))+" WHERE tenant_id=? AND id=?", f.p.TenantID, edge.ID).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	var values map[string]string
	if json.Unmarshal(payload, &values) != nil || len(values) != 1 || values[field.ID] != amount {
		t.Fatal("edge property lost precision")
	}
	var receipt, event []byte
	if err := f.engine.DB().QueryRow("SELECT response FROM af_data_transaction_receipts WHERE tenant_id=? AND subject_id=? AND request_key=?", f.p.TenantID, f.p.Subject, body.IdempotencyKey).Scan(&receipt); err != nil {
		t.Fatal(err)
	}
	if err := f.engine.DB().QueryRow("SELECT payload FROM af_data_outbox WHERE tenant_id=? AND entity_id=? AND event_type='link.created'", f.p.TenantID, edge.ID).Scan(&event); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(receipt, []byte(amount)) || bytes.Contains(event, []byte(amount)) {
		t.Fatal("edge value appeared in event or receipt")
	}
	after := transactionLinkCounts(t, f, link.Definition.ID)
	changed := body
	changed.Links = append([]c.TransactionLinkCreate(nil), body.Links...)
	changed.Links[0].Values = map[string]json.RawMessage{field.ID: raw("2")}
	setGrant()
	for _, lookup := range []bool{false, true} {
		f.transaction(body, lookup, 403)
	}
	setGrant(field.ID)
	for _, lookup := range []bool{false, true} {
		f.transaction(changed, lookup, 409)
		replay := f.transaction(body, lookup, 200)
		if !replay.Replayed || !replay.Committed || digest(replay.LinkResults) != digest(result.LinkResults) || transactionLinkCounts(t, f, link.Definition.ID) != after {
			t.Fatal("recovery changed edge state or returned private values")
		}
	}
}
