package integration_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestDataProcessScheduleProbe(t *testing.T) {
	t.Run("normal window", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			origin := time.Now()
			stop := startDataScheduleProbe(t.Context(), origin, time.Second)
			time.Sleep(time.Second)
			run := stop()
			if run.wakes != 19 || run.skipped != 0 || run.maxLate != 0 || len(run.delays) != 0 {
				t.Fatalf("unexpected probe result: %+v", run)
			}
			s := dataArrivalSchedule{duration: time.Second, interval: 250 * time.Millisecond, index: 4, probe: run}
			s.report(t, 1, "measured", dataSampleRun{}, 4, time.Second, true)
		})
	})
	t.Run("late start skips expired ticks", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			origin := time.Now()
			time.Sleep(175 * time.Millisecond)
			stop := startDataScheduleProbe(t.Context(), origin, time.Second)
			time.Sleep(40 * time.Millisecond)
			run := stop()
			want := []dataSampleSpan{{50 * time.Millisecond, 175 * time.Millisecond}}
			if !slices.Equal(run.delays, want) || run.wakes != 2 || run.skipped != 2 || run.next() != 250*time.Millisecond {
				t.Fatalf("overdue ticks replayed or next deadline drifted: %+v", run)
			}
		})
	})
	t.Run("cancel does not wait for next tick", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			origin := time.Now()
			stop := startDataScheduleProbe(ctx, origin, time.Minute)
			time.Sleep(125 * time.Millisecond)
			cancel()
			synctest.Wait()
			time.Sleep(time.Second)
			run := stop()
			if run.wakes != 2 || run.skipped != 0 || len(run.delays) != 0 || stop() != run {
				t.Fatalf("probe continued after cancel: %+v", run)
			}
			s := dataArrivalSchedule{duration: time.Minute, interval: 250 * time.Millisecond, index: 1, probe: run}
			s.report(t, 1, "warmup", dataSampleRun{}, 1, time.Second, false)
		})
	})
}

func TestDataProcessScheduleProbeDeadlines(t *testing.T) {
	const ms = time.Millisecond
	const window = 600 * ms
	var p dataScheduleProbeRun
	p.observe(150*ms-1, window, false) // 1 ns below the reporting threshold
	if len(p.delays) != 0 || p.maxLate != 100*ms-1 || p.next() != 150*ms {
		t.Fatal("sub-threshold delay was lost or overreported")
	}
	p.observe(250*ms, window, false)
	p.observe(410*ms, window, false)
	p.observe(time.Second, window, true)
	p.observe(time.Second, window, true)
	want := []dataSampleSpan{{150 * ms, 250 * ms}, {300 * ms, 410 * ms}, {450 * ms, 600 * ms}}
	if p.wakes != 3 || p.skipped != 8 || p.maxLate != 150*ms || !slices.Equal(p.delays, want) {
		t.Fatalf("threshold, coalescing or end clipping incorrect: %+v", p)
	}
}

func TestDataProcessScheduleProbeOverlap(t *testing.T) {
	const ms = time.Millisecond
	s := dataArrivalSchedule{interval: 250 * ms, skipped: []int{0, 1, 2, 3, 4, 5}}
	reads := []dataSampleSpan{{250 * ms, 750 * ms}, {1250 * ms, 1400 * ms}}
	delays := []dataSampleSpan{{500 * ms, 1000 * ms}, {1200 * ms, 1300 * ms}}
	// 0 and 1000 neither, 250 read only, 750 probe only, 500 and 1250 both.
	if got := s.missOverlap(reads, delays); got != (dataMissOverlap{read: 3, probe: 3, both: 2, neither: 2}) {
		t.Fatalf("unexpected overlap: %+v", got)
	}
}

func TestDataProcessScheduleProbeLogLimit(t *testing.T) {
	const n = dataProbeLogLimit + 3
	const interval = 250 * time.Millisecond
	s := dataArrivalSchedule{duration: n * interval, interval: interval, probe: &dataScheduleProbeRun{}}
	for i := range n {
		s.probe.observe(time.Duration(i)*interval+200*time.Millisecond, s.duration, false)
	}
	s.due(s.duration)
	overlap := s.missOverlap(nil, s.probe.delays)
	var lines []string
	s.probe.log(func(format string, args ...any) {
		lines = append(lines, fmt.Sprintf(format, args...))
	}, 1, "measured", int((s.duration-1)/dataProbePeriod), 0, overlap)
	if len(lines) != 33 || !strings.Contains(lines[0], "delays=35 omitted=3 missed_during_probe=34 missed_during_both=0 missed_during_neither=1") {
		t.Fatalf("delay summary or output limit incorrect: %v", lines)
	}
	for _, line := range lines[1:] {
		if !strings.HasPrefix(line, "data_process_schedule_delay round=1 phase=measured ") {
			t.Fatalf("unexpected delay record: %s", line)
		}
	}
}
