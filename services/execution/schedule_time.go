package execution

import (
	"time"
	_ "time/tzdata" // Supply IANA zones on hosts without a zoneinfo installation.

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

// anchor is the previous due time for intervals. Missed occurrences are
// coalesced into one tick; the next occurrence must be strictly after now.
func nextScheduleTime(timing c.ScheduleTiming, anchor, now int64) (int64, error) {
	if timing.EverySeconds != nil {
		step := *timing.EverySeconds
		if timing.Calendar != nil || step < 60 || step > 86400 {
			return 0, problem(422, "invalid_schedule", "固定间隔须为 60 至 86400 秒，且不能同时指定日历规则")
		}
		return anchor + ((now-anchor)/step+1)*step, nil
	}
	rule := timing.Calendar
	if rule == nil || rule.Weekday != nil && (*rule.Weekday < 1 || *rule.Weekday > 7) {
		return 0, problem(422, "invalid_schedule", "请提供有效的日历规则，星期一至日分别为 1 至 7")
	}
	at, err := time.Parse("15:04", rule.At)
	if err != nil || at.Format("15:04") != rule.At {
		return 0, problem(422, "invalid_schedule", "日历规则的时间须为 HH:MM")
	}
	if rule.TimeZone == "" || rule.TimeZone == "Local" || len(rule.TimeZone) > 128 {
		return 0, problem(422, "invalid_schedule", "请选择 IANA 时区")
	}
	loc, err := time.LoadLocation(rule.TimeZone)
	if err != nil {
		return 0, problem(422, "invalid_schedule", "时区名称无效")
	}
	year, month, day := time.Unix(now, 0).In(loc).Date()
	wall := time.Date(year, month, day, at.Hour(), at.Minute(), 0, 0, time.UTC)
	// A weekly occurrence can be absent in a forward clock change. Examine
	// the following week as well, advancing civil dates independently of DST.
	for range 15 {
		if rule.Weekday == nil || int(wall.Weekday()+6)%7+1 == *rule.Weekday {
			if instant, ok := firstWallTime(wall, loc); ok && instant.Unix() > now {
				return instant.Unix(), nil
			}
		}
		wall = wall.AddDate(0, 0, 1)
	}
	return 0, problem(422, "invalid_schedule", "无法确定日历规则的下次触发时间")
}

// wall stores local clock fields in UTC. Visit actual zone intervals in
// chronological order: overlaps choose the first instant and gaps have none.
func firstWallTime(wall time.Time, loc *time.Location) (time.Time, bool) {
	limit := wall.Add(24 * time.Hour)
	for probe := wall.Add(-24 * time.Hour); !probe.After(limit); {
		local := probe.In(loc)
		_, offset := local.Zone()
		candidate := wall.Add(-time.Duration(offset) * time.Second)
		_, end := local.ZoneBounds()
		// Go can report an already elapsed year-end bound on the last UTC
		// day of a leap year beyond the zone's explicit transition table.
		if !end.IsZero() && !end.After(probe) {
			end = probe.UTC().Truncate(24 * time.Hour).Add(24 * time.Hour)
		}
		if !candidate.Before(probe) && (end.IsZero() || candidate.Before(end)) {
			return candidate, true
		}
		if end.IsZero() {
			break
		}
		probe = end
	}
	return time.Time{}, false
}
