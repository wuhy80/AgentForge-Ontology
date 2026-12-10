package integration_test

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func verifyCalendarScheduleHTTP(t *testing.T, db *sql.DB, submitter, admin, foreign *executionHTTP, tenant, execURL, metaURL string, fn c.Definition) {
	t.Helper()
	owner, observer, other := *submitter, *admin, *foreign
	owner.t, observer.t, other.t = t, t, t
	path := execURL + "/execution/schedules"
	t.Cleanup(func() {
		if _, err := db.Exec("DELETE FROM af_execution_schedules WHERE tenant_id=?", tenant); err != nil {
			t.Error(err)
		}
	})
	var caps struct{ ScheduleModes []string }
	owner.request("GET", execURL+"/execution/capabilities", nil, nil, 200, &caps)
	if !slices.Equal(caps.ScheduleModes, []string{"interval", "daily", "weekly", "cron"}) {
		t.Fatal("calendar capability missing")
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
	owner.request("POST", path, req, headers, 201, &rule)
	owner.request("POST", path, req, headers, 200, &replay)
	if rule.NextAt != target.Unix() || replay.ID != rule.ID || rule.Calendar == nil || rule.Calendar.Weekday == nil || *rule.Calendar.Weekday != weekday {
		t.Fatal("invalid weekly schedule or replay")
	}
	req.Calendar.Weekday = nil
	owner.request("POST", path, req, headers, 409, nil)
	var denied c.ScheduleSummary
	owner.request("POST", path, req, map[string]string{"Idempotency-Key": c.NewID()}, 201, &denied)
	var interval c.ScheduleSummary
	seconds := int64(120)
	req.ScheduleTiming = c.ScheduleTiming{EverySeconds: &seconds}
	owner.request("POST", path, req, nil, 201, &interval)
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
			if !slices.Contains([]string{"id", "definitionId", "nextAt", "expiresAt", "everySeconds", "calendar", "cron"}, field) {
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
		if _, err := db.Exec("UPDATE af_execution_schedules SET next_at=UNIX_TIMESTAMP()-60 WHERE tenant_id=? AND id=?", tenant, id); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{rule.ID, cronRule.ID} {
		due(id)
		var jobID string
		for deadline := time.Now().Add(15 * time.Second); jobID == "" && time.Now().Before(deadline); {
			err := db.QueryRow("SELECT id FROM af_execution_invocations WHERE tenant_id=? AND request_key LIKE ?", tenant, "schedule:"+id+":%").Scan(&jobID)
			if err == sql.ErrNoRows {
				time.Sleep(100 * time.Millisecond)
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		if jobID == "" {
			t.Fatal("calendar rule did not enqueue a task")
		}
		done := waitForJobHTTP(t, &observer, execURL+"/execution/invocations/"+jobID)
		if done.Attempt != 1 || done.Status != "succeeded" || string(done.Output[fn.Function.Output[0].ID]) != `"4"` {
			t.Fatal("unexpected scheduled task output")
		}
	}
	owner.request("POST", metaURL+"/metadata/auth/logout", nil, nil, 204, nil)
	due(denied.ID)
	for deadline := time.Now().Add(15 * time.Second); ; {
		var next int64
		if err := db.QueryRow("SELECT next_at FROM af_execution_schedules WHERE tenant_id=? AND id=?", tenant, denied.ID).Scan(&next); err != nil {
			t.Fatal(err)
		}
		if next >= target.Unix() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("worker did not process revoked calendar slot")
		}
		time.Sleep(100 * time.Millisecond)
	}
	var count int
	for _, id := range []string{rule.ID, cronRule.ID} {
		if err := db.QueryRow("SELECT COUNT(*) FROM af_execution_invocations WHERE tenant_id=? AND request_key LIKE ?", tenant, "schedule:"+id+":%").Scan(&count); err != nil || count != 1 {
			t.Fatal("calendar slot was not admitted exactly once")
		}
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM af_execution_invocations WHERE tenant_id=? AND request_key LIKE ?", tenant, "schedule:"+denied.ID+":%").Scan(&count); err != nil || count != 0 {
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
