//go:build windows

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

func TestWorkflowParentConversationPreservesIndependentChildDispatch(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, provider := range []string{host.Codex, host.Devin} {
		t.Run(provider, func(t *testing.T) {
			assertParentConversationPreservesChildDispatch(t, provider)
		})
	}
}

func assertParentConversationPreservesChildDispatch(t *testing.T, provider string) {
	t.Helper()
	f, root, streams := workflowHostBoundaryFixture(t, false)
	if provider == host.Devin {
		if _, err := settings.EditConfiguration(root, os.Getenv("HOME"), "project", "parallel", nil, func(c *settings.Configuration) error {
			c.Execution["development"] = settings.ExecutionChoice{Provider: provider}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.Drive(); err != nil {
			t.Fatal(err)
		}
	}
	reviseWorkflowSliceDeliverables(t, f, root)
	parent, err := f.Show()
	if err != nil || len(parent.SliceChildren) != 2 {
		t.Fatal("parent did not retain the two independent children", parent.SliceChildren, err)
	}
	issued := map[string]workflow.WorkerMaterial{}
	children := make([]*app.Application, 0, len(parent.SliceChildren))
	for _, id := range parent.SliceChildren {
		child, err := streams.Application.Open(root, id)
		if err != nil {
			t.Fatal(err)
		}
		children = append(children, child)
		if requested, err := child.RequestWorkflowChoice(); err != nil {
			t.Fatal("child plan was not published", requested, err)
		}
		candidate, err := child.PrepareControl(app.ControlInput{Ask: 1, Choice: "approve", Reason: "The user confirmed this child's precise development plan."})
		if err != nil {
			t.Fatal(err)
		}
		if accepted, _, err := child.SubmitConversationControl(host.Call{}, candidate); err != nil || accepted.Status != "ACCEPTED" {
			t.Fatal("the user decision did not confirm the child's plan", accepted, err)
		}
		current, err := child.Drive()
		if err != nil || len(current.WorkerMaterials) != 1 {
			t.Fatal("the child did not issue one original development material", current.WorkerMaterials, err)
		}
		for _, material := range current.WorkerMaterials {
			issued[id] = material
		}
	}
	request, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	request.Event.Request.Adoption = nil
	accepted, pending, err := f.SubmitConversationControl(host.Call{}, request)
	if err != nil || accepted.Status != "ACCEPTED" || len(pending.PendingAsks) != 1 || pending.PendingAsks[0].Control != workflow.ControlAbort {
		t.Fatal("parent did not reach the original chat decision", pending.PendingAsks, accepted, err)
	}
	parentRequest := pending.PendingAsks[0].RequestID
	// Each drive returns at the parent's undecided Ask on its own.
	streams.Context = testWaitContext(t, t.Context())
	streams.owner = &app.OwnerBinding{Session: os.Getenv("CODEX_THREAD_ID")}
	caller := host.Call{Provider: host.Codex, Session: streams.owner.Session}
	if provider == host.Devin {
		caller = codexControllerCall(t, f, caller.Session)
		rollouts, err := filepath.Glob(filepath.Join(parent.Settings.Values.Native["codexConfigRoot"], "sessions", "*", "*", "*", "rollout-controller-"+caller.Session+"*.jsonl"))
		if err != nil || len(rollouts) != 1 {
			t.Fatal("the original controller call has no unique permission transcript", rollouts, err)
		}
		thread, err := host.ReadCodexThread(rollouts[0])
		if err != nil || thread.ID != caller.Session || len(thread.Turns) != 1 || thread.Turns[0].ID != caller.Turn {
			t.Fatal("the sandbox must come from the original controller turn", err)
		}
		cwd := url.URL{Scheme: "file", Path: "/" + filepath.ToSlash(root)}
		caller, err = host.ReadCall(mustJSON(t, map[string]any{
			"x-codex-turn-metadata":  map[string]string{"thread_id": caller.Session, "turn_id": caller.Turn},
			"itemId":                 caller.ItemID,
			"callId":                 caller.CallID,
			"codex/sandbox-state":    map[string]any{"permissionProfile": thread.Turns[0].PermissionProfile, "sandboxCwd": cwd.String(), "useMxc": false},
			"codex/sandbox-launcher": map[string]string{"codexExecutable": parent.Settings.Values.Native["codexExecutable"]},
		}), &caller.Source)
		if err != nil || caller.Sandbox == nil || caller.Sandbox.MissingLauncher() {
			t.Fatal("the controller did not lend its original sandbox", err)
		}
	}
	streams.nativeCall = &caller
	streams.nativeChildAvailable = func(provider string) bool {
		return provider == host.Codex
	}
	var mu sync.Mutex
	starts := map[string]int{}
	streams.nativeChild = func(callCtx context.Context, value any) (json.RawMessage, error) {
		input, ok := value.(workflow.ExecutionOperation)
		if !ok || input.Ref.Validate() != nil {
			t.Error("invalid original native operation")
			return nil, fmt.Errorf("invalid original native operation")
		}
		original, exists := issued[input.Ref.RunID]
		if provider != host.Codex || input.Provider != provider || callCtx.Err() != nil || !exists || input.Material != original || input.Parent != streams.owner.Session || input.Workspace == "" || input.Kind != workflow.ExecutionStart && input.Kind != workflow.ExecutionObserve {
			t.Errorf("parent Ask cancelled or changed an independent issued child: %+v context=%v", input, callCtx.Err())
		}
		mu.Lock()
		defer mu.Unlock()
		if input.Kind == workflow.ExecutionStart {
			starts[input.Ref.RunID]++
		}

		return nil, fmt.Errorf("controlled native peer retained the unresolved start of %s", input.Material.ActionID)
	}
	streams.nativeForm = func(any) error {
		return fmt.Errorf("a parent's chat choice opened a user window")
	}
	wantParent, wantNativeStarts := streams.owner.Session, 1
	if provider == host.Devin {
		wantParent, wantNativeStarts = "", 0
	}
	originals := map[string]workflow.ExecutionOperation{}
	requests := map[string][]byte{}
	for range 3 {
		reopened, err := streams.Application.Open(root, pending.RunID)
		if err != nil {
			t.Fatal(err)
		}
		current, err := consumeWorkflow(streams, reopened, root, pending.RunID)
		if err != nil || current.Boundary != workflowAsk || len(current.Run.PendingAsks) != 1 || current.Run.PendingAsks[0].RequestID != parentRequest {
			t.Fatal("parent drive did not preserve its undecided chat control", current.Boundary, current.Run.PendingAsks, err)
		}
		for _, child := range children {
			operations, err := nativeConsumerOperations(child)
			if err != nil || len(operations) != 1 {
				t.Fatal("parent chat did not leave one signed execution per child", operations, current.Blocked, err)
			}
			op := operations[0]
			id := op.Ref.RunID
			if op.Ref.Validate() != nil || op.Provider != provider || op.Parent != wantParent || op.Material != issued[id] || op.Workspace == "" {
				t.Fatal("a child did not sign its original development request for the configured executor", op.Ref, op.Provider, op.Parent)
			}
			body := readNativeConsumerFile(t, filepath.Join(op.Directory, "native-request.json"))
			if original, known := originals[id]; known {
				if op.Ref != original.Ref || op.RequestDigest != original.RequestDigest || op.Directory != original.Directory || !bytes.Equal(body, requests[id]) {
					t.Fatal("parent chat reentry replaced an original child request", op.Ref)
				}
			} else {
				originals[id], requests[id] = op, body
			}
			mu.Lock()
			count := starts[id]
			mu.Unlock()
			if count != wantNativeStarts {
				t.Fatalf("native child %s has %d starts, want %d", id, count, wantNativeStarts)
			}
			if provider == host.Devin {
				var request struct {
					Provider string
					Binding  struct {
						Grant host.ExecutionGrant `json:"execution_grant"`
					}
				}
				if err := json.Unmarshal(body, &request); err != nil {
					t.Fatal(err)
				}
				grant := request.Binding.Grant
				if request.Provider != provider || grant.Method != host.GrantConfinement || !grant.Controller.Unconfined() ||
					grant.Controller.Escalation != host.EscalationAsk || !grant.Confinement.Equal(caller.Sandbox) || grant.Executor != nil || grant.Handoff != nil {
					t.Fatal("the signed Devin request lost its original Codex sandbox or changed authority", request)
				}
				workflowBoundarySingleLaunch(t, root, op)
				if !harness.NativeJobAlive(op.Directory) {
					t.Fatal("parent chat waiting stopped an independent original supervisor", op.Ref)
				}
			}
		}
	}
}
