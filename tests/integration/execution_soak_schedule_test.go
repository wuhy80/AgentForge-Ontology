package integration_test

import (
	"context"
	"fmt"
	"testing"
	"time"
)

type soakScheduleRun struct {
	planned, sent, missed [2]int
	schedule              dataArrivalSchedule
	requests              []dataSampleSpan
	samples               dataSampleRun
	ended                 time.Time
	elapsed               time.Duration
}

func soakTenant(sequence int) int {
	if sequence%10 == 0 {
		return 1
	}
	return 0
}

// Share the data load test's half-open clock and independent delay probe.
// Only the sender invokes submit. A slow snapshot never queues another read.
func runSoakSchedule(ctx context.Context, duration, interval, sample time.Duration,
	submit func(sequence int), snapshot func() error) (run soakScheduleRun, err error) {
	total := int((duration-1)/interval) + 1
	run.planned = [2]int{total - total/10, total / 10}
	s := &run.schedule
	s.duration, s.interval = duration, interval
	origin := time.Now()
	sampling, stop := context.WithCancel(ctx)
	stopProbe := startDataScheduleProbe(ctx, origin, duration)
	done := make(chan dataSampleRun, 1)
	if snapshot != nil {
		go func() {
			result := sampleDataProcessWindow(sampling, origin, duration, sample, func() (struct{}, error) {
				return struct{}{}, snapshot()
			}, func(dataSampleSpan, struct{}) {})
			if result.err != nil {
				stop()
			}
			done <- result
		}()
	} else {
		done <- dataSampleRun{}
	}
	// Also join both goroutines if the HTTP helper calls t.Fatal.
	defer func() {
		run.ended = time.Now()
		run.elapsed = run.ended.Sub(origin)
		stop()
		s.probe = stopProbe()
		run.samples = <-done
		if run.samples.err != nil {
			err = run.samples.err
		}
		for _, slot := range s.skipped {
			run.missed[soakTenant(slot+1)]++
		}
	}()
	for {
		if wait := time.Until(origin.Add(s.next())); wait > 0 {
			select {
			case <-sampling.Done():
				return run, sampling.Err()
			case <-time.After(wait):
			}
		}
		if sampling.Err() != nil {
			return run, sampling.Err()
		}
		at := time.Since(origin)
		slot, _, ok := s.due(at)
		if !ok {
			if at >= duration {
				return run, nil
			}
			continue
		}
		sequence := slot + 1
		run.sent[soakTenant(sequence)]++
		submit(sequence)
		run.requests = append(run.requests, dataSampleSpan{at, time.Since(origin)})
	}
}

func (r *soakScheduleRun) report(t *testing.T, round int, phase string, period time.Duration, complete bool) {
	t.Helper()
	s := &r.schedule
	probe := s.probe
	plannedSamples := int((s.duration - 1) / period)
	if phase == "warmup" {
		plannedSamples = 0
	}
	unobserved := [2]int{}
	for i, n := range r.planned {
		unobserved[i] = n - r.sent[i] - r.missed[i]
		if unobserved[i] < 0 || complete && unobserved[i] != 0 {
			t.Fatal("inconsistent soak schedule")
		}
	}
	var maxRead, maxPost time.Duration
	for _, span := range r.samples.spans {
		maxRead = max(maxRead, span.end-span.start)
	}
	for _, span := range r.requests {
		maxPost = max(maxPost, span.end-span.start)
	}
	overlap := s.missOverlap(r.requests, probe.delays)
	reads := s.missOverlap(r.samples.spans, nil)
	t.Logf("soak_schedule round=%d phase=%s planned=%v sent=%v missed=%v unobserved=%v max_late_us=%d max_submit_us=%d samples=%d planned_samples=%d max_sample_late_us=%d max_read_us=%d missed_during_read=%d",
		round, phase, r.planned, r.sent, r.missed, unobserved, s.maxLate.Microseconds(), maxPost.Microseconds(), len(r.samples.spans), plannedSamples, r.samples.maxLate.Microseconds(), maxRead.Microseconds(), reads.read)
	probePlanned := int((s.duration - 1) / dataProbePeriod)
	unseen := probePlanned - probe.wakes - probe.skipped
	if unseen < 0 || complete && unseen != 0 {
		t.Fatal("inconsistent soak probe counts")
	}
	t.Logf("soak_schedule_probe round=%d phase=%s planned=%d wakes=%d skipped=%d unobserved=%d max_late_us=%d delays=%d missed_during_submit=%d missed_during_probe=%d missed_during_both=%d missed_during_neither=%d", round, phase, probePlanned, probe.wakes, probe.skipped, unseen, probe.maxLate.Microseconds(), len(probe.delays), overlap.read, overlap.probe, overlap.both, overlap.neither)
	for _, slot := range s.skipped[:min(len(s.skipped), dataProbeLogLimit)] {
		t.Logf("soak_missed round=%d phase=%s sequence=%d tenant=%d scheduled_us=%d", round, phase, slot+1, soakTenant(slot+1), (time.Duration(slot) * s.interval).Microseconds())
	}
}

func soakStabilityError(sample soakSample, maxAge time.Duration) error {
	if sample.failed != 0 || sample.oldest > maxAge {
		return fmt.Errorf("soak lost stability: failed=%d oldest=%v budget=%v", sample.failed, sample.oldest, maxAge)
	}
	return nil
}
