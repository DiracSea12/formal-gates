package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
)

// Issued material is observed by its own identity after later confirmation.
// Formal requirement bytes follow the issued revision; other committed input
// artifacts remain owned by their native source.
func TestWorkspaceMaterialUsesIssuedIdentityAndPreservesNativeContent(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, committed := range []bool{false, true} {
		name := "untracked"
		if committed {
			name = "committed"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			base := snapshotRepoCommits(t, root)[0]
			runner := vcs.ExecRunner{}
			if !committed {
				if _, err := runner.Run(root, "git", "rm", "--cached", "requirements.md"); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte(".gates/\nrequirements.md\n"), 0600); err != nil {
					t.Fatal(err)
				}
				if _, err := runner.Run(root, "git", "add", ".gitignore"); err != nil {
					t.Fatal(err)
				}
				if _, err := runner.Run(root, "git", "commit", "-m", "project without committed material"); err != nil {
					t.Fatal(err)
				}
			}
			d := nativeMasterAt(t, root, base, nil)
			passPreDevelopmentReviews(t, d, commandPlan())

			source, err := d.f.vcs.Resolve()
			if err != nil {
				t.Fatal(err)
			}
			workspace := filepath.Join(t.TempDir(), "authoring")
			if err := d.f.vcs.AddWorktree(workspace, source); err != nil {
				t.Fatal(err)
			}
			original := workflow.WorkspaceParameters{RequirementRevision: d.revision, Resource: workflow.NativeResource{Path: workspace, Source: source, Role: "development"}}
			invoked := false
			complete, err := d.f.injectRequirements(driverState(t, d), original, true, &invoked)
			if err != nil || !complete || invoked == committed {
				t.Fatal("initial material was not established honestly", complete, invoked, err)
			}
			currentDocument := validationDocument + "\n"
			priorPlan := driverState(t, d).ReadinessProposal()
			confirmValidationDocument(d, "", nil, currentDocument, false)
			refreshValidationPlan(d, priorPlan)
			d.revision = driverState(t, d).RequirementRevision()
			d.reopen()
			state := driverState(t, d)
			if state.Validation.Document.Content != currentDocument || state.Validation.Document.ContentDigest != strings.TrimPrefix(d.revision, "sha256:") {
				t.Fatal("reopen lost normalized full confirmation")
			}
			invoked = false
			complete, err = d.f.injectRequirements(state, original, false, &invoked)
			if err != nil || !complete || invoked {
				t.Fatal("lost response observation reused later material", complete, invoked, err)
			}
			body, err := os.ReadFile(filepath.Join(workspace, "requirements.md"))
			if err != nil || string(body) != validationDocument {
				t.Fatal("old action changed its native material", err)
			}
			fresh := filepath.Join(t.TempDir(), "current")
			if err := d.f.vcs.AddWorktree(fresh, source); err != nil {
				t.Fatal(err)
			}
			current := workflow.WorkspaceParameters{RequirementRevision: d.revision, Generation: state.Validation.Generation, Resource: workflow.NativeResource{Path: fresh, Source: source, Role: "candidate"}}
			invoked = false
			complete, err = d.f.injectRequirements(state, current, false, &invoked)
			if err != nil || complete || invoked {
				t.Fatal("observation accepted missing issued material or performed a write", complete, invoked, err)
			}
			complete, err = d.f.injectRequirements(state, current, true, &invoked)
			if err != nil || !complete || !invoked {
				t.Fatal("current producer lost its exact issued requirement", complete, invoked, err)
			}
			want := currentDocument
			body, err = os.ReadFile(filepath.Join(fresh, "requirements.md"))
			if err != nil || string(body) != want {
				t.Fatal("current/native material bytes differ", err)
			}
			invoked = false
			complete, err = d.f.injectRequirements(state, current, false, &invoked)
			if err != nil || !complete || invoked {
				t.Fatal("completed producer was replayed", complete, invoked, err)
			}
			for _, role := range []string{"check", "repair-verification", "blackbox-execution", "whitebox-execution", "merge-execution", "gate", "merge", "repair-integration", "child-target"} {
				checkRoot := filepath.Join(t.TempDir(), role)
				if err := d.f.vcs.AddWorktree(checkRoot, source); err != nil {
					t.Fatal(err)
				}
				check := workflow.WorkspaceParameters{RequirementRevision: d.revision, Generation: state.Validation.Generation, Resource: workflow.NativeResource{Path: checkRoot, Source: source, Role: role}}
				for _, mayWrite := range []bool{false, true} {
					invoked = false
					complete, err = d.f.injectRequirements(state, check, mayWrite, &invoked)
					if err != nil || !complete || invoked {
						t.Fatalf("%s changed its immutable check source: complete=%t invoked=%t error=%v", role, complete, invoked, err)
					}
					body, err = os.ReadFile(filepath.Join(checkRoot, "requirements.md"))
					if committed && (err != nil || string(body) != validationDocument) || !committed && !os.IsNotExist(err) {
						t.Fatalf("%s did not retain its exact native source material: %q %v", role, body, err)
					}
					native := d.f.vcs.At(checkRoot, check.Resource.Handle)
					head, err := native.Resolve()
					if err != nil || head != source {
						t.Fatalf("%s changed its original source HEAD: %s %v", role, head, err)
					}
					if err := native.VerifyReady(); err != nil {
						t.Fatalf("%s changed its copied source bytes: %v", role, err)
					}
				}
			}
			if !committed {
				if err := os.Remove(filepath.Join(workspace, "requirements.md")); err != nil {
					t.Fatal(err)
				}
				complete, err = d.f.injectRequirements(state, original, false, &invoked)
				if err != nil || complete || invoked {
					t.Fatal("stale incomplete action borrowed current material", complete, invoked, err)
				}
				if _, err := os.Stat(filepath.Join(workspace, "requirements.md")); !os.IsNotExist(err) {
					t.Fatal("stale observation recreated material", err)
				}
			}
		})
	}
}

