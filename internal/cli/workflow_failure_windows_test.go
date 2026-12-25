//go:build windows

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/testkit"
	commandfixture "formal-gates/internal/engine/testkit/command"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

// The actual supervisor peer fails after its original acknowledgement. The
// common observer must retain the native cause and any accepted predecessor.
func TestWorkflowNativeFailureRetainsIssuedPredecessor(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, continued := range []bool{false, true} {
		name := "initial invocation"
		if continued {
			name = "accepted continuation"
		}
		t.Run(name, func(t *testing.T) {
			f, root, streams := workflowHostBoundaryFixture(t, true)
			if _, err := settings.EditConfiguration(root, os.Getenv("HOME"), "project", "parallel", nil, func(c *settings.Configuration) error {
				c.Execution["development"] = settings.ExecutionChoice{Provider: "devin"}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			run, err := f.Drive()
			if err != nil {
				t.Fatal(err)
			}
			action := ""
			for id, input := range run.ValidationInputs {
				if input.Handler == "engine.development.batch.v6" {
					action = id
					break
				}
			}
			if action == "" {
				t.Fatal("no original developer")
			}
			// Each owner reads the controller's native configuration as the production assembly does.
			open := func() (*app.Application, error) {
				dependencies := testDependencies()
				dependencies.NativeConfigRoot = harness.NativeConfigRoot
				return dependencies.Open(root, run.RunID)
			}
			base, err := open()
			if err != nil {
				t.Fatal(err)
			}
			// The controlling Codex call lends its sandbox to the cross-platform runner's commands.
			controller := host.Call{Provider: host.Codex, Session: os.Getenv("CODEX_THREAD_ID"), Turn: workflowHostBoundaryTurn, Sandbox: &host.Confinement{
				Argv: []string{filepath.Join(t.TempDir(), "codex.exe"), "sandbox", "--sandbox-state-json", `{"permissionProfile": {"type": "managed", "network": "restricted"}, "useMxc": false}`, "--"},
			}}
			issued, err := base.AdmitAndAdvance(context.Background(), app.Session{Caller: controller})
			if err != nil {
				t.Fatal(err)
			}
			var op workflow.ExecutionOperation
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			for _, candidate := range issued.Operations {
				if candidate.Kind != workflow.ExecutionStart {
					continue
				}
				if candidate.Parent != "" {
					t.Fatal("fixture lost independent runner", candidate.Ref)
				}
				fact, err := harness.PerformExecution(ctx, candidate, streams.Services)
				if err != nil {
					t.Fatal(err)
				}
				event, err := workflow.NewExecutionObservationEvent(fact)
				if err != nil {
					t.Fatal(err)
				}
				if _, _, err := base.Submit(event); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { stopNativeRunner(t, candidate, streams.Services) })
				if candidate.Material.ActionID == action {
					op = candidate
				}
			}
			if op.Ref.ExecutionID == "" || op.Provider != "devin" {
				t.Fatal("original runner was not claimed", issued.Blocked)
			}
			archiveNativeConsumer(t, root, op)
			material := readNativeConsumerFile(t, op.Material.Path)
			request := readNativeConsumerFile(t, filepath.Join(op.Directory, "native-request.json"))
			want := ""
			if continued {
				for {
					if _, err := os.Stat(filepath.Join(op.Directory, "identity.json")); err == nil {
						break
					}
					if ctx.Err() != nil {
						t.Fatal(ctx.Err())
					}
					time.Sleep(10 * time.Millisecond)
				}
				input, err := streams.Application.ExecutionContext(op.Directory)
				if err != nil {
					t.Fatal(err)
				}
				commands := make([]string, len(input.Validation.Development.Batch.Checks))
				for i := range commands {
					commands[i] = commandfixture.Shell("printf original", "[Console]::WriteLine('original')")
				}
				progress, _ := json.Marshal(worker.DevelopmentContinuation{Commands: commands, Summary: "Read the original command contract", RemainingWork: "Implement its required command behavior"})
				call, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "submit_semantics", "arguments": json.RawMessage(progress)}})
				var output, diagnostics bytes.Buffer
				if code := harness.NativeTools(op.Directory, bytes.NewReader(call), &output, &diagnostics, streams.Services); code != 0 {
					t.Fatal("original progress transport rejected", code, diagnostics.String())
				}
				var reply struct {
					Result struct{ IsError bool }
					Error  any
				}
				if err := json.Unmarshal(output.Bytes(), &reply); err != nil || reply.Error != nil || reply.Result.IsError {
					t.Fatal("original progress rejected", output.String(), err)
				}
				result := nativeConsumerState(t, base).Results[action]
				if result.Validation == nil || result.Validation.Status != "CONTINUE" {
					t.Fatal("original progress missing", result)
				}
				want = result.Digest
			}
			mustWriteCLI(t, filepath.Join(op.Directory, "release"), "complete original native failure\n")
			var ended workflow.ExecutionObservation
			for {
				observe := op
				observe.Kind = workflow.ExecutionObserve
				ended, err = harness.PerformExecution(ctx, observe, streams.Services)
				if err != nil {
					t.Fatal(err)
				}
				if ended.Kind == workflow.ExecutionEnded {
					break
				}
				if ctx.Err() != nil {
					t.Fatal(ctx.Err())
				}
				time.Sleep(10 * time.Millisecond)
			}
			if ended.Cause != workflow.ExecutionFailed || !strings.Contains(ended.Reason, "controlled native failure") {
				t.Fatal("original native cause lost", ended.Cause, ended.Reason)
			}
			event, err := workflow.NewExecutionObservationEvent(ended)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := base.AdmitAndAdvance(ctx, app.Session{ObserveOnly: true}, event); err != nil {
				t.Fatal(err)
			}
			before := nativeConsumerState(t, base)
			wrong := ended
			wrong.Ref.ExecutionID = "different-original-execution"
			wrong.EventID = "different-original-execution"
			bad, err := workflow.NewExecutionObservationEvent(wrong)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := base.Submit(bad); err == nil {
				t.Fatal("different execution accepted original failure")
			}
			if !reflect.DeepEqual(before, nativeConsumerState(t, base)) {
				t.Fatal("rejected execution changed authority")
			}
			failures := before.RecoverableResults[action]
			// The failure binds the predecessor its execution was issued with; progress
			// accepted during that execution stays the action's current result.
			if len(failures) != 1 || failures[0].SourceResult != op.SourceResult || failures[0].InterruptionReason != ended.Reason {
				t.Fatal("failure lost original predecessor or reason", failures, want)
			}
			canonical, err := definition.CanonicalJSON(ended)
			if err != nil {
				t.Fatal(err)
			}
			failureDigest := definition.Digest(canonical)
			if failures[0].PayloadDigest != failureDigest || before.Attempts[op.Ref.AttemptID].BusinessFailures != 0 {
				t.Fatal("native failure lost evidence or spent business budget", failureDigest)
			}
			if continued && before.Results[action].Digest != want {
				t.Fatal("native failure replaced accepted predecessor")
			}
			replay := func() error {
				owner, err := open()
				if err != nil {
					return err
				}
				_, err = owner.AdmitAndAdvance(context.Background(), app.Session{ObserveOnly: true}, event)
				return err
			}
			for range 2 {
				if err := replay(); err != nil {
					t.Fatal(err)
				}
			}
			completed := make(chan error, 2)
			for range 2 {
				go func() { completed <- replay() }()
			}
			for range 2 {
				if err := <-completed; err != nil {
					t.Fatal(err)
				}
			}
			after := nativeConsumerState(t, base)
			if !reflect.DeepEqual(before, after) {
				t.Fatal("repeated failure changed original persisted business facts")
			}
			if !bytes.Equal(material, readNativeConsumerFile(t, op.Material.Path)) || !bytes.Equal(request, readNativeConsumerFile(t, filepath.Join(op.Directory, "native-request.json"))) {
				t.Fatal("native failure rewrote original immutable input")
			}
		})
	}
}
