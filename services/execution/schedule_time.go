package execution

import (
	"regexp"
	"strings"
	"time"
	_ "time/tzdata" // Supply IANA zones on hosts without a zoneinfo installation.

	"github.com/robfig/cron/v3"
	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

// anchor is the previous due time for intervals. Missed occurrences are
// coalesced into one tick; the next occurrence must be strictly after now.
func nextScheduleTime(timing c.ScheduleTiming, anchor, now int64) (int64, error) {
	if timing.Cron != nil {
		if timing.Calendar != nil || timing.EverySeconds != nil {
			return 0, problem(422, "invalid_schedule", "每条规则只能选择一种计时方式")
		}
		return nextCronTime(*timing.Cron, now)
	}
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
	loc, err := scheduleLocation(rule.TimeZone)
	if err != nil {
		return 0, err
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

func scheduleLocation(name string) (*time.Location, error) {
	if name == "" || name == "Local" || len(name) > 128 {
		return nil, problem(422, "invalid_schedule", "请选择 IANA 时区")
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil, problem(422, "invalid_schedule", "时区名称无效")
	}
	return loc, nil
}

const cronRange = `(?:\*|[0-9]+(?:-[0-9]+)?)(?:/[0-9]+)?`

var cronField = regexp.MustCompile("^" + cronRange + "(?:," + cronRange + ")*$")
var cronParser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)

func nextCronTime(rule c.CronSchedule, now int64) (int64, error) {
	if len(rule.Expression) > 256 {
		return 0, problem(422, "invalid_schedule", "CRON 表达式最多 256 字节")
	}
	fields := strings.Fields(rule.Expression)
	if len(fields) != 5 {
		return 0, problem(422, "invalid_schedule", "CRON 需要按顺序填写分、时、日、月、星期")
	}
	for _, field := range fields {
		if !cronField.MatchString(field) {
			return 0, problem(422, "invalid_schedule", "CRON 字段支持数字、通配符、列表、范围和步长")
		}
	}
	spec, err := cronParser.Parse(strings.Join(fields, " "))
	if err != nil {
		return 0, problem(422, "invalid_schedule", "CRON 字段取值、范围或步长无效")
	}
	loc, err := scheduleLocation(rule.TimeZone)
	if err != nil {
		return 0, err
	}
	local := time.Unix(now, 0).In(loc)
	// Generate civil times in UTC, then apply the same gap and overlap
	// semantics as daily/weekly schedules, independent of the host zone.
	wall := time.Date(local.Year(), local.Month(), local.Day(), local.Hour(), local.Minute(), local.Second(), 0, time.UTC)
	// February 29 can be eight years away across a non-leap century.
	limit := wall.AddDate(9, 0, 0)
	for wall.Before(limit) {
		next := spec.Next(wall)
		if next.IsZero() {
			// The parser searches at most five calendar years per call.
			wall = wall.AddDate(5, 0, 0)
			continue
		}
		if instant, ok := firstWallTime(next, loc); ok && instant.Unix() > now {
			return instant.Unix(), nil
		}
		wall = next
	}
	return 0, problem(422, "invalid_schedule", "CRON 规则没有可用的触发日期")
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
