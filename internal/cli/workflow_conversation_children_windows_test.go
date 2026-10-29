//go:build windows

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
)

func TestWorkflowParentConversationPreservesIndependentChildDispatch(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	f, root, streams := workflowHostBoundaryFixture(t, false)
	parent, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	issued := map[string]facade.WorkerMaterial{}
	for _, id := range parent.SliceChildren {
		child, err := facade.Open(root, id)
		if err != nil {
			t.Fatal(err)
		}
		if requested, err := child.RequestWorkflowChoice(); err != nil || !requested {
			t.Fatal("child plan was not published", requested, err)
		}
		candidate, err := child.PrepareControl(facade.ControlInput{Ask: 1, Choice: "approve", Reason: "The user confirmed this child's precise development plan."})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := child.SubmitConversationControl(candidate); err != nil {
			t.Fatal(err)
		}
		current, err := child.Drive()
		if err != nil {
			t.Fatal(err)
		}
		for _, material := range current.WorkerMaterials {
			issued[material.ActionID] = material
		}
	}
	request, err := f.PrepareControl(facade.ControlInput{Request: protocol.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	_, pending, err := f.SubmitConversationControl(request)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	streams.Context = ctx
	streams.owner = &facade.OwnerBinding{Session: os.Getenv("CODEX_THREAD_ID")}
	streams.nativeChildAvailable = func(provider string) bool { return provider == host.Codex }
	var mu sync.Mutex
	starts := map[string]int{}
	streams.nativeChild = func(callCtx context.Context, value any) (json.RawMessage, error) {
		var input struct {
			Operation, Prompt, Workspace string
			Reference                    host.Invocation
			Material                     facade.WorkerMaterial
		}
		body, err := json.Marshal(value)
		if err != nil || json.Unmarshal(body, &input) != nil {
			return nil, fmt.Errorf("invalid native child request: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		original, exists := issued[input.Material.ActionID]
		if callCtx.Err() != nil || input.Operation != "start" || !exists || input.Material != original || input.Reference.Parent != streams.owner.Session || input.Workspace == "" || input.Prompt != facade.HostWorkerDispatchPrompt(original, "") {
			t.Errorf("parent Ask cancelled or changed an independent issued child: %+v context=%v", input, callCtx.Err())
		}
		starts[input.Material.ActionID]++
		return nil, fmt.Errorf("controlled native peer retained the unresolved start of %s", input.Material.ActionID)
	}
	streams.nativeForm = func(any) error { return fmt.Errorf("a parent's chat choice opened a user window") }
	result, err := consumeWorkflow(streams, f, root, pending.RunID)
	if err != nil || result.Boundary != "ASK" || len(starts) != len(parent.SliceChildren) {
		t.Fatal("parent chat decision blocked independent child dispatch", result.Boundary, starts, err)
	}
	var supervisors []string
	requests := map[string]string{}
	allIssued := map[string]facade.WorkerMaterial{}
	for action, material := range issued {
		allIssued[action] = material
	}
	for action, material := range result.Run.WorkerMaterials {
		allIssued[action] = material
	}
	for _, child := range result.Children {
		for action, material := range child.Run.WorkerMaterials {
			allIssued[action] = material
		}
	}
	for _, material := range allIssued {
		directory := facade.WorkerExecutionDirectory(material, "")
		body, err := os.ReadFile(filepath.Join(directory, "native-request.json"))
		if err != nil {
			t.Fatal("the independent original request was not started", material.ActionID, err)
		}
		requests[directory] = string(body)
		var native struct{ Provider string }
		if err := json.Unmarshal(body, &native); err != nil {
			t.Fatal(err)
		}
		if native.Provider != "codex" {
			supervisors = append(supervisors, directory)
			t.Cleanup(func() { _ = harness.StopNativeJob(directory) })
			deadline := time.Now().Add(5 * time.Second)
			for !harness.NativeJobAlive(directory) {
				if time.Now().After(deadline) {
					t.Fatal("the independent supervisor did not start", directory)
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
	}
	if len(supervisors) == 0 {
		t.Fatal("the parent's chat Ask prevented all independent supervisor starts")
	}
	for range 2 {
		reopened, err := facade.Open(root, pending.RunID)
		if err != nil {
			t.Fatal(err)
		}
		current, err := consumeWorkflow(streams, reopened, root, pending.RunID)
		if err != nil || current.Boundary != "ASK" || len(current.Run.PendingAsks) != 1 || current.Run.PendingAsks[0].RequestID != pending.PendingAsks[0].RequestID {
			t.Fatal("parent reentry changed its undecided control", current.Boundary, err)
		}
		for action, count := range starts {
			if count != 1 {
				t.Fatal("parent chat reentry repeated a native child creation", action, count)
			}
		}
		for directory, original := range requests {
			body, err := os.ReadFile(filepath.Join(directory, "native-request.json"))
			if err != nil || string(body) != original {
				t.Fatal("parent chat reentry replaced an original child request", directory, err)
			}
		}
		calls, err := os.ReadFile(filepath.Join(root, "supervisor-calls"))
		if err != nil {
			t.Fatal(err)
		}
		for _, directory := range supervisors {
			if !harness.NativeJobAlive(directory) || strings.Count(string(calls), "harness|supervise|"+directory+"\n") != 1 {
				t.Fatal("parent chat waiting stopped or repeated an independent original supervisor", directory, string(calls))
			}
		}
	}
}
