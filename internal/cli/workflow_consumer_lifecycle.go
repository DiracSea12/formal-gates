package cli

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/workflow"
)

type workflowConsumer struct {
	requests   chan app.AdvanceRequest
	done       chan struct{}
	stop       context.CancelFunc
	generation uint64
}

func (streams IO) retireOlderWorkflowConsumer(ctx context.Context, key string, generation uint64) error {
	if streams.consumerRuns == nil {
		return nil
	}
	active, ok := streams.consumerRuns.Load(key)
	if !ok {
		return nil
	}
	consumer := active.(*workflowConsumer)
	if consumer.generation >= generation {
		return nil
	}
	consumer.stop()
	select {
	case <-consumer.done:
		streams.consumerRuns.CompareAndDelete(key, consumer)
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// A run and any child slot it owns can be handed off only to a newer generation.
func (streams IO) claimWorkflowConsumer(ctx context.Context, key string, token *workflowConsumer) (*workflowConsumer, error) {
	for {
		active, loaded := streams.consumerRuns.LoadOrStore(key, token)
		if !loaded && streams.consumerOwner != nil {
			streams.consumerOwner(key, token.generation, false)
		}
		consumer := active.(*workflowConsumer)
		switch {
		case consumer.generation > token.generation:
			return nil, fmt.Errorf("workflow consumer belongs to a newer installation generation")
		case consumer.generation == token.generation:
			return consumer, nil
		}
		if err := streams.retireOlderWorkflowConsumer(ctx, key, token.generation); err != nil {
			return nil, err
		}
	}
}

func (streams IO) releaseWorkflowConsumer(token *workflowConsumer) {
	streams.consumerRuns.Range(func(key, owner any) bool {
		if owner == token {
			if streams.consumerOwner != nil {
				streams.consumerOwner(key.(string), token.generation, true)
			}
			streams.consumerRuns.CompareAndDelete(key, token)
		}
		return true
	})
}

type workflowOutcome struct {
	result workflowConsumption
	err    error
}

// A response owns one original request's withdrawal or operation batch.
// Its mutex never spans preparation, a native call, or an interaction.
type workflowResponse struct {
	ctx       context.Context
	mu        sync.Mutex
	receiving bool
	finished  bool
	replies   chan workflowOutcome
}

func (response *workflowResponse) pending() bool {
	response.mu.Lock()
	defer response.mu.Unlock()
	return !response.finished && (response.receiving || response.ctx.Err() == nil)
}

func (response *workflowResponse) receive() bool {
	response.mu.Lock()
	defer response.mu.Unlock()
	if response.finished {
		return false
	}
	if response.receiving {
		return true
	}
	if response.ctx.Err() != nil {
		return false
	}
	response.receiving = true
	return true
}

func (response *workflowResponse) withdraw() bool {
	response.mu.Lock()
	defer response.mu.Unlock()
	if response.receiving || response.finished {
		return false
	}
	response.finished = true
	return true
}

func (response *workflowResponse) deliver(result workflowConsumption, err error) {
	response.mu.Lock()
	defer response.mu.Unlock()
	if response.finished {
		return
	}
	response.finished = true
	response.replies <- workflowOutcome{result, err}
}

// A hosted consumer belongs to the serving connection. Its first foreground
// boundary is a snapshot; independent issued work retains the original loop.
func consumeHostedWorkflow(streams IO, f *app.Application, root, runID string, events ...workflow.Event) (workflowConsumption, error) {
	if streams.consumerRuns == nil {
		streams.consumerRuns = &sync.Map{}
	}
	response := &workflowResponse{ctx: streams.Context, replies: make(chan workflowOutcome, 1)}
	streams.consumerResponse = response
	request := app.AdvanceRequest{Owner: f, Session: workflowSession(streams, f), Events: events}
	key := f.Root() + "\x00" + request.ConsumerRunID()
	parent := streams.Context
	if parent.Err() == nil {
		parent = context.WithoutCancel(parent)
	}
	ctx, stop := context.WithCancel(parent)
	token := &workflowConsumer{requests: make(chan app.AdvanceRequest), done: make(chan struct{}), stop: stop, generation: f.InstallationGeneration()}
	ownedCall := false
	for {
		consumer, err := streams.claimWorkflowConsumer(streams.Context, key, token)
		if err != nil {
			stop()
			return workflowConsumption{}, err
		}
		if consumer == token {
			ownedCall = true
			break
		}
		select {
		case consumer.requests <- request:
		case <-consumer.done:
			streams.consumerRuns.CompareAndDelete(key, consumer)
			continue
		case <-streams.Context.Done():
			stop()
			return workflowConsumption{}, streams.Context.Err()
		}
		break
	}
	if ownedCall {
		detachConnection := context.AfterFunc(streams.consumerContext, stop)
		owned := streams
		owned.consumerOwnRun = func(root, id string) bool {
			owner, err := streams.claimWorkflowConsumer(ctx, root+"\x00"+id, token)
			return err == nil && owner == token
		}
		owned.Context, owned.consumerContext, owned.consumerDetached = ctx, nil, true
		owned.consumerRequests = token.requests
		owned.Stdout, owned.Stderr, owned.Stdin = io.Discard, io.Discard, strings.NewReader("")
		owned.reviewOutput, owned.userReply = nil, &workflowUserReply{}
		if streams.userReply != nil {
			*owned.userReply = *streams.userReply
		}
		if streams.consumerWaits != nil {
			streams.consumerWaits.Add(1)
		}
		go func() {
			if streams.consumerWaits != nil {
				defer streams.consumerWaits.Done()
			}
			defer close(token.done)
			defer streams.releaseWorkflowConsumer(token)
			defer detachConnection()
			defer stop()
			result, err := consumeWorkflowContext(owned, f, root, runID, ctx, events...)
			response.deliver(result, err)
		}()
	} else {
		stop()
	}
	select {
	case reply := <-response.replies:
		return reply.result, reply.err
	case <-streams.Context.Done():
		if !response.withdraw() {
			reply := <-response.replies
			return reply.result, reply.err
		}
		run, err := f.Show()
		result := workflowConsumption{Run: run, Boundary: workflowInterrupted}
		if err != nil {
			return result, err
		}
		return result, streams.Context.Err()
	}
}
