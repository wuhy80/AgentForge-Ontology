package integration_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

// A late wake dispatches only the latest due arrival. The original index
// drives the workload mix, even if earlier slots were skipped.
type dataArrivalSchedule struct {
	duration, interval time.Duration
	index              int
	maxLate            time.Duration
	skipped            []int
}

func (s *dataArrivalSchedule) next() time.Duration {
	return min(time.Duration(s.index)*s.interval, s.duration)
}

func (s *dataArrivalSchedule) due(at time.Duration) (int, time.Duration, bool) {
	if at < s.next() || s.next() == s.duration {
		return 0, 0, false
	}
	at = min(at, s.duration)
	s.maxLate = max(s.maxLate, at-s.next())
	for s.next() < s.duration && (at == s.duration || at-s.next() >= s.interval) {
		s.skipped = append(s.skipped, s.index)
		s.index++
	}
	if at == s.duration {
		return 0, 0, false
	}
	i, scheduled := s.index, s.next()
	s.index++
	return i, scheduled, true
}

type dataSampleSpan struct {
	start, end time.Duration
}

type dataSampleRun struct {
	spans   []dataSampleSpan
	maxLate time.Duration
	err     error
}

// Only one read may be in flight. Never accumulate a backlog of stale
// samples or run a final snapshot concurrently with the sampler.
func sampleDataProcessWindow(ctx context.Context, origin time.Time, duration, period time.Duration,
	read func() (dataProcessDatabaseMetrics, error),
	publish func(dataSampleSpan, dataProcessDatabaseMetrics)) dataSampleRun {
	var run dataSampleRun
	for next := period; next < duration; {
		select {
		case <-ctx.Done():
			return run
		case <-time.After(time.Until(origin.Add(next))):
		}
		start := time.Since(origin)
		if ctx.Err() != nil || start >= duration {
			break
		}
		run.maxLate = max(run.maxLate, start-next)
		result, err := read()
		if err != nil {
			run.err = err
			return run
		}
		span := dataSampleSpan{start, time.Since(origin)}
		run.spans = append(run.spans, span)
		publish(span, result)
		next = (time.Since(origin)/period + 1) * period
	}
	return run
}

func (s *dataArrivalSchedule) report(t *testing.T, round int, phase string, run dataSampleRun, sent int, period time.Duration, complete bool) {
	t.Helper()
	planned := int((s.duration-1)/s.interval) + 1
	if sent+len(s.skipped) != s.index || complete && s.index != planned {
		t.Fatal("inconsistent arrival schedule")
	}
	var peak time.Duration
	overlap, j := 0, 0
	for _, span := range run.spans {
		peak = max(peak, span.end-span.start)
	}
	// Count scheduled instants strictly within a database read. Coincidence
	// alone does not establish why an arrival was missed.
	for _, id := range s.skipped {
		at := time.Duration(id) * s.interval
		for j < len(run.spans) && run.spans[j].end <= at {
			j++
		}
		if j < len(run.spans) && run.spans[j].start <= at {
			overlap++
		}
	}
	t.Logf("data_process_schedule round=%d phase=%s planned=%d sent=%d missed=%d unobserved=%d max_late_us=%d samples=%d planned_samples=%d max_sample_late_us=%d max_read_us=%d missed_during_read=%d",
		round, phase, planned, sent, len(s.skipped), planned-s.index, s.maxLate.Microseconds(), len(run.spans), (s.duration-1)/period, run.maxLate.Microseconds(), peak.Microseconds(), overlap)
}

func TestDataProcessSchedule(t *testing.T) {
	const step = 250 * time.Millisecond
	t.Run("late and terminal slots", func(t *testing.T) {
		s := dataArrivalSchedule{duration: 9*step + time.Millisecond, interval: step}
		if i, at, ok := s.due(0); !ok || i != 0 || at != 0 {
			t.Fatal("first arrival")
		}
		if _, _, ok := s.due(step - 1); ok {
			t.Fatal("early arrival")
		}
		if i, at, ok := s.due(3 * step); !ok || i != 3 || at != 3*step {
			t.Fatal("late wake must not burst")
		}
		if _, _, ok := s.due(s.duration + time.Second); ok || s.index != 10 || !slices.Equal(s.skipped, []int{1, 2, 4, 5, 6, 7, 8, 9}) {
			t.Fatal("missed slots not reconciled")
		}
		if _, _, ok := s.due(s.duration); ok || s.index != 10 {
			t.Fatal("end counted twice")
		}
	})
	t.Run("slow metrics never gate arrivals", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			origin := time.Now()
			s := dataArrivalSchedule{duration: 4 * time.Second, interval: step}
			done := make(chan dataSampleRun, 1)
			go func() {
				done <- sampleDataProcessWindow(t.Context(), origin, s.duration, time.Second, func() (dataProcessDatabaseMetrics, error) {
					time.Sleep(1500 * time.Millisecond)
					return dataProcessDatabaseMetrics{}, nil
				}, func(dataSampleSpan, dataProcessDatabaseMetrics) {})
			}()
			for i := range 16 {
				time.Sleep(time.Until(origin.Add(s.next())))
				if index, _, ok := s.due(time.Since(origin)); !ok || index != i {
					t.Fatal("arrival blocked")
				}
			}
			result := <-done
			if result.err != nil || len(result.spans) != 2 || result.spans[1].start != 3*time.Second || len(s.skipped) != 0 {
				t.Fatal("missed arrival or queued metric catch-up")
			}
		})
	})
	t.Run("sampling failure", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			fail := errors.New("test failure")
			run := sampleDataProcessWindow(t.Context(), time.Now(), time.Minute, time.Second, func() (dataProcessDatabaseMetrics, error) {
				return dataProcessDatabaseMetrics{}, fail
			}, func(dataSampleSpan, dataProcessDatabaseMetrics) { t.Fatal("invalid sample published") })
			if run.err != fail {
				t.Fatal("sample failure lost")
			}
		})
	})
}
