package data

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

func TestMySQLQueryCapacityBaseline(t *testing.T) {
	if os.Getenv("ONTOLOGY_TEST_CAPACITY") != "1" {
		t.Skip("set ONTOLOGY_TEST_CAPACITY=1 and MYSQL_TEST_DSN for the isolated capacity baseline")
	}
	if os.Getenv("MYSQL_TEST_DSN") == "" {
		t.Fatal("MYSQL_TEST_DSN must point to an isolated database")
	}
	f, schema := newAggregateFixture(t)
	if os.Getenv("ONTOLOGY_TEST_CAPACITY_REPLICAS") == "2" {
		handlers := [2]http.Handler{f.app, NewHandler(f.config)}
		var sequence atomic.Uint64
		f.app = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			handlers[sequence.Add(1)%2].ServeHTTP(w, r)
		})
	}
	const warmup, samples = 10, 100
	rowCount := 1000
	if raw := os.Getenv("ONTOLOGY_TEST_CAPACITY_ROWS"); raw != "" {
		var err error
		rowCount, err = strconv.Atoi(raw)
		if err != nil || rowCount < 1000 || rowCount > 10000 {
			t.Fatal("ONTOLOGY_TEST_CAPACITY_ROWS must be between 1000 and 10000")
		}
	}
	fanout := 2
	if raw := os.Getenv("ONTOLOGY_TEST_CAPACITY_FANOUT"); raw != "" {
		var err error
		fanout, err = strconv.Atoi(raw)
		if err != nil || fanout < 1 || fanout > 16 {
			t.Fatal("ONTOLOGY_TEST_CAPACITY_FANOUT must be between 1 and 16")
		}
	}
	hotspots := os.Getenv("ONTOLOGY_TEST_CAPACITY_HOTSPOTS") == "1"
	t.Logf("rows=%d fanout=%d hotspots=%t", rowCount, fanout, hotspots)
	rows := make([][]any, rowCount)
	for i := range rows {
		rows[i] = []any{fmt.Sprintf("group-%02d", i%32), "12.500000", i, "allowed"}
	}
	insertAggregateRows(t, f, schema, rows)

	entity := c.QuerySpec{From: c.Source{SchemaID: schema.ID}, Select: []string{schema.Schema.Properties[0].ID}, Page: c.Page{Limit: 50}}
	page := f.query(entity, 200)
	if len(page.Data) != 50 || page.NextCursor == "" {
		t.Fatal("fixture must produce a full first page and continuation")
	}
	continuation := entity
	continuation.Page.Cursor = page.NextCursor
	aggregate := mysqlAggregateQuery(schema)
	aggregate.Page.Limit = 50
	link := c.Definition{ID: c.NewID(), TenantID: f.tenant, CategoryID: schema.CategoryID, GroupID: schema.GroupID, Kind: c.KindLink, Name: "容量关联",
		Link: &c.Link{SourceSchemaID: schema.ID, TargetSchemaID: schema.ID, ForwardName: "后继", ReverseName: "前驱", Cardinality: "N:M", OnDelete: "restrict", StorageBinding: &c.LinkStorageBinding{Mode: "managed"}}}
	publishRowDefinition(t, f, link)
	table := quote(linkTableName(link.ID))
	t.Cleanup(func() { _, _ = f.engine.DB().Exec("DROP TABLE IF EXISTS " + table) })
	ids, err := f.engine.DB().QueryContext(f.ctx, "SELECT id,"+quote(columnName(entity.Select[0]))+" FROM "+quote(tableName(schema.ID))+" WHERE tenant_id=? ORDER BY id", f.tenant)
	if err != nil {
		t.Fatal(err)
	}
	defer ids.Close()
	var ordered []string
	var rootGroups []string
	for ids.Next() {
		var id, group string
		if err := ids.Scan(&id, &group); err != nil {
			t.Fatal(err)
		}
		ordered = append(ordered, id)
		rootGroups = append(rootGroups, group)
	}
	if ids.Err() != nil || len(ordered) != rowCount {
		t.Fatalf("unexpected capacity seed: %d rows, %v", len(ordered), ids.Err())
	}
	edges := make([][]int, rowCount)
	for start := 0; start < len(ordered); start += 100 {
		batch := ordered[start:min(start+100, len(ordered))]
		values := make([]any, 0, len(batch)*fanout*5)
		for i, id := range batch {
			root := start + i
			degree := fanout
			if hotspots && root%32 == 0 {
				degree = max(fanout, 16)
			}
			for offset := 1; offset <= degree; offset++ {
				target := (root + offset) % rowCount
				edges[root] = append(edges[root], target)
				values = append(values, f.tenant, c.NewID(), id, ordered[target], c.NewID())
			}
		}
		_, err := f.engine.DB().ExecContext(f.ctx, "INSERT INTO "+table+" (tenant_id,id,source_id,target_id,etag) VALUES "+
			strings.TrimSuffix(strings.Repeat("(?,?,?,?,?),", len(values)/5), ","), values...)
		if err != nil {
			t.Fatal(err)
		}
	}
	relation := entity
	relation.Relation = &c.RelationFilter{LinkID: link.ID, Direction: "out", Operator: "exists"}
	fixed := c.QuerySpec{From: entity.From, Page: entity.Page, Select: []string{"n0." + entity.Select[0]}, Rows: &c.RowQuery{
		Nodes: []c.RowQueryNode{{ID: "n0", SchemaID: schema.ID, Alias: "a"}, {ID: "n1", SchemaID: schema.ID, Alias: "b"}, {ID: "n2", SchemaID: schema.ID, Alias: "c"}},
		Joins: []c.RowQueryJoin{{From: "n0", To: "n1", LinkID: link.ID, Direction: "out"}, {From: "n1", To: "n2", LinkID: link.ID, Direction: "out"}},
	}}
	fixed.Where = &c.Expression{Op: "eq", Field: fixed.Select[0], Value: raw("group-00")}
	if os.Getenv("ONTOLOGY_TEST_CAPACITY_WIDE_PATH") == "1" {
		wide := fixed
		wide.Where = nil
		started := time.Now()
		response := f.request("POST", "/data/query", wide, false)
		if response.Code == 504 {
			requireBudgetError(t, response, 504, "request_timeout")
		} else if response.Code != 200 {
			t.Fatalf("wide fixed path: %d %s", response.Code, response.Body)
		}
		t.Logf("unfiltered fixed path returned HTTP %d in %s", response.Code, time.Since(started))
	}
	grouped := fixed
	grouped.Rows = &c.RowQuery{Nodes: fixed.Rows.Nodes[:2], Joins: fixed.Rows.Joins[:1]}
	grouped.Select = nil
	grouped.Aggregate = &c.AggregateQuery{GroupBy: fixed.Select, Measures: []c.AggregateMeasure{{ID: "mEdges", Op: "count"}}}
	if mode := os.Getenv("ONTOLOGY_TEST_CAPACITY_RELATION_AGGREGATE"); mode != "" {
		hops, err := strconv.Atoi(mode)
		if err != nil || hops < 1 || hops > maxRowQueryJoins {
			t.Fatal("aggregate capacity requires 1 to 4 hops")
		}
		path := &c.RowQuery{Nodes: fixed.Rows.Nodes[:1]}
		for i := 1; i <= hops; i++ {
			node := fmt.Sprintf("n%d", i)
			path.Nodes = append(path.Nodes, c.RowQueryNode{ID: node, SchemaID: schema.ID, Alias: node})
			path.Joins = append(path.Joins, c.RowQueryJoin{From: fmt.Sprintf("n%d", i-1), To: node, LinkID: link.ID, Direction: "out"})
		}
		grouped.Rows = path
		if hops == 4 {
			detail := fixed
			detail.Rows = path
			detail.Page.Limit = 10
			first := f.query(detail, 200)
			if len(first.Rows) != 10 || first.NextCursor == "" {
				t.Fatal("four-hop detail did not produce a continuation")
			}
			detail.Page.Cursor = first.NextCursor
			second := f.query(detail, 200)
			seen := map[string]bool{}
			for _, page := range []c.QueryResult{first, second} {
				if len(page.Rows) != 10 {
					t.Fatal("four-hop detail page was incomplete")
				}
				for _, row := range page.Rows {
					if len(row.Entities) != 5 || seen[row.ID] {
						t.Fatal("four-hop detail lost a role or repeated a row")
					}
					seen[row.ID] = true
				}
			}
			detail.Page.Cursor = ""
			detail.Where = &c.Expression{Op: "eq", Field: "n4." + entity.Select[0], Value: raw("group-00")}
			last := f.query(detail, 200)
			if len(last.Rows) != 10 {
				t.Fatal("four-hop terminal filter did not return a full page")
			}
		}
		grouped.Aggregate.Measures = append(grouped.Aggregate.Measures,
			c.AggregateMeasure{ID: "mTargets", Op: "countDistinct", Field: path.Nodes[hops].ID})
		targets := map[string]map[int]bool{}
		counts := map[string]int{}
		for i, group := range rootGroups {
			if targets[group] == nil {
				targets[group] = map[int]bool{}
			}
			reached := map[int]int{i: 1}
			for range hops {
				next := map[int]int{}
				for node, paths := range reached {
					for _, target := range edges[node] {
						next[target] += paths
					}
				}
				reached = next
			}
			for endpoint, paths := range reached {
				targets[group][endpoint] = true
				counts[group] += paths
			}
		}
		for _, filtered := range []bool{true, false} {
			spec := grouped
			if !filtered {
				spec.Where = nil
			}
			t.Run(fmt.Sprintf("filtered=%t", filtered), func(t *testing.T) {
				if mixed := os.Getenv("ONTOLOGY_TEST_CAPACITY_MIXED"); mixed == "1" || mixed == "api" {
					stop := mixCapacityWrites(t, f, schema, ordered, mixed == "api")
					defer stop()
				}
				measureRelationAggregateCapacity(t, f, link.ID, spec, counts, targets)
			})
		}
		return
	}
	for _, workload := range []struct {
		name string
		spec c.QuerySpec
		want int
	}{{"entity", entity, 50}, {"continuation", continuation, 50}, {"aggregate", aggregate, 32},
		{"relation_filter", relation, 50}, {"relation_aggregate", grouped, 1}, {"fixed_path", fixed, min(50, ((rowCount+31)/32)*fanout*fanout)}} {
		t.Log(workload.name)
		if workload.name == "fixed_path" {
			started := time.Now()
			probe := f.request("POST", "/data/query", workload.spec, false)
			if probe.Code == 504 {
				var outcome c.Error
				if err := json.Unmarshal(probe.Body.Bytes(), &outcome); err != nil || outcome.Code != "request_timeout" {
					t.Fatalf("unexpected fixed-path timeout: %s", probe.Body)
				}
				t.Logf("fixed path exceeded request budget after %s", time.Since(started))
				continue
			}
			if probe.Code != 200 {
				t.Fatalf("unexpected fixed-path response: %d %s", probe.Code, probe.Body)
			}
		}
		measureDataCapacity(t, warmup, samples, func() {
			result := f.query(workload.spec, 200)
			if len(result.Data)+len(result.Rows)+len(result.AggregateRows) != workload.want {
				t.Fatalf("unexpected result size for %s", workload.name)
			}
		})
	}
}

