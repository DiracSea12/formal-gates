package cli

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func livenessContext(t *testing.T) (context.Context, context.CancelFunc) {
	t.Helper()
	parent, interval, timeout := serveLivenessParentInterval, serveLivenessPingInterval, serveLivenessPingTimeout
	serveLivenessParentInterval, serveLivenessPingInterval, serveLivenessPingTimeout = time.Millisecond, time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() {
		serveLivenessParentInterval, serveLivenessPingInterval, serveLivenessPingTimeout = parent, interval, timeout
	})
	return context.WithCancel(context.Background())
}

// A host that never answers pings dies after the configured consecutive
// failures; each probe carries the guard's deadline.
func TestServeLivenessUnansweredPingsKillServe(t *testing.T) {
	ctx, cancel := livenessContext(t)
	defer cancel()
	dead := make(chan struct{})
	onDead := func() {
		close(dead)
	}
	ping := func(ctx context.Context) error {
		if _, ok := ctx.Deadline(); !ok {
			t.Error("ping probe has no deadline")
		}
		<-ctx.Done()
		return ctx.Err()
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		superviseServe(ctx, ping, onDead)
	}()
	defer func() {
		cancel()
		<-done
	}()
	select {
	case <-dead:
	case <-time.After(10 * time.Second):
		t.Fatal("unanswered pings did not kill the serve")
	}
}

// Every third probe answers, so the failure streak never reaches the limit
// and the serve stays up while the parent is alive.
func TestServeLivenessAnsweredPingsKeepServeAlive(t *testing.T) {
	ctx, cancel := livenessContext(t)
	defer cancel()
	dead := make(chan struct{})
	onDead := func() {
		close(dead)
	}
	var calls atomic.Int32
	ping := func(context.Context) error {
		if calls.Add(1)%3 == 0 {
			return nil
		}
		return errors.New("unanswered")
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		superviseServe(ctx, ping, onDead)
	}()
	defer func() {
		cancel()
		<-done
	}()
	select {
	case <-dead:
		t.Fatal("answered pings still killed the serve")
	case <-time.After(200 * time.Millisecond):
	}
	if calls.Load() < 6 {
		t.Fatal("the guard did not keep probing", calls.Load())
	}
}

func TestServeLivenessCancellationStopsSupervisor(t *testing.T) {
	ctx, cancel := livenessContext(t)
	done := make(chan struct{})
	go func() {
		defer close(done)
		superviseServe(ctx, func(context.Context) error {
			return nil
		}, func() {
			t.Error("cancelled serve reported dead")
		})
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("supervisor did not stop")
	}
}
