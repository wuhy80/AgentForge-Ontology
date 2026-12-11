package contracts

import "encoding/json"

// CalendarSchedule uses local wall time (HH:MM) and an IANA time zone.
// An omitted weekday means daily. Weekly rules use ISO weekdays 1..7.
type CalendarSchedule struct {
	TimeZone string `json:"timeZone"`
	At       string `json:"at"`
	Weekday  *int   `json:"weekday,omitempty"`
}

type ScheduleTiming struct {
	EverySeconds *int64            `json:"everySeconds,omitempty"`
	Calendar     *CalendarSchedule `json:"calendar,omitempty"`
	Cron         *CronSchedule     `json:"cron,omitempty"`
}

// CronSchedule uses minute, hour, day of month, month and weekday in local time.
type CronSchedule struct {
	Expression string `json:"expression"`
	TimeZone   string `json:"timeZone"`
}

type ScheduleRequest struct {
	DelegationDays int                        `json:"delegationDays,omitempty"`
	DefinitionID   string                     `json:"definitionId"`
	Input          map[string]json.RawMessage `json:"input"`
	BacklogPolicy  string                     `json:"backlogPolicy,omitempty"`
	ScheduleTiming
}

type ScheduleSummary struct {
	DelegationDays int    `json:"delegationDays,omitempty"`
	ID             string `json:"id"`
	DefinitionID   string `json:"definitionId,omitempty"`
	Invalid        bool   `json:"invalid,omitempty"`
	BacklogPolicy  string `json:"backlogPolicy,omitempty"`
	ScheduleTiming
	NextAt      int64            `json:"nextAt"`
	ExpiresAt   int64            `json:"expiresAt"`
	LastTrigger *ScheduleTrigger `json:"lastTrigger,omitempty"`
}

type ScheduleTrigger struct {
	DueAt   int64  `json:"dueAt"`
	Outcome string `json:"outcome"`
	JobID   string `json:"jobId,omitempty"`
	RetryAt int64  `json:"retryAt,omitempty"`
}
