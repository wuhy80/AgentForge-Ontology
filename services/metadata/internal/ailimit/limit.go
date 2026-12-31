// Package ailimit bounds concurrent and repeated requests per AI scenario.
package ailimit

import (
	"sync"
	"time"
)

type Result int

const (
	Allowed Result = iota
	Busy
	Limited
)

type allowance struct {
	started time.Time
	count   int
	busy    bool
}

// Limiter is scoped to a single AI scenario. Its zero value is ready for use.
type Limiter struct {
	active  int
	mu      sync.Mutex
	callers map[string]allowance
}

// Acquire reserves a slot until release is called. It never queues requests.
func (s *Limiter) Acquire(caller string) (func(), Result) {
	now := time.Now()
	s.mu.Lock()
	if s.callers == nil {
		s.callers = make(map[string]allowance)
	}
	for key, value := range s.callers {
		if !value.busy && now.Sub(value.started) > time.Minute {
			delete(s.callers, key)
		}
	}
	value := s.callers[caller]
	if value.busy || value.count >= 8 || len(s.callers) >= 4096 {
		s.mu.Unlock()
		return nil, Limited
	}
	if s.active >= 4 {
		s.mu.Unlock()
		return nil, Busy
	}
	s.active++
	if value.started.IsZero() {
		value.started = now
	}
	value.count++
	value.busy = true
	s.callers[caller] = value
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		s.active--
		value := s.callers[caller]
		value.busy = false
		s.callers[caller] = value
		s.mu.Unlock()
	}, Allowed
}
