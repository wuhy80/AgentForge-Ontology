package execution

import (
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestCalendarNextOccurrence(t *testing.T) {
	sunday := 7
	for _, tc := range []struct {
		zone, at, after, want string
		weekday               *int
	}{
		{"Asia/Shanghai", "08:00", "2026-12-31T23:59:59Z", "2027-01-01T00:00:00Z", nil},
		{"UTC", "08:00", "2026-12-06T08:00:00Z", "2026-12-13T08:00:00Z", &sunday},
		{"America/New_York", "02:30", "2026-03-08T00:00:00Z", "2026-03-09T06:30:00Z", nil},
		{"America/New_York", "02:30", "2026-03-08T00:00:00Z", "2026-03-15T06:30:00Z", &sunday},
		{"America/New_York", "01:30", "2026-11-01T04:00:00Z", "2026-11-01T05:30:00Z", nil},
		{"America/New_York", "01:30", "2026-11-01T05:30:00Z", "2026-11-02T06:30:00Z", nil},
		{"America/New_York", "09:30", "2040-12-31T13:00:00Z", "2040-12-31T14:30:00Z", nil},
		{"Australia/Lord_Howe", "01:45", "2026-04-04T14:45:00Z", "2026-04-05T15:15:00Z", nil},
		{"Pacific/Apia", "09:00", "2011-12-29T19:00:00Z", "2011-12-30T19:00:00Z", nil},
	} {
		now, err := time.Parse(time.RFC3339, tc.after)
		if err != nil {
			t.Fatal(err)
		}
		timing := c.ScheduleTiming{Calendar: &c.CalendarSchedule{TimeZone: tc.zone, At: tc.at, Weekday: tc.weekday}}
		next, err := nextScheduleTime(timing, now.Unix(), now.Unix())
		if got := time.Unix(next, 0).UTC().Format(time.RFC3339); err != nil || got != tc.want {
			t.Errorf("%s %s after %s: got %s, %v; want %s", tc.zone, tc.at, tc.after, got, err, tc.want)
		}
	}
}

func TestRejectInvalidScheduleTiming(t *testing.T) {
	interval, zero, weekday := int64(60), int64(0), 8
	for _, timing := range []c.ScheduleTiming{
		{}, {EverySeconds: &zero}, {Calendar: &c.CalendarSchedule{TimeZone: "UTC", At: "12:30"}, EverySeconds: &interval},
		{Calendar: &c.CalendarSchedule{TimeZone: "Local", At: "12:30"}},
		{Calendar: &c.CalendarSchedule{TimeZone: "Area/Unknown", At: "12:30"}},
		{Calendar: &c.CalendarSchedule{TimeZone: "UTC", At: "1:33"}},
		{Calendar: &c.CalendarSchedule{TimeZone: "UTC", At: "24:00"}},
		{Calendar: &c.CalendarSchedule{TimeZone: "UTC", At: "00:00", Weekday: &weekday}},
	} {
		if _, err := nextScheduleTime(timing, 0, 0); err == nil {
			t.Fatalf("accepted %+v", timing)
		}
	}
}