func mixCapacityWrites(t *testing.T, f *mappedIntegrationFixture, schema c.Definition, ids []string, publicAPI bool) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(f.ctx)
	type outcome struct {
		count, throttled int
		err              error
	}
	done := make(chan outcome, 1)
	go func() {
		var result outcome
		defer func() { done <- result }()
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		column := quote(columnName(schema.Schema.Properties[2].ID))
		statement := "UPDATE " + quote(tableName(schema.ID)) + " SET " + column + "=" + column + "+1 WHERE tenant_id=? AND id=?"
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				var err error
				if publicAPI {
					response := f.request("POST", "/data/schemas/"+schema.ID+"/instances", c.WriteRequest{
						IdempotencyKey: c.NewID(),
						Values:         map[string]json.RawMessage{schema.Schema.Properties[0].ID: raw("isolated-write"), schema.Schema.Properties[3].ID: raw("allowed")},
					}, false)
					if response.Code == http.StatusTooManyRequests {
						var failure c.Error
						if json.Unmarshal(response.Body.Bytes(), &failure) == nil && failure.Code == "data_busy" {
							result.throttled++
							continue
						}
					}
					if response.Code != 201 {
						err = fmt.Errorf("capacity create returned HTTP %d: %s", response.Code, response.Body)
					}
				} else {
					_, err = f.engine.DB().ExecContext(ctx, statement, f.tenant, ids[result.count%len(ids)])
				}
				if err != nil {
					if ctx.Err() == nil {
						result.err = err
					}
					return
				}
				result.count++
			}
		}
	}()
	return func() {
		cancel()
		result := <-done
		if result.err != nil || result.count == 0 {
			t.Errorf("mixed workload writes=%d err=%v", result.count, result.err)
		}
		t.Logf("mixed workload successful writes=%d throttled=%d public_api=%t", result.count, result.throttled, publicAPI)
	}
}

