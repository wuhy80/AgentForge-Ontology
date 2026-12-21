package integration_test

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func verifyDelegatedScheduleHTTP(t *testing.T, db *sql.DB, creator, owner, foreign *executionHTTP, tenant, execURL, metaURL string, fn c.Definition, revoke func()) {
	t.Helper()
	path := execURL + "/execution/schedules"
	interval := int64(86400)
	req := c.ScheduleRequest{DefinitionID: fn.ID, Input: map[string]json.RawMessage{fn.Function.Input[0].ID: raw("委托")},
		ScheduleTiming: c.ScheduleTiming{EverySeconds: &interval}}
	for _, days := range []int{-1, 91} {
		req.DelegationDays = days
		creator.request("POST", path, req, nil, 422, nil)
	}
	req.DelegationDays = 30
	key := map[string]string{"Idempotency-Key": c.NewID()}
	var rule, replay c.ScheduleSummary
	creator.request("POST", path, req, key, 201, &rule)
	owner.request("POST", path, req, key, 200, &replay)
	if !reflect.DeepEqual(replay, rule) || rule.DelegationDays != 30 || rule.ExpiresAt < time.Now().Add(29*24*time.Hour).Unix() {
		t.Fatal("delegation expiry or cross-session replay incorrect")
	}
	var hasFingerprint bool
	if err := db.QueryRow(executionFixtureSQL(db, "SELECT JSON_CONTAINS_PATH(schedule_json,'one','$.sessionFingerprint') FROM af_execution_schedules WHERE tenant_id=? AND id=?"), tenant, rule.ID).Scan(&hasFingerprint); err != nil || hasFingerprint {
		t.Fatal("delegated rule retained a browser credential reference")
	}
	req.DelegationDays = 31
	owner.request("POST", path, req, key, 409, nil)
	req.DelegationDays = 0
	creator.request("POST", path, req, key, 409, nil)
	req.DelegationDays = 31
	creator.request("POST", metaURL+"/metadata/auth/logout", nil, nil, 204, nil)
	trigger := func(id string) {
		t.Helper()
		if _, err := db.Exec(executionFixtureSQL(db, "UPDATE af_execution_schedules SET next_at=UNIX_TIMESTAMP()-2 WHERE tenant_id=? AND id=?"), tenant, id); err != nil {
			t.Fatal(err)
		}
	}
	await := func(id, outcome string) string {
		t.Helper()
		for end := time.Now().Add(35 * time.Second); time.Now().Before(end); {
			var list struct{ Data []c.ScheduleSummary }
			owner.request("GET", path, nil, nil, 200, &list)
			for _, r := range list.Data {
				if r.ID == id && r.LastTrigger != nil && r.LastTrigger.Outcome == outcome {
					return r.LastTrigger.JobID
				}
			}
			time.Sleep(300 * time.Millisecond)
		}
		t.Fatalf("delegated trigger never reported %s", outcome)
		return ""
	}
	foreign.request("DELETE", path+"/"+rule.ID, nil, nil, 204, nil)
	trigger(rule.ID)
	jobPath := execURL + "/execution/invocations/" + await(rule.ID, "queued")
	result := waitForJobHTTP(t, owner, jobPath)
	if result.Status != "succeeded" || string(result.Output[fn.Function.Output[0].ID]) != `"2"` {
		t.Fatal("delegated pure computation failed after creator logout")
	}
	foreign.request("GET", jobPath, nil, nil, 404, nil)
	// A second active rule still exists when the user's invoke grant is withdrawn.
	var denied c.ScheduleSummary
	owner.request("POST", path, req, nil, 201, &denied)
	owner.request("DELETE", path+"/"+rule.ID, nil, nil, 204, nil)
	owner.request("GET", jobPath, nil, nil, 403, nil)
	revoke()
	trigger(denied.ID)
	if await(denied.ID, "rejected") != "" {
		t.Fatal("revoked permission queued a delegated job")
	}
	owner.request("DELETE", path+"/"+denied.ID, nil, nil, 204, nil)
}

