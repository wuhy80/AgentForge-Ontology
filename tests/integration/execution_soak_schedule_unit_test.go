package integration_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

func checkCompletedSoakSchedule(t *testing.T, run soakScheduleRun, planned, missed [2]int) {
	t.Helper()
	sent := [2]int{planned[0] - missed[0], planned[1] - missed[1]}
	if run.planned != planned || run.sent != sent || run.missed != missed {
		t.Fatalf("planned=%v sent=%v missed=%v, want %v %v %v",
			run.planned, run.sent, run.missed, planned, sent, missed)
	}
}

func TestExecutionSoakScheduleWindow(t *testing.T) {
	const step = 100 * time.Millisecond
	for _, tc := range []struct {
		name     string
		duration time.Duration
		planned  [2]int
	}{
		{"shorter than one interval", step / 2, [2]int{1, 0}},
		{"tenth slot at end", 9 * step, [2]int{9, 0}},
		{"tenth slot just inside", 9*step + time.Nanosecond, [2]int{9, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				calls := 0
				run, err := runSoakSchedule(t.Context(), tc.duration, step, 2*step, func(sequence int) {
					want := time.Duration(calls) * step
					calls++
					if at := time.Since(start); sequence != calls || at != want {
						t.Errorf("submitted #%d at %v, want #%d at %v", sequence, at, calls, want)
					}
				}, nil)
				if err != nil {
					t.Fatal(err)
				}
				if elapsed := time.Since(start); elapsed != tc.duration || calls != tc.planned[0]+tc.planned[1] {
					t.Fatalf("warmup elapsed=%v calls=%d", elapsed, calls)
				}
				checkCompletedSoakSchedule(t, run, tc.planned, [2]int{})
			})
		})
	}
}

func TestExecutionSoakScheduleSlowSubmit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const ms = time.Millisecond
		start := time.Now()
		var sent []int
		var samples []time.Duration
		run, err := runSoakSchedule(t.Context(), 2150*ms, 100*ms, 300*ms, func(sequence int) {
			sent = append(sent, sequence)
			if at := time.Since(start); at != time.Duration(sequence-1)*100*ms {
				t.Errorf("unexpected submission time for #%d: %v", sequence, at)
			}
			switch sequence {
			case 8:
				time.Sleep(300 * ms) // 恰好到第 11 槽，第 9、10 槽已过期。
			case 20:
				time.Sleep(350 * ms) // 跨过窗口终点，第 21、22 槽均漏发。
			}
		}, func() error {
			samples = append(samples, time.Since(start))
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if want := []int{1, 2, 3, 4, 5, 6, 7, 8, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20}; !slices.Equal(sent, want) {
			t.Fatalf("submitted %v, want %v", sent, want)
		}
		want := []time.Duration{300 * ms, 600 * ms, 900 * ms, 1200 * ms, 1500 * ms, 1800 * ms, 2100 * ms}
		if !slices.Equal(samples, want) {
			t.Fatalf("samples during slow submissions %v, want %v", samples, want)
		}
		checkCompletedSoakSchedule(t, run, [2]int{20, 2}, [2]int{3, 1})
		if run.elapsed != 2250*ms || run.ended != start.Add(2250*ms) {
			t.Fatalf("lost last request time: %v", run.elapsed)
		}
		overlap := run.schedule.missOverlap(run.requests, run.schedule.probe.delays)
		if overlap.read != 4 || overlap.probe != 0 || overlap.neither != 0 {
			t.Fatalf("incorrect overlap: %+v", overlap)
		}
	})
}

func TestExecutionSoakScheduleSampling(t *testing.T) {
	const step = 200 * time.Millisecond
	for _, tc := range []struct {
		name    string
		latency time.Duration
		samples []time.Duration
		elapsed time.Duration
	}{
		{"exclude both endpoints", 0, []time.Duration{time.Second, 2 * time.Second, 3 * time.Second}, 4 * time.Second},
		{"skip busy ticks and await last sample", 1500 * time.Millisecond, []time.Duration{time.Second, 3 * time.Second}, 4500 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				var samples []time.Duration
				calls := 0
				run, err := runSoakSchedule(t.Context(), 4*time.Second, step, time.Second, func(sequence int) {
					want := time.Duration(calls) * step
					calls++
					if at := time.Since(start); sequence != calls || at != want {
						t.Errorf("submitted #%d at %v, want #%d at %v", sequence, at, calls, want)
					}
				}, func() error {
					samples = append(samples, time.Since(start))
					time.Sleep(tc.latency)
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
				if elapsed := time.Since(start); elapsed != tc.elapsed || calls != 20 {
					t.Fatalf("elapsed=%v calls=%d, want %v and 20 calls", elapsed, calls, tc.elapsed)
				}
				if !slices.Equal(samples, tc.samples) {
					t.Fatalf("samples %v, want %v", samples, tc.samples)
				}
				checkCompletedSoakSchedule(t, run, [2]int{18, 2}, [2]int{})
				if run.elapsed != 4*time.Second || run.ended != start.Add(4*time.Second) {
					t.Fatalf("sampling extended send time: %v", run.elapsed)
				}
			})
		})
	}
}

func TestExecutionSoakScheduleCancellation(t *testing.T) {
	t.Run("already canceled", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			_, err := runSoakSchedule(ctx, time.Minute, time.Second, time.Second, func(int) {
				t.Error("submitted after cancellation")
			}, func() error {
				t.Error("sampled after cancellation")
				return nil
			})
			if err == nil {
				t.Fatal("accepted an already canceled context")
			}
		})
	})
	t.Run("wait for in-flight sample", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			const ms = time.Millisecond
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			start := time.Now()
			time.AfterFunc(350*ms, cancel)
			var sent []int
			var samples []time.Duration
			_, err := runSoakSchedule(ctx, time.Minute, 100*ms, 300*ms, func(sequence int) {
				sent = append(sent, sequence)
			}, func() error {
				samples = append(samples, time.Since(start))
				time.Sleep(450 * ms)
				return nil
			})
			if elapsed := time.Since(start); err == nil || elapsed != 750*ms {
				t.Fatalf("returned at %v with %v, want error at sample completion (750ms)", elapsed, err)
			}
			if !slices.Equal(sent, []int{1, 2, 3, 4}) || !slices.Equal(samples, []time.Duration{300 * ms}) {
				t.Fatalf("unexpected work around cancellation: sent=%v samples=%v", sent, samples)
			}
		})
	})
}

func TestExecutionSoakScheduleSnapshotError(t *testing.T) {
	for _, tc := range []struct {
		name              string
		duration, latency time.Duration
	}{
		{"stop further submissions", time.Minute, 0},
		{"failure after window closes", 2 * time.Second, time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var sent []int
				samples := 0
				_, err := runSoakSchedule(t.Context(), tc.duration, time.Second, 1500*time.Millisecond, func(sequence int) {
					sent = append(sent, sequence)
				}, func() error {
					samples++
					time.Sleep(tc.latency)
					return errors.New("snapshot failed")
				})
				if err == nil || samples != 1 || !slices.Equal(sent, []int{1, 2}) {
					t.Fatalf("snapshot failure: err=%v samples=%d sent=%v", err, samples, sent)
				}
			})
		})
	}
}