func measureRelationAggregateCapacity(t *testing.T, f *mappedIntegrationFixture, linkID string, spec c.QuerySpec, counts map[string]int, targets map[string]map[int]bool) {
	t.Helper()
	stats := func() (fetches uint64) {
		t.Helper()
		err := f.engine.DB().QueryRowContext(f.ctx, `SELECT COALESCE(SUM(COUNT_FETCH),0)
FROM performance_schema.table_io_waits_summary_by_table WHERE OBJECT_SCHEMA=DATABASE() AND OBJECT_NAME IN (?,?)`,
			linkTableName(linkID), tableName(spec.From.SchemaID)).Scan(&fetches)
		if err != nil {
			t.Fatal(err)
		}
		return
	}
	before := stats()
	defer func() {
		after := stats()
		if after == before {
			t.Log("aggregate table fetch counters unavailable")
		} else {
			t.Logf("aggregate table fetches=%d", after-before)
		}
	}()
	wantGroups := len(counts)
	if spec.Where != nil {
		wantGroups = 1
	}
	run := func() int {
		response := f.request("POST", "/data/query", spec, false)
		if response.Code == 504 {
			requireBudgetError(t, response, 504, "request_timeout")
			return response.Code
		}
		if response.Code != 200 {
			t.Fatalf("aggregate HTTP %d: %s", response.Code, response.Body)
		}
		var result c.QueryResult
		if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || len(result.AggregateRows) != wantGroups {
			t.Fatalf("unexpected groups: %d, %v", len(result.AggregateRows), err)
		}
		seen := map[string]bool{}
		for _, group := range result.AggregateRows {
			var key string
			if err := json.Unmarshal(group.Values[spec.Aggregate.GroupBy[0]], &key); err != nil {
				t.Fatal(err)
			}
			var count string
			if err := json.Unmarshal(group.Values["mEdges"], &count); err != nil {
				t.Fatal(err)
			}
			n, err := strconv.Atoi(count)
			if err != nil || n != counts[key] || seen[key] || spec.Where != nil && key != "group-00" {
				t.Fatalf("aggregate paths for %s: got %q, want %d", key, count, counts[key])
			}
			seen[key] = true
			if raw := group.Values["mTargets"]; raw != nil {
				var distinct string
				if err := json.Unmarshal(raw, &distinct); err != nil {
					t.Fatal(err)
				}
				unique, err := strconv.Atoi(distinct)
				if err != nil || unique != len(targets[key]) {
					t.Fatalf("distinct endpoint count for %s: got %q, want %d", key, distinct, len(targets[key]))
				}
			}
		}
		return response.Code
	}
	started := time.Now()
	status := run()
	t.Logf("probe HTTP %d: %s", status, time.Since(started))
	if status == 200 {
		measureDataCapacity(t, 3, 30, func() {
			if run() != 200 {
				t.Fatal("aggregate timed out during sampling")
			}
		})
	}
}

