package execution

import (
	"context"
	"database/sql"
	"testing"
	"testing/synctest"
	"time"
)

type pollingQueue struct {
	jobStore
	probes chan time.Time
}

func (q pollingQueue) hasReadyJob(context.Context) (bool, error) {
	q.probes <- time.Now()
	return false, nil
}

func TestWorkerPollIntervalsAndShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		queue := pollingQueue{probes: make(chan time.Time)}
		h := handler{jobs: queue, slots: make(chan struct{}, 1)}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan struct{})
		last := time.Now()
		go func() { defer close(done); h.workJobs(ctx) }()
		distinct := map[time.Duration]bool{}
		for range 32 {
			now := <-queue.probes
			delta := now.Sub(last)
			if delta < 750*time.Millisecond || delta >= 1250*time.Millisecond {
				t.Fatalf("idle poll outside bounds: %s", delta)
			}
			distinct[delta] = true
			last = now
		}
		if len(distinct) < 2 {
			t.Fatal("worker stayed on a fixed polling cadence")
		}
		cancel()
		<-done
		if !time.Now().Equal(last) {
			t.Fatal("shutdown waited for the next poll")
		}
	})
}

type backlogQueue struct {
	jobStore
	leases int
	probes chan time.Time
}

func (q *backlogQueue) hasReadyJob(ctx context.Context) (bool, error) {
	select {
	case q.probes <- time.Now():
		return true, nil
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

func (q *backlogQueue) leaseJob(context.Context) (Record, error) {
	q.leases++
	if q.leases == 1 {
		// An expired job closes without a container or external services.
		return Record{Job: &jobAdmission{}}, nil
	}
	return Record{}, sql.ErrNoRows
}

func (*backlogQueue) jobActive(context.Context, Record) (bool, error) { return true, nil }
func (*backlogQueue) finishJob(context.Context, Record) (bool, error) { return true, nil }

func TestWorkerRechecksBacklogButBacksOffAfterLostRace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		queue := &backlogQueue{probes: make(chan time.Time)}
		h := handler{jobs: queue, slots: make(chan struct{}, 1)}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan struct{})
		go func() { defer close(done); h.workJobs(ctx) }()
		first, second, third := <-queue.probes, <-queue.probes, <-queue.probes
		cancel()
		<-done
		if !first.Equal(second) || third.Sub(second) < 750*time.Millisecond || len(h.slots) != 0 {
			t.Fatalf("unexpected backlog poll timing: %s, %s, slots=%d", second.Sub(first), third.Sub(second), len(h.slots))
		}
	})
}

type idleQueue struct {
	jobStore
	probing chan struct{}
	leasing chan struct{}
}

func (q *idleQueue) hasReadyJob(ctx context.Context) (bool, error) {
	select {
	case q.probing <- struct{}{}:
	case <-ctx.Done():
		return false, ctx.Err()
	}
	<-ctx.Done()
	return false, ctx.Err()
}

func (q *idleQueue) leaseJob(context.Context) (Record, error) {
	q.leasing <- struct{}{}
	return Record{}, sql.ErrNoRows
}

func TestIdleWorkerLeavesSlotAvailable(t *testing.T) {
	queue := &idleQueue{probing: make(chan struct{}), leasing: make(chan struct{}, 1)}
	h := handler{jobs: queue, slots: make(chan struct{}, 1)}
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); h.workJobs(ctx) }()
	defer func() { stop(); <-done }()
	select {
	case <-queue.probing:
		select {
		case h.slots <- struct{}{}:
			<-h.slots
		default:
			t.Fatal("idle queue probe occupied the execution slot")
		}
	case <-queue.leasing:
		t.Fatal("worker tried to lease before confirming any ready work")
	case <-time.After(3 * time.Second):
		t.Fatal("worker did not check its queue")
	}
}
