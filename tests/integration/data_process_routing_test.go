package integration_test

import (
	"slices"
	"sync"
	"testing"
)

// One router per load phase, one route per scenario. Never retry a request
// or send it to the last process when the test requires a cross-process hop.
type dataLoadRouter struct {
	mu        sync.Mutex
	inFlight  []int
	requests  []int
	diverted  int
	contended int
}

func newDataLoadRouter(n int) *dataLoadRouter {
	return &dataLoadRouter{inFlight: make([]int, n), requests: make([]int, n)}
}

type dataLoadRoute struct {
	first, last, preferred int
}

func (r *dataLoadRouter) reserve(route *dataLoadRoute, preferred int) (int, func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := len(r.inFlight)
	// Preserve the original repeated target for replay/patch and stale
	// patch/delete. A different target must change actual process too.
	start, exclude := preferred, -1
	fixed := route.first >= 0 && preferred == route.preferred
	if fixed {
		start = route.last
	} else if route.first >= 0 && n > 1 {
		exclude = route.last
	}
	selected := start
	if !fixed {
		for offset := 1; offset < n; offset++ {
			candidate := (start + offset) % n
			if candidate != exclude && (selected == exclude || r.inFlight[candidate] < r.inFlight[selected]) {
				selected = candidate
			}
		}
	}
	if selected != preferred {
		r.diverted++
	}
	if r.inFlight[selected] > 0 {
		r.contended++
	}
	if route.first < 0 {
		route.first = selected
	}
	route.last, route.preferred = selected, preferred
	r.inFlight[selected]++
	r.requests[selected]++
	return selected, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.inFlight[selected]--
	}
}

func (r *dataLoadRouter) report(t *testing.T, round int, phase string, calls int) {
	t.Helper()
	total := 0
	for i, active := range r.inFlight {
		if active != 0 {
			t.Fatalf("unreleased reservations on process %d", i)
		}
		total += r.requests[i]
	}
	if total != calls {
		t.Fatalf("requests=%d but issued %d reservations", calls, total)
	}
	t.Logf("data_process_routing_result round=%d phase=%s http=%d replica_http=%v diverted=%d contended=%d", round, phase, total, r.requests, r.diverted, r.contended)
}

func TestDataProcessLeastActive(t *testing.T) {
	for _, n := range []int{1, 2, 4} {
		router := newDataLoadRouter(n)
		var releases []func()
		for i := 0; i < n; i++ {
			target, release := router.reserve(&dataLoadRoute{first: -1}, 0)
			if target != i {
				t.Fatal("failed to spread overlapping requests")
			}
			releases = append(releases, release)
		}
		for _, release := range releases {
			release()
		}
		if router.diverted != n-1 || router.contended != 0 || slices.Contains(router.requests, 0) {
			t.Fatal("incorrect routing evidence")
		}
		_, release := router.reserve(&dataLoadRoute{first: -1}, 0)
		route := dataLoadRoute{first: -1}
		for i, preferred := range []int{0, 1, 1, 0, 0, 1} {
			last := route.last
			actual, done := router.reserve(&route, preferred%n)
			if i == 0 && route.first != 1%n {
				t.Fatal("failed to avoid occupied target")
			}
			if i > 0 && n > 1 && (last == actual) != (i == 2 || i == 4) {
				t.Fatal("lost required cross-process or same-process check")
			}
			done()
		}
		release()
		router.report(t, 1, "unit", n+7)
	}
}
