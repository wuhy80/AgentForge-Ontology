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
}

type ScheduleRequest struct {
	DefinitionID string                     `json:"definitionId"`
	Input        map[string]json.RawMessage `json:"input"`
	ScheduleTiming
}

type ScheduleSummary struct {
	ID           string `json:"id"`
	DefinitionID string `json:"definitionId,omitempty"`
	Invalid      bool   `json:"invalid,omitempty"`
	ScheduleTiming
	NextAt    int64 `json:"nextAt"`
	ExpiresAt int64 `json:"expiresAt"`
}
