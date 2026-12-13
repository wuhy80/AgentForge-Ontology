package contracts

import (
	"fmt"
	"regexp"
	"time"
)

// Temporal facts use business-valid time, not a historical snapshot of data or permissions.
type LinkValidityRequest struct {
	ValidFrom string `json:"validFrom"`
	ValidTo   string `json:"validTo,omitempty"`
}

var temporalTimestamp = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d{1,6})?(Z|[+-](0\d|1\d|2[0-3]):[0-5]\d)$`)

func NormalizeTemporalTime(value string) (string, error) {
	if !temporalTimestamp.MatchString(value) {
		return "", fmt.Errorf("时间须为带时区的 RFC3339 文本，最多六位小数")
	}
	t, err := time.Parse(time.RFC3339Nano, value)
	if err != nil || t.UTC().Year() < 1000 || t.UTC().Year() > 9999 {
		return "", fmt.Errorf("时间不合法或超出支持范围")
	}
	return t.UTC().Format("2006-01-02T15:04:05.000000Z"), nil
}

func NormalizeLinkValidity(temporal bool, from, to string) (string, string, error) {
	if !temporal {
		if from != "" || to != "" {
			return "", "", fmt.Errorf("普通关系不接受有效时间")
		}
		return "", "", nil
	}
	start, err := NormalizeTemporalTime(from)
	if err != nil {
		return "", "", err
	}
	end := ""
	if to != "" {
		end, err = NormalizeTemporalTime(to)
		if err != nil {
			return "", "", err
		}
		if start >= end {
			return "", "", fmt.Errorf("生效时间须早于失效时间")
		}
	}
	return start, end, nil
}