func TestMySQLMixedWriteCapacityBaseline(t *testing.T) {
	if os.Getenv("ONTOLOGY_TEST_CAPACITY") != "1" {
		t.Skip("set ONTOLOGY_TEST_CAPACITY=1 for the isolated capacity baseline")
	}
	if os.Getenv("MYSQL_TEST_DSN") == "" {
		t.Fatal("MYSQL_TEST_DSN must point to an isolated database")
	}
	f, link := newTransactionLinkSQLFixture(t, "1:N")
	sequence := 0
	measureDataCapacity(t, 10, 100, func() {
		sequence++
		request := mixedLinkRequest(f, link)
		request.Operations[0] = transactionCreate(f.current.Definition.ID, "master", fmt.Sprintf("MASTER-%03d", sequence))
		request.Operations[1] = transactionCreate(f.second.Definition.ID, "detail", fmt.Sprintf("DETAIL-%03d", sequence))
		result := f.transaction(request, false, 200)
		if !result.Committed || len(result.Results) != 2 || len(result.LinkResults) != 1 {
			t.Fatal("mixed transaction did not commit two objects and one edge")
		}
	})
}

func measureDataCapacity(t *testing.T, warmup, samples int, run func()) {
	t.Helper()
	durations := make([]time.Duration, samples)
	for i := -warmup; i < samples; i++ {
		started := time.Now()
		run()
		if i >= 0 {
			durations[i] = time.Since(started)
		}
	}
	slices.Sort(durations)
	percentile := func(p int) time.Duration { return durations[(samples*p+99)/100-1] }
	t.Logf("warmup=%d samples=%d concurrency=1 p50=%s p95=%s p99=%s",
		warmup, samples, percentile(50), percentile(95), percentile(99))
}

