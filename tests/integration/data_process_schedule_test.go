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
	probe              *dataScheduleProbeRun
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

const (
	dataProbePeriod    = 50 * time.Millisecond
	dataProbeThreshold = 100 * time.Millisecond
	dataProbeLogLimit  = 32
)

type dataScheduleProbeRun struct {
	wakes, skipped int
	maxLate        time.Duration
	delays         []dataSampleSpan
}

func (p *dataScheduleProbeRun) next() time.Duration {
	return time.Duration(p.wakes+p.skipped+1) * dataProbePeriod
}

// Measure from the first outstanding deadline to the actual wake, not the
// timestamp sent by the timer. Coalesce overdue ticks without catch-up.
// A stop accounts for expired deadlines but never invents a timer wake.
func (p *dataScheduleProbeRun) observe(at, duration time.Duration, stopping bool) {
	next := p.next()
	if next >= duration || at < next {
		return
	}
	end := min(at, duration)
	late := end - next
	p.maxLate = max(p.maxLate, late)
	if late >= dataProbeThreshold {
		p.delays = append(p.delays, dataSampleSpan{next, end})
	}
	due := 1 + int((min(at, duration-1)-next)/dataProbePeriod)
	if !stopping && at < duration {
		p.wakes++
		due--
	}
	p.skipped += due
}

// Only the probe goroutine touches run until it closes done. No logging,
// database reads or communication with the sender on individual ticks.
func startDataScheduleProbe(ctx context.Context, origin time.Time, duration time.Duration) func() *dataScheduleProbeRun {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	var run dataScheduleProbeRun
	go func() {
		defer close(done)
		timer := time.NewTimer(time.Until(origin.Add(run.next())))
		defer timer.Stop()
		for run.next() < duration {
			select {
			case <-ctx.Done():
				run.observe(time.Since(origin), duration, true)
				return
			case <-timer.C:
				stopping := ctx.Err() != nil
				run.observe(time.Since(origin), duration, stopping)
				if stopping || run.next() >= duration {
					return
				}
			}
			timer.Reset(time.Until(origin.Add(run.next())))
		}
	}()
	return func() *dataScheduleProbeRun {
		cancel()
		<-done
		return &run
	}
}

type dataMissOverlap struct {
	read, probe, both, neither int
}

// Compare scheduled instants against sorted, disjoint [start,end) spans.
// A coincident delay is not evidence of a particular cause.
func (s *dataArrivalSchedule) missOverlap(reads, delays []dataSampleSpan) dataMissOverlap {
	var counts dataMissOverlap
	for _, id := range s.skipped {
		at := time.Duration(id) * s.interval
		for len(reads) > 0 && reads[0].end <= at {
			reads = reads[1:]
		}
		for len(delays) > 0 && delays[0].end <= at {
			delays = delays[1:]
		}
		read := len(reads) > 0 && reads[0].start <= at
		probe := len(delays) > 0 && delays[0].start <= at
		if read {
			counts.read++
		}
		if probe {
			counts.probe++
		}
		if read && probe {
			counts.both++
		} else if !read && !probe {
			counts.neither++
		}
	}
	return counts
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
	for _, span := range run.spans {
		peak = max(peak, span.end-span.start)
	}
	probe := s.probe
	if probe == nil {
		t.Fatal("missing scheduling probe result")
	}
	overlap := s.missOverlap(run.spans, probe.delays)
	t.Logf("data_process_schedule round=%d phase=%s planned=%d sent=%d missed=%d unobserved=%d max_late_us=%d samples=%d planned_samples=%d max_sample_late_us=%d max_read_us=%d missed_during_read=%d",
		round, phase, planned, sent, len(s.skipped), planned-s.index, s.maxLate.Microseconds(), len(run.spans), (s.duration-1)/period, run.maxLate.Microseconds(), peak.Microseconds(), overlap.read)
	probePlanned := int((s.duration - 1) / dataProbePeriod)
	unobserved := probePlanned - probe.wakes - probe.skipped
	if unobserved < 0 || complete && unobserved != 0 {
		t.Fatal("inconsistent scheduling probe counts")
	}
	if overlap.read+overlap.probe-overlap.both+overlap.neither != len(s.skipped) {
		t.Fatal("inconsistent missed arrival counts")
	}
	// Limit output only after matching against every delay in the phase.
	probe.log(t.Logf, round, phase, probePlanned, unobserved, overlap)
}

func (probe *dataScheduleProbeRun) log(logf func(string, ...any), round int, phase string, probePlanned, unobserved int, overlap dataMissOverlap) {
	shown := min(len(probe.delays), dataProbeLogLimit)
	logf("data_process_schedule_probe round=%d phase=%s period_us=%d threshold_us=%d planned=%d wakes=%d skipped=%d unobserved=%d max_late_us=%d delays=%d omitted=%d missed_during_probe=%d missed_during_both=%d missed_during_neither=%d",
		round, phase, dataProbePeriod.Microseconds(), dataProbeThreshold.Microseconds(), probePlanned, probe.wakes, probe.skipped, unobserved, probe.maxLate.Microseconds(), len(probe.delays), len(probe.delays)-shown, overlap.probe, overlap.both, overlap.neither)
	for _, span := range probe.delays[:shown] {
		logf("data_process_schedule_delay round=%d phase=%s from_us=%d to_us=%d late_us=%d",
			round, phase, span.start.Microseconds(), span.end.Microseconds(), (span.end - span.start).Microseconds())
	}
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
