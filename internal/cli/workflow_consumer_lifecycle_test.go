package cli

import (
	"context"
	"sync"
	"testing"
	"time"
)

func TestWorkflowConsumerHandoffWaitsForOlderOwner(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	oldContext, stopOld := context.WithCancel(ctx)
	defer stopOld()
	newContext, stopNew := context.WithCancel(ctx)
	defer stopNew()
	old := &workflowConsumer{generation: 1, done: make(chan struct{}), stop: stopOld}
	next := &workflowConsumer{generation: 2, stop: stopNew}
	streams := IO{consumerRuns: &sync.Map{}}
	streams.consumerRuns.Store("root\x00parent", old)
	streams.consumerRuns.Store("root\x00child", old)
	type claim struct {
		owner *workflowConsumer
		err   error
	}
	claimed := make(chan claim, 1)
	go func() {
		owner, err := streams.claimWorkflowConsumer(ctx, "root\x00parent", next)
		claimed <- claim{owner, err}
	}()
	select {
	case <-oldContext.Done():
	case <-ctx.Done():
		t.Fatal("the older consumer was not stopped")
	}
	select {
	case <-claimed:
		t.Fatal("the replacement acquired the run before the older consumer exited")
	default:
	}
	close(old.done)
	result := <-claimed
	if result.err != nil || result.owner != next {
		t.Fatal("the current generation did not acquire the parent", result.err)
	}
	if owner, err := streams.claimWorkflowConsumer(ctx, "root\x00child", next); err != nil || owner != next {
		t.Fatal("the current generation did not acquire the child slot", err)
	}
	for _, key := range []string{"root\x00parent", "root\x00child"} {
		if _, err := streams.claimWorkflowConsumer(ctx, key, old); err == nil {
			t.Fatal("a late call with the older generation acquired the current consumer's slot", key)
		}
		if owner, _ := streams.consumerRuns.Load(key); owner != next || newContext.Err() != nil {
			t.Fatal("a late call stopped or detached the current consumer", key)
		}
	}
}

func TestWorkflowConsumerReleasesThePipeBeforeAnotherOwnerClaimsItsScope(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	const scope = "root\x00original-run"
	old := &workflowConsumer{generation: 1, done: make(chan struct{}), stop: func() {}}
	next := &workflowConsumer{generation: 2, done: make(chan struct{}), stop: func() {}}
	releasing, allowRelease := make(chan struct{}), make(chan struct{})
	streams := IO{consumerRuns: &sync.Map{}, consumerOwner: func(key string, generation uint64, release bool) {
		if key == scope && generation == old.generation && release {
			close(releasing)
			select {
			case <-allowRelease:
			case <-ctx.Done():
			}
		}
	}}
	streams.consumerRuns.Store(scope, old)
	go func() {
		defer close(old.done)
		streams.releaseWorkflowConsumer(old)
	}()
	select {
	case <-releasing:
	case <-ctx.Done():
		t.Fatal("original consumer did not release the pipe")
	}
	if owner, _ := streams.consumerRuns.Load(scope); owner != old {
		t.Fatal("the original consumer released its scope while the pipe still used it")
	}
	claimed := make(chan *workflowConsumer, 1)
	go func() {
		owner, _ := streams.claimWorkflowConsumer(ctx, scope, next)
		claimed <- owner
	}()
	close(allowRelease)
	if owner := <-claimed; owner != next {
		t.Fatal("replacement could not acquire the original scope after pipe release")
	}
}