// Native workspace receipts retain the confirmed context and protect product bytes.
func TestBlackboxWorkspaceReceiptPreservesConfirmedContext(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, committed := range []bool{false, true} {
		name := "untracked"
		if committed {
			name = "committed"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			base := snapshotRepoCommits(t, root)[0]
			if !committed {
				runner := vcs.ExecRunner{}
				if _, err := runner.Run(root, "git", "rm", "--cached", "requirements.md"); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte(".gates/\nrequirements.md\n"), 0600); err != nil {
					t.Fatal(err)
				}
				if _, err := runner.Run(root, "git", "add", ".gitignore"); err != nil {
					t.Fatal(err)
				}
				if _, err := runner.Run(root, "git", "commit", "-m", "project without committed material"); err != nil {
					t.Fatal(err)
				}
				var err error
				base, err = vcs.New(root, nil).Resolve()
				if err != nil {
					t.Fatal(err)
				}
			}
			d := nativeMasterAt(t, root, base, nil)
			passPreDevelopmentReviews(t, d, commandPlan())
			document := validationDocument + "\n"
			priorPlan := driverState(t, d).ReadinessProposal()
			confirmValidationDocument(d, "", nil, document, false)
			refreshValidationPlan(d, priorPlan)
			d.revision = driverState(t, d).RequirementRevision()

			d.confirmRoute(routeDecisionForGates([]string{"blackbox", "quality"}))
			d.drive()
			design, input := d.action("engine.qa.design.v6")
			state := driverState(t, d)
			resource := state.NativeResources[input.Binding.WorkspaceID]
			if resource.ID != input.Binding.WorkspaceID || resource.Owner != state.RunID || resource.Role != "blackbox-design" || resource.Path == "" || resource.Path == root || resource.Source != base || resource.Identity != base || resource.Status != "READY" || resource.Ref == "" || state.QAWorktree(d.f.definition) != resource.Path {
				t.Fatalf("native design resource: %+v", resource)
			}
			if state.Validation.Document.Content != document || state.Validation.Document.ContentDigest != strings.TrimPrefix(d.revision, "sha256:") || state.RequirementRevision() != d.revision || !reflect.DeepEqual(input.RequirementDocument, &state.Validation.Document) {
				t.Fatal("native design lost full current confirmation")
			}
			inputs := state.WorkerInputs(d.f.definition)
			if len(inputs) != len(d.run.PendingActions) || inputs[design].Validation == nil {
				t.Fatal("pending roles lack their original worker inputs")
			}
			for id, worker := range inputs {
				if !reflect.DeepEqual(worker.RequirementDocument, state.Validation.Document) || worker.Validation == nil || !reflect.DeepEqual(d.run.ValidationInputs[id].RequirementDocument, &state.Validation.Document) {
					t.Fatalf("role %s lost current context", worker.Handler)
				}
				if worker.Validation.RequirementDocument != nil {
					t.Fatalf("role %s received a redundant copy of the confirmed document", worker.Handler)
				}
			}
			var intent workflow.HostActionIntent
			var receipt workflow.HostActionReceipt
			for id, effect := range state.ReconciledEffects {
				if effect.Intent == nil || effect.Intent.Adapter == nil || effect.Intent.Adapter.Operation != "op.workspace" {
					continue
				}
				var params workflow.WorkspaceParameters
				if err := decodeNativeParams(*effect.Intent, &params); err != nil {
					t.Fatal(err)
				}
				if params.Resource.ID != resource.ID {
					continue
				}
				intent, receipt = *effect.Intent, state.HostActionReceipts[id]
				expected := params.Resource
				expected.Identity, expected.Status = expected.Source, "READY"
				if params.Task == nil || *params.Task != state.PendingActions()[design].Task || params.RequirementRevision != d.revision || params.Generation != state.Validation.Generation || params.RouteScope == "" || expected != resource {
					t.Fatalf("signed design input: %+v", params)
				}
			}
			if intent.ActionID == "" || receipt.ActionID != intent.ActionID || receipt.AdapterOperation != "op.workspace" || receipt.Provider != state.RunProvider || receipt.Correlation != intent.Correlation || receipt.PayloadDigest != intent.PayloadDigest || receipt.Status != workflow.HostActionStatusExecuted || receipt.AdapterEvidence == nil {
				t.Fatalf("native design receipt: %+v", receipt)
			}
			var evidence workflow.WorkspaceEvidence
			raw, err := json.Marshal(receipt.AdapterEvidence.Values)
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(raw, &evidence); err != nil {
				t.Fatal(err)
			}
			tree, err := d.f.vcs.TreeDigest(base)
			if err != nil {
				t.Fatal(err)
			}
			if evidence.ParametersDigest != intent.PayloadDigest || evidence.Resource != resource || evidence.SourceDigest != tree || evidence.Digest != tree {
				t.Fatalf("native design proof: %+v", evidence)
			}
			want := document
			body, err := os.ReadFile(filepath.Join(resource.Path, "requirements.md"))
			if err != nil || string(body) != want || RequirementContentRevision(body) != RequirementContentRevision([]byte(want)) {
				t.Fatal("native design material differs from its exact protected bytes", err)
			}
			if head, err := d.f.vcs.At(resource.Path, resource.Handle).Resolve(); err != nil || head != resource.Source {
				t.Fatalf("native design source: %s %v", head, err)
			}
			d.reopen()
			state = driverState(t, d)
			if state.QAWorktree(d.f.definition) != resource.Path || state.RequirementRevision() != d.revision || state.NativeResources[resource.ID] != resource || !reflect.DeepEqual(state.HostActionReceipts[receipt.ActionID], receipt) || !reflect.DeepEqual(&state.Validation.Document, input.RequirementDocument) || !reflect.DeepEqual(state.WorkerInputs(d.f.definition), inputs) || !reflect.DeepEqual(d.run.ValidationInputs[design], input) {
				t.Fatal("reopen lost receipt, source, projection or complete confirmed inputs")
			}
			event, err := workflow.NewAdapterHostActionReceiptEvent(workflow.EventID("native:"+receipt.ActionID), receipt.ActionID, receipt.AdapterOperation, receipt.Provider, receipt.Correlation, receipt.PayloadDigest, receipt.Status, receipt.FailureClass, receipt.Reason, receipt.AdapterEvidence.Values)
			if err != nil {
				t.Fatal(err)
			}
			before := installationFiles(t, d.f.stateDir)
			nativeBefore := installationFiles(t, resource.Path)
			worktrees, err := d.f.vcs.Worktrees()
			if err != nil {
				t.Fatal(err)
			}
			ref, err := d.f.vcs.Ref(resource.Ref)
			if err != nil || ref != resource.Source {
				t.Fatalf("native design ref: %s %v", ref, err)
			}
			if _, _, err := d.f.Submit(event); err != nil {
				t.Fatal(err)
			}
			if progress, err := d.f.completeNativeIntent(driverState(t, d), intent, false); err != nil || progress {
				t.Fatalf("accepted receipt was observed again: %t %v", progress, err)
			}
			afterWorktrees, err := d.f.vcs.Worktrees()
			if err != nil {
				t.Fatal(err)
			}
			afterRef, err := d.f.vcs.Ref(resource.Ref)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(before, installationFiles(t, d.f.stateDir)) || !reflect.DeepEqual(nativeBefore, installationFiles(t, resource.Path)) || !reflect.DeepEqual(worktrees, afterWorktrees) || ref != afterRef {
				t.Fatal("original receipt replay changed state, native bytes, worktrees or ref")
			}
		})
	}
}

