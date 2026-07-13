package unit_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tripleclabs/westcoast/src/actor"
)

func waitRunning(t *testing.T, ref *actor.ActorRef) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if ref.Status() == actor.ActorRunning {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("actor never reached running, status=%s", ref.Status())
}

// TestShutdownStopsEveryActor covers the basic contract: every actor in the
// runtime is stopped, including ones the caller holds no reference to.
func TestShutdownStopsEveryActor(t *testing.T) {
	rt := actor.NewRuntime()

	refs := make([]*actor.ActorRef, 0, 3)
	for _, id := range []string{"s-1", "s-2", "s-3"} {
		ref, err := rt.CreateActor(id, 0, func(_ context.Context, state any, _ actor.Message) (any, error) {
			return state, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		waitRunning(t, ref)
		refs = append(refs, ref)
	}

	rt.Shutdown(2 * time.Second)

	for _, ref := range refs {
		if got := ref.Status(); got != actor.ActorStopped {
			t.Errorf("actor %s status=%s, want stopped", ref.ID(), got)
		}
	}
}

// TestShutdownWaitsForInFlightHandler is the reason Shutdown exists in this
// form. Stop() closes the mailbox and cancels the actor context, but a handler
// that is already executing keeps running on its own goroutine. A caller that
// closes a database (or deletes a directory) the instant Stop returns races it.
//
// Shutdown must not return until the handler has actually finished.
func TestShutdownWaitsForInFlightHandler(t *testing.T) {
	rt := actor.NewRuntime()

	var (
		entered  = make(chan struct{})
		finished atomic.Bool
	)
	ref, err := rt.CreateActor("s-inflight", 0, func(_ context.Context, state any, _ actor.Message) (any, error) {
		close(entered)
		// Simulate slow work (e.g. a reconcile writing files to disk). Note this
		// deliberately ignores ctx cancellation — the handler runs to completion,
		// which is exactly the case Shutdown has to survive.
		time.Sleep(300 * time.Millisecond)
		finished.Store(true)
		return state, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	waitRunning(t, ref)

	ref.Send(context.Background(), "work")
	<-entered // handler is now mid-flight

	rt.Shutdown(5 * time.Second)

	if !finished.Load() {
		t.Fatal("Shutdown returned while a handler was still executing — " +
			"a caller tearing down resources here would race it")
	}
}

// TestShutdownHonoursTimeout guards the other side: a handler that never returns
// must not hang the caller forever. Shutdown gives up and returns.
func TestShutdownHonoursTimeout(t *testing.T) {
	rt := actor.NewRuntime()

	release := make(chan struct{})
	entered := make(chan struct{})
	ref, err := rt.CreateActor("s-wedged", 0, func(_ context.Context, state any, _ actor.Message) (any, error) {
		close(entered)
		<-release // wedged until the test lets go
		return state, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	waitRunning(t, ref)

	ref.Send(context.Background(), "work")
	<-entered

	done := make(chan time.Duration, 1)
	go func() {
		start := time.Now()
		rt.Shutdown(200 * time.Millisecond)
		done <- time.Since(start)
	}()

	select {
	case elapsed := <-done:
		if elapsed > 2*time.Second {
			t.Fatalf("Shutdown took %v, expected to give up near its 200ms timeout", elapsed)
		}
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("Shutdown hung on a wedged handler instead of honouring its timeout")
	}
	close(release) // let the wedged actor go so the test doesn't leak it
}

// TestShutdownIsIdempotent — callers should be able to Stop then Shutdown, or
// Shutdown twice, without panicking (e.g. a double close of the done channel).
func TestShutdownIsIdempotent(t *testing.T) {
	rt := actor.NewRuntime()

	ref, err := rt.CreateActor("s-idem", 0, func(_ context.Context, state any, _ actor.Message) (any, error) {
		return state, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	waitRunning(t, ref)

	rt.Stop("s-idem") // already stopped before Shutdown ever runs
	rt.Shutdown(time.Second)
	rt.Shutdown(time.Second) // second call must be a no-op, not a panic

	if got := ref.Status(); got != actor.ActorStopped {
		t.Errorf("status=%s, want stopped", got)
	}
}

// TestShutdownStopsIntervalTimerDelivery is the bug that prompted all this: an
// actor armed with SendInterval keeps being ticked forever. After Shutdown the
// actor must process no further ticks — otherwise it goes on doing work (and
// touching resources) long after its owner believes it is gone.
func TestShutdownStopsIntervalTimerDelivery(t *testing.T) {
	rt := actor.NewRuntime()

	var ticks atomic.Int64
	ref, err := rt.CreateActor("s-tick", 0, func(_ context.Context, state any, _ actor.Message) (any, error) {
		ticks.Add(1)
		return state, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	waitRunning(t, ref)

	pid, err := ref.PID("default")
	if err != nil {
		t.Fatalf("issue pid: %v", err)
	}
	rt.SendInterval(pid, "tick", 20*time.Millisecond)

	// Let it tick a few times so we know the timer is genuinely live.
	time.Sleep(150 * time.Millisecond)
	if ticks.Load() == 0 {
		t.Fatal("interval timer never fired; test cannot prove anything")
	}

	rt.Shutdown(2 * time.Second)
	after := ticks.Load()

	// Well past several tick intervals.
	time.Sleep(300 * time.Millisecond)

	if got := ticks.Load(); got != after {
		t.Errorf("actor processed %d tick(s) after Shutdown (%d -> %d); "+
			"a self-converging actor would keep working post-shutdown", got-after, after, got)
	}
}
