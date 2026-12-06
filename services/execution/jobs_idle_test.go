package execution

import (
	"context"
	"database/sql"
	"testing"
	"time"
)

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
