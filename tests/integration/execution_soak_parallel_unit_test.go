package integration_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func TestExecutionParallelSoakSchedule(t *testing.T) {
	const ms = time.Millisecond
	const step = 100 * ms
	for _, tc := range []struct {
		name               string
		limit              int
		duration, returned time.Duration
		latency            map[int]time.Duration
		sent, finished     []int
		planned, missed    [2]int
		peak               int
		overlapped         [2]int
		samples            []dataSampleSpan
	}{
		{
			name: "exclude the tenth slot at the endpoint", limit: 3,
			duration: 9 * step, returned: 9 * step,
			sent:     []int{1, 2, 3, 4, 5, 6, 7, 8, 9},
			finished: []int{1, 2, 3, 4, 5, 6, 7, 8, 9},
			planned:  [2]int{9, 0}, peak: 1,
		},
		{
			name: "drain four in reverse order", limit: 4,
			duration: 9*step + time.Nanosecond, returned: 1250 * ms,
			// 第 7 至 10 项依次在 1250、1150、1050、950 ms 完成。
			latency:  map[int]time.Duration{7: 650 * ms, 8: 450 * ms, 9: 250 * ms, 10: 50 * ms},
			sent:     []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10},
			finished: []int{1, 2, 3, 4, 5, 6, 10, 9, 8, 7},
			planned:  [2]int{9, 1}, peak: 4, overlapped: [2]int{2, 1},
		},
		{
			name: "drop both tenants at capacity and resume on schedule", limit: 2,
			duration: 12 * step, returned: 1525 * ms,
			// 第 7、8 项占满并发至 950 ms。第 9、10 项漏发，空位留到 1000 ms 派发第 11 项。
			latency:  map[int]time.Duration{7: 350 * ms, 8: 350 * ms},
			sent:     []int{1, 2, 3, 4, 5, 6, 7, 8, 11, 12},
			finished: []int{1, 2, 3, 4, 5, 6, 7, 11, 8, 12},
			planned:  [2]int{11, 1}, missed: [2]int{1, 1}, peak: 2, overlapped: [2]int{2, 0},
			samples: []dataSampleSpan{{250 * ms, 775 * ms}, {1000 * ms, 1525 * ms}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var mu sync.Mutex
				var sent, finished []int
				var snapshot func() error
				if tc.samples != nil {
					snapshot = func() error {
						time.Sleep(525 * ms)
						return nil
					}
				}
				start := time.Now()
				run, err := runParallelSoak(t.Context(), tc.duration, step, 250*ms, tc.limit, func(sequence int) error {
					if at, want := time.Since(start), time.Duration(sequence-1)*step; at != want {
						t.Errorf("submitted #%d at %v, want %v", sequence, at, want)
					}
					mu.Lock()
					sent = append(sent, sequence)
					mu.Unlock()
					time.Sleep(tc.latency[sequence])
					mu.Lock()
					finished = append(finished, sequence)
					mu.Unlock()
					return nil
				}, snapshot)
				if err != nil {
					t.Fatal(err)
				}
				if at := time.Since(start); at != tc.returned || run.elapsed != tc.duration || run.ended != start.Add(tc.duration) {
					t.Fatalf("returned at %v, elapsed=%v ended at %v, want return at %v and window %v",
						at, run.elapsed, run.ended.Sub(start), tc.returned, tc.duration)
				}
				mu.Lock()
				defer mu.Unlock()
				if !slices.Equal(sent, tc.sent) || !slices.Equal(finished, tc.finished) {
					t.Fatalf("sent=%v finished=%v, want %v and %v", sent, finished, tc.sent, tc.finished)
				}
				wantSent := [2]int{tc.planned[0] - tc.missed[0], tc.planned[1] - tc.missed[1]}
				if run.planned != tc.planned || run.sent != wantSent || run.missed != tc.missed {
					t.Fatalf("planned=%v sent=%v missed=%v, want %v %v %v",
						run.planned, run.sent, run.missed, tc.planned, wantSent, tc.missed)
				}
				if run.peak != tc.peak || run.saturated != tc.missed || run.overlapped != tc.overlapped {
					t.Fatalf("peak=%d saturated=%v overlapped=%v, want %d %v %v",
						run.peak, run.saturated, run.overlapped, tc.peak, tc.missed, tc.overlapped)
				}
				if !slices.Equal(run.samples.spans, tc.samples) {
					t.Fatalf("samples=%v, want %v", run.samples.spans, tc.samples)
				}
			})
		})
	}
}

func TestExecutionParallelSoakAlreadyCanceled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		start := time.Now()
		_, err := runParallelSoak(ctx, time.Minute, time.Second, time.Second, 2, func(int) error {
			t.Error("submitted after cancellation")
			return nil
		}, func() error {
			t.Error("sampled after cancellation")
			return nil
		})
		if !errors.Is(err, context.Canceled) || time.Since(start) != 0 {
			t.Fatalf("returned at %v with %v, want immediate cancellation", time.Since(start), err)
		}
	})
}

func TestExecutionParallelSoakStopsAndDrains(t *testing.T) {
	const ms = time.Millisecond
	submitErr := errors.New("submit failed")
	sampleErr := errors.New("snapshot failed")
	for _, tc := range []struct {
		name                   string
		duration               time.Duration
		second, read, returned time.Duration
		wantErr                error
	}{
		{"cancel and await snapshot", time.Minute, 225 * ms, 400 * ms, 525 * ms, context.Canceled},
		{"cancel and await submissions", time.Minute, 225 * ms, 150 * ms, 475 * ms, context.Canceled},
		{"snapshot failure", time.Minute, 225 * ms, 50 * ms, 475 * ms, sampleErr},
		{"submit failure", time.Minute, 75 * ms, 150 * ms, 475 * ms, submitErr},
		{"snapshot failure during drain", 150 * ms, 225 * ms, 50 * ms, 475 * ms, sampleErr},
		{"submit failure during drain", 150 * ms, 75 * ms, 150 * ms, 475 * ms, submitErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var mu sync.Mutex
				var sent, finished []int
				var samples []time.Duration
				start := time.Now()
				// 175 ms 时失败或取消。仍有空位，若未停止，200 ms 就会派发第 3 项。
				if tc.wantErr == context.Canceled {
					time.AfterFunc(175*ms, cancel)
				}
				_, err := runParallelSoak(ctx, tc.duration, 100*ms, 125*ms, 3, func(sequence int) error {
					mu.Lock()
					sent = append(sent, sequence)
					mu.Unlock()
					defer func() {
						mu.Lock()
						finished = append(finished, sequence)
						mu.Unlock()
					}()
					switch sequence {
					case 1:
						time.Sleep(475 * ms)
					case 2:
						time.Sleep(tc.second)
						if tc.wantErr == submitErr {
							return submitErr
						}
					}
					return nil
				}, func() error {
					mu.Lock()
					samples = append(samples, time.Since(start))
					mu.Unlock()
					time.Sleep(tc.read)
					if tc.wantErr == sampleErr {
						return sampleErr
					}
					return nil
				})
				if at := time.Since(start); !errors.Is(err, tc.wantErr) || at != tc.returned {
					t.Fatalf("returned at %v with %v, want %v with %v", at, err, tc.returned, tc.wantErr)
				}
				mu.Lock()
				defer mu.Unlock()
				if !slices.Equal(sent, []int{1, 2}) || !slices.Equal(finished, []int{2, 1}) ||
					!slices.Equal(samples, []time.Duration{125 * ms}) {
					t.Fatalf("sent=%v finished=%v samples=%v", sent, finished, samples)
				}
			})
		})
	}
}
