//go:build windows

package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/persistence"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/harness"
	"formal-gates/internal/lifecycle"
	"formal-gates/internal/settings"
)

// A protocol peer terminates a real supervisor invocation without a semantic
// submission. The public failure consumer must retain the issued predecessor.
func TestWorkflowNativeFailureRetainsIssuedPredecessor(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, continued := range []bool{false, true} {
		name := "initial-invocation"
		if continued {
			name = "accepted-continuation"
		}
		t.Run(name, func(t *testing.T) {
			f, root, _ := workflowHostBoundaryFixture(t, true)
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
			var ref facade.WorkerMaterial
			var original worker.Material
			for id, input := range run.ValidationInputs {
				if input.Handler == "engine.development.batch.v6" {
					ref = run.WorkerMaterials[id]
					break
				}
			}
			if ref.Path == "" {
				t.Fatal("no original developer")
			}
			if err := readJSONFileInto(ref.Path, &original); err != nil {
				t.Fatal(err)
			}
			if original.Input.Provider != "devin" {
				t.Fatal("fixture execution selection was not preserved")
			}
			initial := ref
			if continued {
				request, _, directory, _, err := f.WorkerExecutionRequest(ref, "")
				if err != nil {
					t.Fatal(err)
				}
				identity := "boundary-native"
				transcript := filepath.Join(t.TempDir(), "usage.jsonl")
				usage := []byte(`{"type":"assistant","uuid":"zero-usage","message":{"usage":{"input_tokens":0,"output_tokens":0,"cache_read_input_tokens":0}}}` + "\n")
				mustWriteCLI(t, transcript, string(usage))
				for name, value := range map[string]any{"native-request.json": request, "source.json": map[string]any{"provider": "devin", "identity": identity, "transcript": transcript, "sha256": fmt.Sprintf("%x", sha256.Sum256(usage))}} {
					body, err := json.Marshal(value)
					if err != nil {
						t.Fatal(err)
					}
					mustWriteCLI(t, filepath.Join(directory, name), string(body))
				}
				spawn, err := protocol.NewSpawnReceiptEvent("progress-spawn", ref.ActionID, "devin", identity, protocol.SpawnStatusSpawned)
				if err != nil {
					t.Fatal(err)
				}
				if _, _, err := f.Submit(spawn); err != nil {
					t.Fatal(err)
				}
				if err := lifecycle.ObserveNativeCompletion(root, run.RunID, ref.ActionID, "devin", identity); err != nil {
					t.Fatal(err)
				}
				event := protocol.Event{ID: "original-progress", Kind: protocol.KindWorkerResult, Result: &protocol.WorkerResultPayload{ActionID: ref.ActionID, Provider: "devin", Outcome: protocol.OutcomePass, PayloadDigest: "original-progress-proof", Validation: &protocol.ValidationResult{Binding: original.Input.Validation.Binding, Status: "CONTINUE", Development: &protocol.DevelopmentEvidence{Summary: "Read the original command contract", RemainingWork: "Implement its required command behavior"}}}}
				if accepted, _, err := f.Submit(event); err != nil || accepted.Status != "ACCEPTED" {
					t.Fatal("original progress rejected", accepted, err)
				}
				run, err = f.Drive()
				if err != nil {
					t.Fatal(err)
				}
				ref = run.WorkerMaterials[ref.ActionID]
				if err := readJSONFileInto(ref.Path, &original); err != nil {
					t.Fatal(err)
				}
				if original.Input.Validation.Development.Result == nil || original.Input.Validation.Development.Result.PayloadDigest != "original-progress-proof" {
					t.Fatal("continuation did not freeze its accepted predecessor")
				}
			}
			var resume protocol.HostActionIntent
			for _, intent := range run.AdapterIntents {
				if intent.Resume != nil && intent.Resume.WorkerActionID == ref.ActionID {
					resume = intent
					break
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			request, directory, selected, finished, err := startWorkflowWorker(ctx, ctx, f, ref, resume)
			if err != nil || selected != ref {
				t.Fatal("original native failure invocation could not start", err)
			}
			mustWriteCLI(t, filepath.Join(directory, "release"), "complete original native failure\n")
			if finished != nil {
				select {
				case <-finished:
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			_, digest, identity, err := harness.NativeFailureEvidence("devin", directory)
			if err != nil || digest == "" || identity != "boundary-native" {
				t.Fatal("native failure lost its verified original source", identity, err)
			}
			want := ""
			if continued {
				want = original.Input.Validation.Development.Result.Digest
			}
			requestBody, err := os.ReadFile(filepath.Join(directory, "native-request.json"))
			if err != nil {
				t.Fatal(err)
			}
			stateDirectory := filepath.Join(root, facade.EngineNamespace, run.RunID)
			var start facade.StartRequest
			if err := readJSONFileInto(filepath.Join(stateDirectory, "request.json"), &start); err != nil {
				t.Fatal(err)
			}
			store, err := persistence.NewStore(stateDirectory, persistence.Config{PackageDigest: start.PackageDigest, DefinitionSource: start.DefinitionSource, InstalledTargetIdentity: start.InstalledTargetIdentity})
			if err != nil {
				t.Fatal(err)
			}
			if err := f.ObserveWorkerStart(ref, directory, harness.NativeStartEvidence); err != nil {
				t.Fatal(err)
			}
			before, err := store.Load()
			if err != nil {
				t.Fatal(err)
			}
			wrong := ref
			wrong.Digest = "sha256:" + strings.Repeat("0", 64)
			invalid := []facade.WorkerMaterial{wrong}
			if continued {
				invalid = append(invalid, initial)
			}
			for _, material := range invalid {
				if err := acceptWorkflowFailure(f, material, resume, directory, request); err == nil {
					t.Fatal("different or stale original material proof was accepted")
				}
				unchanged, err := store.Load()
				if err != nil || !bytes.Equal(before.Content, unchanged.Content) || before.Revision != unchanged.Revision {
					t.Fatal("rejected material changed the authoritative state", err)
				}
			}
			var first protocol.WorkerResult
			var acceptedState []byte
			for iteration := range 2 {
				owner, err := facade.Open(root, run.RunID)
				if err != nil {
					t.Fatal(err)
				}
				if err := acceptWorkflowFailure(owner, ref, resume, directory, request); err != nil {
					t.Fatal("original completed failure was not accepted", err)
				}
				snapshot, err := store.Load()
				if err != nil {
					t.Fatal(err)
				}
				var state protocol.State
				if err := json.Unmarshal(snapshot.Content, &state); err != nil {
					t.Fatal(err)
				}
				failures := state.RecoverableResults[ref.ActionID]
				if len(failures) != 1 || failures[0].PayloadDigest != digest || failures[0].SourceResult != want || failures[0].InterruptionReason != "controlled native failure" {
					t.Fatal("failure lost original predecessor or evidence", failures)
				}
				if iteration == 0 {
					first = failures[0]
					acceptedState = append([]byte(nil), snapshot.Content...)
				} else if !reflect.DeepEqual(first, failures[0]) {
					t.Fatal("reopen replaced original failure receipt")
				}
				if iteration > 0 && !bytes.Equal(acceptedState, snapshot.Content) {
					t.Fatal("repeated failure changed persisted business facts")
				}
				if continued && state.Results[ref.ActionID].Digest != want {
					t.Fatal("failure replaced its predecessor")
				}
				current, err := os.ReadFile(filepath.Join(directory, "native-request.json"))
				if err != nil || !bytes.Equal(current, requestBody) {
					t.Fatal("failure rewrote original invocation", err)
				}
			}
			completed := make(chan error, 2)
			for range 2 {
				go func() {
					owner, err := facade.Open(root, run.RunID)
					if err == nil {
						err = acceptWorkflowFailure(owner, ref, resume, directory, request)
					}
					completed <- err
				}()
			}
			for range 2 {
				if err := <-completed; err != nil {
					t.Fatal("concurrent failure replay did not reuse original receipt", err)
				}
			}
			replayed, err := store.Load()
			if err != nil || !bytes.Equal(acceptedState, replayed.Content) {
				t.Fatal("concurrent replay changed persisted business facts", err)
			}
		})
	}
}
