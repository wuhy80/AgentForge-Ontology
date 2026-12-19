package integration_test

import (
	"bytes"
	"encoding/json"
	"io"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

const multiTenantOfferDuration = 5 * time.Minute

func prepareLoadTenant(admin *executionHTTP, metaURL string) c.Definition {
	var category, group c.Organization
	admin.request("POST", metaURL+"/metadata/categories", map[string]string{"name": "多租户队列验收"}, nil, 201, &category)
	admin.request("POST", metaURL+"/metadata/groups", map[string]string{"name": "计算", "categoryId": category.ID}, nil, 201, &group)
	fn := publishExecutionDefinition(admin, metaURL, category.ID, group.ID, executionLengthFunction())
	var session c.Session
	admin.request("GET", metaURL+"/metadata/auth/session", nil, nil, 200, &session)
	var policy c.PolicyRecord
	path := metaURL + "/metadata/admin/policy"
	admin.request("GET", path, nil, nil, 200, &policy)
	policy.Current.Rules = append(policy.Current.Rules, c.PermissionRule{ID: c.NewID(), RoleID: session.User.RoleIDs[0], Effect: "allow",
		Operation: "function.invoke", ResourceID: fn.Definition.ID})
	headers := admin.request("PUT", path, policy.Current, map[string]string{"If-Match": `"` + policy.ETag + `"`}, 200, nil)
	admin.request("POST", path+"/publish", nil, map[string]string{"If-Match": headers.Get("ETag")}, 200, nil)
	return fn.Definition
}

type loadSubmission struct {
	id   string
	size int
}

type tenantQueueLoad struct {
	client   *executionHTTP
	fn       c.Definition
	accepted []loadSubmission
	postMS   []int64
	limited  int
}

func (load *tenantQueueLoad) submit(t *testing.T, path, key string, size int) (string, time.Duration) {
	t.Helper()
	request := c.InvocationRequest{DefinitionID: load.fn.ID, Async: true, Input: map[string]json.RawMessage{load.fn.Function.Input[0].ID: raw(strings.Repeat("甲", size))}}
	var result struct {
		c.Invocation
		Code string
	}
	start := time.Now()
	_, status := load.client.requestStatus("POST", path, request, map[string]string{"Idempotency-Key": key}, &result, 202, 429)
	latency := time.Since(start)
	if status == 429 {
		if result.Code != "job_queue_full" {
			t.Fatalf("unexpected rejection: %s", result.Code)
		}
		return "", latency
	}
	if result.ID == "" || result.Status != "queued" || result.FirstClaimedAt != "" || result.DefinitionID != load.fn.ID {
		t.Fatal("incorrect queued task")
	}
	load.accepted = append(load.accepted, loadSubmission{result.ID, size})
	return result.ID, latency
}

func verifyMultiTenantWorkerQueue(t *testing.T, path string, hot, light *executionHTTP, hotFn, lightFn c.Definition, start func(io.Writer) func()) {
	loads := []tenantQueueLoad{{client: hot, fn: hotFn}, {client: light, fn: lightFn}}
	// Fill one tenant before workers start. The same request key used in the
	// second tenant must represent a distinct invocation even at saturation.
	key := c.NewID()
	first, _ := loads[0].submit(t, path, key, 1)
	for size := 2; size <= 32; size++ {
		loads[0].submit(t, path, c.NewID(), size)
	}
	if id, _ := loads[0].submit(t, path, c.NewID(), 33); id != "" || len(loads[0].accepted) != 32 {
		t.Fatal("expected only the first 32 tasks to enter the hot tenant queue")
	}
	second, _ := loads[1].submit(t, path, key, 140)
	if first == "" || second == "" || first == second {
		t.Fatal("full tenant queue or shared request key affected another tenant")
	}
	light.request("GET", path+"/"+first, nil, nil, 404, nil)
	hot.request("DELETE", path+"/"+second, nil, nil, 404, nil)
	seeded := []int{len(loads[0].accepted), len(loads[1].accepted)}
	var logs [2]bytes.Buffer
	stopFirst, stopSecond := start(&logs[0]), start(&logs[1])
	started := time.Now()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for seq := 1; ; seq++ {
		<-ticker.C
		if time.Since(started) >= multiTenantOfferDuration {
			break
		}
		target := 0
		if seq%10 == 0 {
			target = 1
		}
		load := &loads[target]
		id, elapsed := load.submit(t, path, c.NewID(), 1+100*target+seq%97)
		load.postMS = append(load.postMS, elapsed.Milliseconds())
		if id == "" {
			load.limited++
		}
	}
	ended := time.Now()
	seen := map[string]bool{}
	lastFinish := started
	for index, load := range loads {
		var waits []int64
		var during int
		for i, item := range load.accepted {
			job := waitForJobHTTP(t, load.client, path+"/"+item.id)
			if seen[item.id] || job.ID != item.id || job.DefinitionID != load.fn.ID || job.Status != "succeeded" || job.Attempt != 1 || len(job.Output) != 1 ||
				string(job.Output[load.fn.Function.Output[0].ID]) != strconv.Quote(strconv.Itoa(item.size)) {
				t.Fatalf("duplicate, failed or incorrect result for tenant %d submission %d", index, i)
			}
			seen[item.id] = true
			created, err1 := time.Parse(time.RFC3339Nano, job.CreatedAt)
			claimed, err2 := time.Parse(time.RFC3339Nano, job.FirstClaimedAt)
			finished, err3 := time.Parse(time.RFC3339Nano, job.FinishedAt)
			if err1 != nil || err2 != nil || err3 != nil || claimed.Before(created) || finished.Before(claimed) {
				t.Fatal("invalid task timeline")
			}
			if finished.After(lastFinish) {
				lastFinish = finished
			}
			if i >= seeded[index] {
				waits = append(waits, claimed.Sub(created).Milliseconds())
				if !finished.After(ended) {
					during++
				}
			}
		}
		if during == 0 || len(waits)+load.limited != len(load.postMS) {
			t.Fatalf("no progress or incomplete admission accounting for tenant %d", index)
		}
		slices.Sort(waits)
		slices.Sort(load.postMS)
		pct := func(samples []int64, p int) int64 { return samples[(p*len(samples)+99)/100-1] }
		t.Logf("tenant=%d seeded=%d offered=%d accepted=%d limited=%d completed_during=%d post_P95_ms=%d post_P99_ms=%d queue_P95_ms=%d queue_P99_ms=%d",
			index, seeded[index], len(load.postMS), len(waits), load.limited, during, pct(load.postMS, 95), pct(load.postMS, 99), pct(waits, 95), pct(waits, 99))
	}
	stopFirst()
	stopSecond()
	_, claims := workerQueueSamples(t, logs[:], len(seen))
	t.Logf("offer_s=%.2f worker_claims=%v total_completed=%d drain_after_s=%.2f", ended.Sub(started).Seconds(), claims, len(seen), max(0, lastFinish.Sub(ended).Seconds()))
	hot.request("GET", path+"/"+second, nil, nil, 404, nil)
	light.request("GET", path+"/"+first, nil, nil, 404, nil)
}