func TestMySQLConcurrentCapacityBaseline(t *testing.T) {
	if os.Getenv("ONTOLOGY_TEST_CAPACITY") != "1" {
		t.Skip("set ONTOLOGY_TEST_CAPACITY=1 for the isolated capacity baseline")
	}
	f, link := newTransactionLinkSQLFixture(t, "1:N")
	for _, clients := range []int{2, 4, 8} {
		var workers sync.WaitGroup
		const perClient = 16
		before := transactionLinkCounts(t, f, link.Definition.ID)
		durations := make([]time.Duration, clients*perClient)
		responses := make([]*httptest.ResponseRecorder, len(durations))
		writes := make([]c.WriteTransactionRequest, len(durations))
		for client := range clients {
			workers.Go(func() {
				for i := range perClient {
					slot := client*perClient + i
					path := "/data/query"
					payload, _ := json.Marshal(c.QuerySpec{From: c.Source{SchemaID: f.current.Definition.ID},
						Select: []string{testFieldCode}, Page: c.Page{Limit: 20}})
					if i%4 == 0 {
						path = "/data/transactions"
						request := mixedLinkRequest(f, link)
						label := fmt.Sprintf("%d-%d", clients, slot)
						request.Operations[0] = transactionCreate(f.current.Definition.ID, "master", "M-"+label)
						request.Operations[1] = transactionCreate(f.second.Definition.ID, "detail", "D-"+label)
						writes[slot] = request
						payload, _ = json.Marshal(request)
					}
					r := httptest.NewRequest("POST", path, bytes.NewReader(payload))
					r = r.WithContext(platform.WithPrincipal(r.Context(), f.p))
					w := httptest.NewRecorder()
					start := time.Now()
					f.handler.ServeHTTP(w, r)
					durations[slot], responses[slot] = time.Since(start), w
				}
			})
		}
		workers.Wait()
		// Check receipts outside the measured window, without retrying a mutation.
		success := make([]time.Duration, 0, len(responses))
		committed, writeBusy, queryBusy := 0, 0, 0
		for slot, w := range responses {
			request := writes[slot]
			isWrite := request.IdempotencyKey != ""
			switch w.Code {
			case http.StatusOK:
				if isWrite {
					result := mutationDecode[c.WriteTransactionResult](t, w)
					if !result.Committed || result.Replayed || len(result.Results) != 2 || len(result.LinkResults) != 1 ||
						result.LinkResults[0].Instance.SourceID != result.Results[0].ID || result.LinkResults[0].Instance.TargetID != result.Results[1].ID {
						t.Fatalf("concurrency=%d request=%d invalid transaction result", clients, slot)
					}
					receipt := f.transaction(request, true, 200)
					if !receipt.Committed || !receipt.Replayed || digest(receipt.Results) != digest(result.Results) || digest(receipt.LinkResults) != digest(result.LinkResults) {
						t.Fatalf("concurrency=%d request=%d receipt mismatch", clients, slot)
					}
					committed++
				}
				success = append(success, durations[slot])
			case http.StatusTooManyRequests:
				if w.Header().Get("Retry-After") != "1" || mutationDecode[c.Error](t, w).Code != "data_busy" {
					t.Fatalf("concurrency=%d request=%d invalid throttle response", clients, slot)
				}
				if isWrite {
					receipt := f.transaction(request, true, 200)
					if receipt.Status != "not_found" || receipt.Committed || receipt.Replayed {
						t.Fatalf("concurrency=%d request=%d throttled transaction has a receipt", clients, slot)
					}
					writeBusy++
				} else {
					queryBusy++
				}
			default:
				t.Fatalf("concurrency=%d request=%d HTTP %d", clients, slot, w.Code)
			}
		}
		want := [5]int{before[0] + committed, before[1] + committed, before[2] + 3*committed, before[3] + committed, before[4] + committed}
		if after := transactionLinkCounts(t, f, link.Definition.ID); after != want {
			t.Fatalf("concurrency=%d rows, outbox, receipts and edges=%v want %v", clients, after, want)
		}
		if committed == 0 || len(success) == committed || committed+writeBusy != clients*(perClient/4) {
			t.Fatalf("concurrency=%d incomplete mixed workload", clients)
		}
		slices.Sort(success)
		percentile := func(p int) time.Duration { return success[(len(success)*p+99)/100-1] }
		t.Logf("concurrency=%d successful=%d throttled=%d p95=%s p99=%s writes=%d writethrottled=%d queries=%d querythrottled=%d p50=%s",
			clients, len(success), writeBusy+queryBusy, percentile(95), percentile(99), committed, writeBusy, len(success)-committed, queryBusy, percentile(50))
	}
}
