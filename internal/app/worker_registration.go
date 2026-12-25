package app

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/lifecycle"
	"formal-gates/internal/settings"
)

// ResolveWorker scopes the native child to its connection's original project and run.
func (dependencies Dependencies) ResolveWorker(ctx context.Context, root, runID string, caller host.Call) (workflow.ExecutionOperation, error) {
	if root == "" || runID == "" || caller.Parent == "" || caller.Turn == "" || caller.CallID == "" {
		return workflow.ExecutionOperation{}, fmt.Errorf("worker requires its original run and native tool identity")
	}
	_, operation, err := dependencies.resolveWorker(ctx, []string{root}, runID, caller, true)
	return operation, err
}

// ResolveCallingWorker finds the child's execution by the caller the host
// reports, in root and every known project. The child has no say in it.
// A routing probe may resolve without registering.
func (dependencies Dependencies) ResolveCallingWorker(ctx context.Context, root string, caller host.Call, register bool) (*Application, workflow.ExecutionOperation, error) {
	roots, err := workerProjectRoots(cmp.Or(root, "."))
	if err != nil {
		return nil, workflow.ExecutionOperation{}, err
	}
	return dependencies.resolveWorker(ctx, roots, "", caller, register)
}

// resolveWorker qualifies the caller against a registered execution or the
// original native creation.
func (dependencies Dependencies) resolveWorker(ctx context.Context, roots []string, runID string, caller host.Call, register bool) (*Application, workflow.ExecutionOperation, error) {
	run, operation, err := dependencies.callingWorker(roots, runID, caller)
	owner := run.Owner
	var registration codexRegistration
	if errors.Is(err, host.ErrUnregisteredWorkerExecution) && caller.Provider == host.Codex && caller.ManagedChild && (run.Owner == nil || run.snapshot.State != nil) {
		registration, err = dependencies.callingCodexRegistration(roots, runID, run, caller)
		owner, operation = registration.Owner, registration.ExecutionOperation
	}
	if err != nil {
		return nil, workflow.ExecutionOperation{}, err
	}
	if register && registration.Owner != nil {
		if err := registration.observe(ctx, Session{ObserveOnly: true}, caller.Turn); err != nil {
			return nil, workflow.ExecutionOperation{}, err
		}
		operation, err = owner.WorkerExecution(operation.Ref, caller)
	}
	return owner, operation, err
}

// CodexStartHook identifies the creation reported by the original callback.
type CodexStartHook struct {
	RootSession, Child, Transcript, Turn string
}

func (dependencies Dependencies) ObserveCodexStartHook(ctx context.Context, root string, input CodexStartHook, caller host.Call) error {
	thread, err := host.ReadCodexThread(input.Transcript)
	if err != nil {
		return err
	}
	if input.Child != thread.ID || input.RootSession != thread.RootSessionID || thread.ParentThreadID == "" {
		return fmt.Errorf("hook creation identity differs from original transcript")
	}
	if caller.Provider != "" && caller.Provider != host.Codex || caller.Session != "" && caller.Session != input.Child {
		return fmt.Errorf("hook calling child differs from original transcript")
	}
	roots, err := workerProjectRoots(root)
	if err != nil {
		return err
	}
	registration, err := dependencies.findCodexRegistration(roots, "", ParentRun{}, host.Call{Session: thread.ID, Parent: thread.ParentThreadID}, thread, "")
	if err != nil || registration.Owner == nil {
		return err
	}
	return registration.observe(ctx, Session{}, input.Turn)
}

type codexRegistration struct {
	ParentRun
	workflow.ExecutionOperation
	invocation host.Invocation
	thread     host.CodexThread
}

func (dependencies Dependencies) callingCodexRegistration(roots []string, runID string, bound ParentRun, caller host.Call) (codexRegistration, error) {
	var thread host.CodexThread
	var home string
	if caller.Parent == "" || bound.Owner != nil {
		var err error
		home, err = dependencies.codexHome(bound)
		if err != nil {
			return codexRegistration{}, err
		}
		thread, err = host.FindCodexThread(home, caller.Session)
		if errors.Is(err, host.ErrInvocationPending) || err == nil && thread.ParentThreadID == "" {
			return codexRegistration{}, host.ErrUnregisteredWorkerExecution
		}
		if err != nil {
			return codexRegistration{}, err
		}
		caller.Parent = cmp.Or(caller.Parent, thread.ParentThreadID)
	}
	registration, err := dependencies.findCodexRegistration(roots, runID, bound, caller, thread, home)
	if err != nil {
		return codexRegistration{}, err
	}
	if registration.Owner == nil {
		return codexRegistration{}, host.ErrUnregisteredWorkerExecution
	}
	_, turn, err := registration.thread.InvocationTurn(registration.invocation.Turn)
	if errors.Is(err, host.ErrInvocationPending) || err == nil && (turn.State != "running" || turn.ID != caller.Turn) {
		return codexRegistration{}, host.ErrUnregisteredWorkerExecution
	}
	return registration, err
}

