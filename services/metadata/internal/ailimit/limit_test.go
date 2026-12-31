package ailimit

import (
	"testing"
	"time"
)

func TestLimiter(t *testing.T) {
	var limiter, other Limiter
	var slots []func()
	for _, user := range []string{"a", "b", "c", "d"} {
		release, result := limiter.Acquire(user)
		if result != Allowed {
			t.Fatal("no free slot")
		}
		slots = append(slots, release)
	}
	if _, result := limiter.Acquire("a"); result != Limited {
		t.Fatal("repeat request accepted")
	}
	if _, result := limiter.Acquire("e"); result != Busy {
		t.Fatal("global limit ignored")
	}
	release, result := other.Acquire("a")
	if result != Allowed {
		t.Fatal("independent scenario blocked")
	}
	release()
	for _, done := range slots {
		done()
	}
	for range 7 {
		done, result := limiter.Acquire("a")
		if result != Allowed {
			t.Fatal("slot not released")
		}
		done()
	}
	if _, result := limiter.Acquire("a"); result != Limited {
		t.Fatal("minute limit ignored")
	}
	caller := limiter.callers["a"]
	caller.started = time.Now().Add(-2 * time.Minute)
	limiter.callers["a"] = caller
	release, result = limiter.Acquire("a")
	if result != Allowed {
		t.Fatal("expired window not cleared")
	}
	release()
}