// A selected source artifact is a product file rather than the formal requirement.
// Its committed development value is not replaced by the intake's original bytes.
func TestWorkspaceMaterialPreservesCommittedSourceArtifact(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	root := t.TempDir()
	base := snapshotRepoCommits(t, root)[0]
	d := nativeMasterAt(t, root, base, nil)
	passPreDevelopmentReviews(t, d, commandPlan())
	intake, err := prepareIdentifiedIntake(t, root, "requirements.md", "", []string{"app.go"}, true)
	if err != nil {
		t.Fatal(err)
	}
	state := driverState(t, d)
	state.IntakeConfirmationReceipt = &intake.IntakeCandidate
	workspace := filepath.Join(t.TempDir(), "development")
	if err := d.f.vcs.AddWorktree(workspace, base); err != nil {
		t.Fatal(err)
	}
	native := d.f.vcs.At(workspace, vcs.WorkspaceHandle{})
	body := []byte("package main // native implementation\nfunc main() {}\n")
	if err := os.WriteFile(filepath.Join(workspace, "app.go"), body, 0600); err != nil {
		t.Fatal(err)
	}
	if err := native.Track([]string{"app.go"}); err != nil {
		t.Fatal(err)
	}
	if err := native.Commit("native implementation", "HEAD"); err != nil {
		t.Fatal(err)
	}
	head, err := native.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	input := workflow.WorkspaceParameters{RequirementRevision: d.revision, Resource: workflow.NativeResource{Path: workspace, Source: base, Role: "development"}}
	invoked := false
	complete, err := d.f.injectRequirements(state, input, false, &invoked)
	if err != nil || !complete || invoked {
		t.Fatalf("source artifact observation: %t %t %v", complete, invoked, err)
	}
	actual, err := os.ReadFile(filepath.Join(workspace, "app.go"))
	if err != nil || string(actual) != string(body) {
		t.Fatalf("committed source artifact was replaced: %q %v", actual, err)
	}
	if after, err := native.Resolve(); err != nil || after != head {
		t.Fatalf("source artifact observation moved its identity: %s %v", after, err)
	}
}