func verifyCalendarScheduleHTTP(t *testing.T, db *sql.DB, submitter, admin, foreign *executionHTTP, tenant, execURL, metaURL string, fn c.Definition, setIdentityUnavailable func(bool)) {
	t.Helper()
	owner, observer, other := *submitter, *admin, *foreign
	owner.t, observer.t, other.t = t, t, t
	path := execURL + "/execution/schedules"
	t.Cleanup(func() {
		if _, err := db.Exec(executionFixtureSQL(db, "DELETE FROM af_execution_schedules WHERE tenant_id=?"), tenant); err != nil {
			t.Error(err)
		}
	})
	var caps struct{ ScheduleModes, ScheduleBacklogPolicies []string }
	owner.request("GET", execURL+"/execution/capabilities", nil, nil, 200, &caps)
	if !slices.Equal(caps.ScheduleModes, []string{"interval", "daily", "weekly", "cron"}) ||
		!slices.Equal(caps.ScheduleBacklogPolicies, []string{"coalesce", "skip_missed", "catch_up"}) {
		t.Fatal("schedule capabilities missing")
	}
	target := time.Now().UTC().Add(5 * time.Minute).Truncate(time.Minute)
	weekday := (int(target.Weekday())+6)%7 + 1
	req := c.ScheduleRequest{DefinitionID: fn.ID, Input: map[string]json.RawMessage{fn.Function.Input[0].ID: raw("日历测试")},
		ScheduleTiming: c.ScheduleTiming{Calendar: &c.CalendarSchedule{TimeZone: "UTC", At: target.Format("15:04"), Weekday: &weekday}}}
	headers := map[string]string{"Idempotency-Key": c.NewID()}
	var rule, replay c.ScheduleSummary
	later := (weekday+1)%7 + 1 // Two days later, beyond this browser session.
	req.Calendar.Weekday = &later
	owner.request("POST", path, req, headers, 422, nil)
	req.Calendar.Weekday = &weekday
	req.BacklogPolicy = "skip_missed"
	owner.request("POST", path, req, headers, 201, &rule)
	owner.request("POST", path, req, headers, 200, &replay)
	if rule.NextAt != target.Unix() || replay.ID != rule.ID || rule.BacklogPolicy != "skip_missed" || rule.Calendar == nil || rule.Calendar.Weekday == nil || *rule.Calendar.Weekday != weekday {
		t.Fatal("invalid weekly schedule or replay")
	}
	req.Calendar.Weekday = nil
	owner.request("POST", path, req, headers, 409, nil)
	var denied c.ScheduleSummary
	req.BacklogPolicy = "catch_up"
	owner.request("POST", path, req, map[string]string{"Idempotency-Key": c.NewID()}, 201, &denied)
	var interval c.ScheduleSummary
	seconds := int64(120)
	req.ScheduleTiming = c.ScheduleTiming{EverySeconds: &seconds}
	owner.request("POST", path, req, nil, 201, &interval)
	if interval.BacklogPolicy != "catch_up" {
		t.Fatal("interval lost its backlog policy")
	}
	req.BacklogPolicy = ""
	expression := fmt.Sprintf("%d %d %d %d *", target.Minute(), target.Hour(), target.Day(), target.Month())
	req.Cron = &c.CronSchedule{Expression: expression, TimeZone: "UTC"}
	owner.request("POST", path, req, nil, 422, nil) // Conflicts with the interval.
	req.EverySeconds = nil
	cronKey := map[string]string{"Idempotency-Key": c.NewID()}
	var cronRule, cronReplay c.ScheduleSummary
	owner.request("POST", path, req, cronKey, 201, &cronRule)
	owner.request("POST", path, req, cronKey, 200, &cronReplay)
	if cronRule.NextAt != target.Unix() || !reflect.DeepEqual(cronRule, cronReplay) || !reflect.DeepEqual(cronRule.Cron, req.Cron) {
		t.Fatal("CRON schedule lost its expression, occurrence or request identity")
	}
	req.Cron.Expression = "0 23 31 2 *"
	owner.request("POST", path, req, nil, 422, nil)
	other.request("DELETE", path+"/"+rule.ID, nil, nil, 204, nil)
	var list struct{ Data []c.ScheduleSummary }
	other.request("GET", path, nil, nil, 200, &list)
	if len(list.Data) != 0 {
		t.Fatal("foreign schedule disclosure")
	}
	var safeList json.RawMessage
	observer.request("GET", path, nil, nil, 200, &safeList)
	var rawList struct{ Data []map[string]json.RawMessage }
	if json.Unmarshal(safeList, &list) != nil || json.Unmarshal(safeList, &rawList) != nil || len(list.Data) != 4 {
		t.Fatal("invalid schedule list")
	}
	want := map[string]c.ScheduleSummary{rule.ID: rule, denied.ID: denied, interval.ID: interval, cronRule.ID: cronRule}
	for i, item := range list.Data {
		if !reflect.DeepEqual(item, want[item.ID]) {
			t.Fatal("unexpected schedule summary")
		}
		delete(want, item.ID)
		for field := range rawList.Data[i] {
			if !slices.Contains([]string{"id", "definitionId", "nextAt", "expiresAt", "everySeconds", "calendar", "cron", "backlogPolicy"}, field) {
				t.Fatalf("unexpected schedule list field %q", field)
			}
		}
	}
	if len(want) != 0 {
		t.Fatal("missing schedule in list")
	}
	// Move only the isolated test rule's clock. Real scheduler replicas,
	// original session checks, queue admission and Python execution stay active.
	due := func(id string) {
		if _, err := db.Exec(executionFixtureSQL(db, "UPDATE af_execution_schedules SET next_at=UNIX_TIMESTAMP()-60 WHERE tenant_id=? AND id=?"), tenant, id); err != nil {
			t.Fatal(err)
		}
	}
	waitTrigger := func(id, outcome string) c.ScheduleSummary {
		t.Helper()
		for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); {
			var current struct{ Data []c.ScheduleSummary }
			observer.request("GET", path, nil, nil, 200, &current)
			for _, item := range current.Data {
				if item.ID == id && item.LastTrigger != nil && item.LastTrigger.Outcome == outcome {
					return item
				}
			}
			time.Sleep(200 * time.Millisecond)
		}
		t.Fatalf("schedule never reported %s", outcome)
		return c.ScheduleSummary{}
	}
	defer setIdentityUnavailable(false)
	for _, id := range []string{rule.ID, cronRule.ID} {
		var missed int64
		if id == cronRule.ID {
			setIdentityUnavailable(true)
		}
		due(id)
		if id == cronRule.ID {
			pending := waitTrigger(id, "retrying")
			missed = pending.NextAt
			if pending.LastTrigger.DueAt != missed || pending.LastTrigger.RetryAt <= time.Now().Unix() || pending.LastTrigger.JobID != "" {
				t.Fatal("temporary identity outage consumed the slot")
			}
			setIdentityUnavailable(false)
		}
		queued := waitTrigger(id, "queued").LastTrigger
		if queued.JobID == "" || queued.RetryAt != 0 || missed != 0 && queued.DueAt != missed {
			t.Fatal("successful trigger did not preserve its scheduled occurrence")
		}
		done := waitForJobHTTP(t, &observer, execURL+"/execution/invocations/"+queued.JobID)
		other.request("GET", execURL+"/execution/invocations/"+queued.JobID, nil, nil, 404, nil)
		if done.Attempt != 1 || done.Status != "succeeded" || string(done.Output[fn.Function.Output[0].ID]) != `"4"` {
			t.Fatal("unexpected scheduled task output")
		}
	}
	first := time.Now().Unix() - seconds - 3
	if _, err := db.Exec(executionFixtureSQL(db, "UPDATE af_execution_schedules SET next_at=? WHERE tenant_id=? AND id=?"), first, tenant, interval.ID); err != nil {
		t.Fatal(err)
	}
	for _, slot := range []int64{first, first + seconds} {
		key := fmt.Sprintf("schedule:%s:%d", interval.ID, slot)
		var jobID string
		for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); {
			err := db.QueryRow(executionFixtureSQL(db, "SELECT id FROM af_execution_invocations WHERE tenant_id=? AND request_key=?"), tenant, key).Scan(&jobID)
			if err == nil {
				break
			}
			if !errors.Is(err, sql.ErrNoRows) {
				t.Fatal(err)
			}
			time.Sleep(200 * time.Millisecond)
		}
		if jobID == "" {
			t.Fatal("missed interval did not get a task")
		}
		done := waitForJobHTTP(t, &observer, execURL+"/execution/invocations/"+jobID)
		if done.Status != "succeeded" || done.Attempt != 1 || string(done.Output[fn.Function.Output[0].ID]) != `"4"` {
			t.Fatal("unexpected catch-up output")
		}
	}
	if latest := waitTrigger(interval.ID, "queued"); latest.LastTrigger.DueAt != first+seconds || latest.NextAt != first+2*seconds {
		t.Fatal("catch-up did not retain the original interval")
	}
	owner.request("POST", metaURL+"/metadata/auth/logout", nil, nil, 204, nil)
	if _, err := db.Exec(executionFixtureSQL(db, "UPDATE af_execution_schedules SET next_at=? WHERE tenant_id=? AND id=?"), target.AddDate(0, 0, -2).Unix(), tenant, denied.ID); err != nil {
		t.Fatal(err)
	}
	rejected := waitTrigger(denied.ID, "rejected")
	if rejected.NextAt < target.Unix() || rejected.LastTrigger.RetryAt != 0 || rejected.LastTrigger.JobID != "" {
		t.Fatal("revoked session did not produce a final skip")
	}
	var count int
	for _, id := range []string{rule.ID, cronRule.ID} {
		if err := db.QueryRow(executionFixtureSQL(db, "SELECT COUNT(*) FROM af_execution_invocations WHERE tenant_id=? AND request_key LIKE ?"), tenant, "schedule:"+id+":%").Scan(&count); err != nil || count != 1 {
			t.Fatal("calendar slot was not admitted exactly once")
		}
	}
	if err := db.QueryRow(executionFixtureSQL(db, "SELECT COUNT(*) FROM af_execution_invocations WHERE tenant_id=? AND request_key LIKE ?"), tenant, "schedule:"+denied.ID+":%").Scan(&count); err != nil || count != 0 {
		t.Fatal("revoked calendar rule created a job")
	}
	for _, id := range []string{rule.ID, denied.ID, interval.ID, cronRule.ID} {
		observer.request("DELETE", path+"/"+id, nil, nil, 204, nil)
	}
	observer.request("GET", path, nil, nil, 200, &list)
	if len(list.Data) != 0 {
		t.Fatal("stopped schedules remained visible")
	}
}