func (dependencies Dependencies) codexHome(run ParentRun) (string, error) {
	var values settings.Values
	if state := run.snapshot.State; state != nil && state.Settings != nil {
		values = state.Settings.Values
	}
	return dependencies.NativeConfigRoot(host.Codex, values)
}

func (dependencies Dependencies) findCodexRegistration(roots []string, runID string, bound ParentRun, caller host.Call, thread host.CodexThread, originalHome string) (codexRegistration, error) {
	operations, discoveryErr := dependencies.parentOperations(roots, runID, caller.Parent, bound)
	type threadLookup struct {
		thread host.CodexThread
		err    error
	}
	threads := map[string]threadLookup{}
	var selected codexRegistration
	for _, candidate := range operations {
		original, home := thread, originalHome
		if original.ID == "" {
			var err error
			home, err = dependencies.codexHome(candidate.ParentRun)
			if err != nil {
				discoveryErr = errors.Join(discoveryErr, err)
				continue
			}
			key := vcs.CanonicalPath(home)
			if os.PathSeparator == '\\' {
				key = strings.ToLower(key)
			}
			lookup, seen := threads[key]
			if !seen {
				lookup.thread, lookup.err = host.FindCodexThread(home, caller.Session)
				threads[key] = lookup
			}
			if errors.Is(lookup.err, host.ErrInvocationPending) {
				continue
			}
			if lookup.err != nil {
				discoveryErr = errors.Join(discoveryErr, lookup.err)
				continue
			}
			original = lookup.thread
		}
		reference, err := original.Registration(caller.Parent, candidate.Locator)
		if err != nil {
			continue
		}
		operation, err := candidate.Owner.executionOperationAt(candidate.snapshot.State, candidate.Ref)
		if err != nil {
			discoveryErr = errors.Join(discoveryErr, err)
			continue
		}
		signed, err := host.CodexCreationHome(operation.Request)
		if err != nil {
			discoveryErr = errors.Join(discoveryErr, err)
			continue
		}
		relative, err := filepath.Rel(vcs.CanonicalPath(signed), vcs.CanonicalPath(original.Path))
		if err != nil || !filepath.IsLocal(relative) || home != "" && !vcs.SamePath(signed, home) {
			continue
		}
		if selected.Owner != nil {
			return codexRegistration{}, fmt.Errorf("Codex creation identifies multiple issued native executions")
		}
		selected = codexRegistration{ParentRun: candidate.ParentRun, ExecutionOperation: operation, invocation: reference, thread: original}
	}
	if selected.Owner == nil {
		return selected, discoveryErr
	}
	return selected, nil
}

func (registration codexRegistration) observe(ctx context.Context, session Session, turn string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	payload, err := json.Marshal(registration.invocation)
	if err != nil {
		return err
	}
	fact := workflow.ExecutionObservation{Ref: registration.Ref, RequestDigest: registration.RequestDigest, Reference: workflow.NativeHandle{Provider: registration.Provider, Payload: payload}}
	parent := host.Call{Provider: host.Codex, Session: registration.Parent, Turn: turn}
	event, err := registration.Owner.verifyExecutionObservation(registration.ExecutionOperation, fact, parent, registration.snapshot.Revision)
	if err != nil {
		return err
	}
	_, err = registration.Owner.AdmitAndAdvance(ctx, session, event)
	return err
}

func workerProjectRoots(root string) ([]string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	userGates, _ := settings.GateDirs(root, home)
	known, err := lifecycle.ReadProjectRoots(lifecycle.ProjectLocations(userGates))
	if err != nil {
		return nil, err
	}
	roots := []string{root}
	for _, project := range known {
		if !vcs.SamePath(root, project) {
			roots = append(roots, project)
		}
	}
	return roots, nil
}
