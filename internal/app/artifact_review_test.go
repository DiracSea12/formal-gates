package app

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
)

// An existing external test requires an independent semantic judgment before
// its isolated artifact can affect the final candidate or production view.
func TestExistingTestArtifactRequiresBoundIndependentReview(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	python := nativePython(t)
	for _, judgment := range []string{"test", "production", "unknown"} {
		t.Run(judgment, func(t *testing.T) {
			// Python bytecode output must fit the native path limit in isolated worktrees.
			root, err := os.MkdirTemp("", "fg-artifact-")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := os.RemoveAll(root); err != nil {
					t.Error(err)
				}
			})
			git := func(dir string, args ...string) string {
				t.Helper()
				args = append([]string{"-c", "author.name=External Project", "-c", "author.email=external@example.invalid", "-c", "committer.name=External Project", "-c", "committer.email=external@example.invalid"}, args...)
				out, err := (vcs.ExecRunner{}).RunRaw(dir, "git", nil, args...)
				if err != nil {
					t.Fatalf("git %v: %v\n%s", args, err, out)
				}
				return strings.TrimSpace(string(out))
			}
			write := func(dir, path, body string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, path), []byte(body), 0644); err != nil {
					t.Fatal(err)
				}
			}
			git(root, "init", "-q")
			git(root, "config", "user.name", "External Project")
			git(root, "config", "user.email", "external@example.invalid")
			write(root, ".gitignore", ".gates/\n__pycache__/\n")
			write(root, "requirements.md", validationDocument)
			write(root, "app.py", "def valid(value):\n    return bool(value)\n")
			originalTest := "import unittest\nfrom app import valid\nclass TestApp(unittest.TestCase):\n    def test_valid(self):\n        self.assertTrue(valid('ok'))\n"
			write(root, "test_app.py", originalTest)
			write(root, "runtime.json", "enabled")
			git(root, "add", "--all")
			git(root, "commit", "-qm", "External source")
			base := git(root, "rev-parse", "HEAD")
			plan := commandPlan()
			plan.Batches[0].Artifacts = []string{"app.py", "rules.py", "test_rules.py"}
			plan.Batches[0].Checks[0].Command = strconv.Quote(python) + " -m compileall -q ."
			plan.Batches[0].Checks[1].Command = strconv.Quote(python) + " -m unittest discover -v"
			d := plannedValidationDriverAtVCS(t, root, fixtureProvider, nil, base, nil, plan, "whitebox", "quality")
			dev, di := d.action("engine.development.batch.v6")
			if di.Workspace == nil {
				t.Fatal("development lacks signed workspace")
			}
			write(di.Workspace.Path, "rules.py", "def text(value):\n    return isinstance(value, str)\n")
			write(di.Workspace.Path, "test_rules.py", "import unittest\nfrom rules import text\nclass TestRules(unittest.TestCase):\n    def test_text(self):\n        self.assertTrue(text('ok'))\n")
			write(di.Workspace.Path, "app.py", "from rules import text\ndef valid(value):\n    return text(value) and bool(value)\n")
			developed := []string{"app.py", "rules.py", "test_rules.py"}
			d.business(dev, workflow.ValidationResult{Binding: di.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Completion: commandCompletion(), Paths: developed, Summary: "validate strings"}})
			d.drive()
			design, in := d.action("engine.qa.design.v6")
			if in.Workspace == nil || in.Workspace.Role != "whitebox-authoring" {
				t.Fatalf("wrong authoring input: %+v", in.Workspace)
			}
			m := in.Manifest
			for _, item := range []struct{ id, scenario string }{{"valid", "SUCCESS"}, {"invalid", "FAILURE"}} {
				m.Cases = append(m.Cases, qa.AcceptanceCase{CaseID: item.id, Scenario: item.scenario, TestRef: "test_app.py::TestApp.test_" + item.id, Operations: []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{python, "-m", "unittest", "test_app.TestApp.test_" + item.id}}}, Oracle: "actual public predicate matches " + item.id})
				m.Edges = append(m.Edges, qa.CoverageEdge{SourceID: "REQ-001", PointID: "AC-001", CaseID: item.id})
			}
			reviewedTest := originalTest + "    def test_invalid(self):\n        self.assertFalse(valid(''))\n"
			write(in.Workspace.Path, "test_app.py", reviewedTest)
			paths := []string{"test_app.py"}
			// A case may name the developer's files that it uses.
			m.Cases[0].Files = []string{"rules.py", "test_rules.py"}
			if judgment != "test" {
				material := "runtime.json"
				body := "disabled"
				if judgment == "production" {
					material = "app.py"
					body = "def valid(value):\n    return False\n"
				}
				write(in.Workspace.Path, material, body)
				paths = append(paths, material)
				m.Cases[0].Files = []string{material}
			}
			d.business(design, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Manifest: &m, Development: &workflow.DevelopmentEvidence{Paths: paths}})
			d.drive()
			reviewID, ri := d.action("engine.qa.review.rationale.v2")
			if ri.ReviewArtifact == nil || ri.ReviewArtifact.Identity != ri.Binding.Candidate || ri.ReviewBase != driverState(t, d).DevelopmentSnapshot() || ri.ReviewArtifact.TestOnly || ri.ReviewArtifact.ProductionViewEqual || ri.ReviewArtifact.GateView != nil {
				t.Fatalf("raw review material asserted approval or lost source: %+v", ri)
			}
			actual, err := d.f.vcs.Changes(ri.ReviewBase, ri.Binding.Candidate)
			if err != nil || !reflect.DeepEqual(actual, ri.ReviewArtifact.Changes) || len(actual) != len(paths) {
				t.Fatalf("raw exact diff lost: %+v %v", ri.ReviewArtifact, err)
			}
			if git(root, "rev-parse", "HEAD") != driverState(t, d).DevelopmentSnapshot() {
				t.Fatal("raw artifact changed mainline")
			}
			body, err := os.ReadFile(filepath.Join(root, "test_app.py"))
			if err != nil || string(body) != originalTest {
				t.Fatal("raw artifact changed mainline test", err)
			}
			snap, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			blocked := workflow.CandidateParameters{Stage: "REVIEW_READY", Base: ri.ReviewBase, ReviewBase: base, QAArtifacts: map[qa.ReviewKind]workflow.CandidateArtifact{qa.ReviewWhitebox: {Identity: ri.Binding.Candidate, Paths: paths}}}
			if reviewedArtifact(snap.State, blocked) == nil {
				t.Fatal("unreviewed artifact authorized final assembly")
			}
			owned, err := d.f.ownershipAt(snap.State, ri.Binding.Candidate)
			if err != nil {
				t.Fatal(err)
			}
			for _, path := range paths {
				if owned[path] {
					t.Fatalf("raw artifact donated test ownership: %s", path)
				}
			}
			d.reopen()
			_, reopened := d.action("engine.qa.review.rationale.v2")
			if !reflect.DeepEqual(reopened.ReviewArtifact, ri.ReviewArtifact) || reopened.ReviewBase != ri.ReviewBase {
				t.Fatal("reopen changed original review source/diff")
			}
			r := approvedReview(ri.Manifest)
			for i := range r.CaseDecisions {
				r.CaseDecisions[i].Reason = "Read exact test source, production predicate and configuration: this associated unittest changes only the test oracle; public entry, setup, execution and assertion satisfy all six criteria."
			}
			status := "PASS"
			if judgment != "test" {
				status = "FAIL"
				r.SetStatus = qa.StatusFail
				r.CaseDecisions[0].Status = qa.StatusFail
				r.CaseDecisions[0].Reason = "Associated material is " + judgment + " ownership; the independent review cannot classify it as test-only."
				r.PointDecisions[0].Status = qa.StatusFail
				r.SourceDecisions[0].Status = qa.StatusFail
			}
			d.business(reviewID, workflow.ValidationResult{Binding: ri.Binding, Status: status, Review: &r})
			set := d.run.Validation.Sets[qa.ReviewWhitebox]
			if len(set.ReviewHistory) != 1 || set.ReviewHistory[0].Candidate != ri.Binding.Candidate || !reflect.DeepEqual(set.ReviewHistory[0].Review, r) {
				t.Fatal("independent result did not bind exact artifact/history")
			}
			if judgment != "test" {
				if set.Status != "DRAFT" || d.run.Validation.Candidate != nil {
					t.Fatalf("failed classification authorized validation: %+v", set)
				}
				snap, err = d.f.engine.Load()
				if err != nil {
					t.Fatal(err)
				}
				if reviewedArtifact(snap.State, blocked) == nil {
					t.Fatal("failed classification authorized final assembly")
				}
				if git(root, "rev-parse", "HEAD") != driverState(t, d).DevelopmentSnapshot() {
					t.Fatal("failed review changed mainline")
				}
				return
			}
			if set.Status != "FROZEN" {
				t.Fatalf("accepted semantic judgment not frozen: %+v", set)
			}
			d.drive()
			if d.run.Validation.Candidate == nil {
				t.Fatal("reviewed existing Python test did not produce final candidate")
			}
			var final workflow.CandidateEvidence
			var finalParams workflow.CandidateParameters
			var finalIntent workflow.HostActionIntent
			var finalReceipt workflow.HostActionReceipt
			snap, err = d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			for id, receipt := range snap.State.HostActionReceipts {
				if receipt.AdapterOperation != "op.candidate" {
					continue
				}
				for _, effect := range snap.State.ReconciledEffects {
					if effect.Intent == nil {
						continue
					}
					intent := *effect.Intent
					if intent.ActionID != id || intent.Adapter == nil || intent.Adapter.Params["stage"] != "REVIEW_READY" {
						continue
					}
					if err := decodeReceiptEvidence(receipt, &final); err != nil {
						t.Fatal(err)
					}
					if err := decodeNativeParams(intent, &finalParams); err != nil {
						t.Fatal(err)
					}
					finalIntent = intent
					finalReceipt = receipt
				}
			}
			if final.Identity != d.run.Validation.Candidate.Identity || !final.TestOnly || !final.ProductionViewEqual || final.GateView == nil || !slices.Equal(final.GateView.TestOwnedPaths, []string{"test_app.py"}) {
				t.Fatalf("final exact ownership lost: %+v", final)
			}
			actual, err = d.f.vcs.Changes(base, final.Identity)
			if err != nil || !reflect.DeepEqual(final.Changes, actual) || len(actual) != len(developed)+len(paths) {
				t.Fatalf("whole production/test range lost: %+v %v", final, err)
			}
			if git(root, "rev-parse", "HEAD") != driverState(t, d).DevelopmentSnapshot() {
				t.Fatal("final validation promoted mainline")
			}
			originalHistory := slices.Clone(snap.State.Validation.Sets[qa.ReviewWhitebox].ReviewHistory)
			for _, reopen := range []bool{false, true} {
				if reopen {
					d.reopen()
					snap, err = d.f.engine.Load()
					if err != nil {
						t.Fatal(err)
					}
				}
				observed, complete, err := d.f.candidateEvidence(snap.State, finalIntent, false, new(bool))
				if err != nil || !complete || observed.Candidate == nil || !reflect.DeepEqual(*observed.Candidate, final) {
					t.Fatalf("final receipt reobservation lost its reviewed artifact: complete=%v err=%v actual=%+v expected=%+v", complete, err, observed.Candidate, final)
				}
				set := snap.State.Validation.Sets[qa.ReviewWhitebox]
				if set.Candidate != ri.Binding.Candidate || !reflect.DeepEqual(set.ReviewHistory, originalHistory) || snap.State.NativeActionCurrent(finalIntent, d.f.definition) {
					t.Fatal("final receipt changed or invalidated its original artifact/review source")
				}
				_, execution := d.action("engine.qa.execution.v4")
				if execution.Binding.Candidate != final.Identity || execution.Execution == nil || execution.Execution.Candidate.Identity != final.Identity {
					t.Fatal("execution responsibility lost the combined final candidate")
				}
				replay, err := workflow.NewAdapterHostActionReceiptEvent(d.eventID(), finalIntent.ActionID, "op.candidate", d.host(), finalIntent.Correlation, finalIntent.PayloadDigest, finalReceipt.Status, "", "", finalReceipt.AdapterEvidence.Values)
				if err != nil {
					t.Fatal(err)
				}
				if acceptance := d.submit(replay); acceptance.Status != "DUPLICATE" {
					t.Fatalf("original final receipt repeated its business admission: %+v", acceptance)
				}
			}
			inputPath := snap.State.RequirementArtifactPath()
			candidateRoot := snap.State.NativeResources[finalParams.WorkspaceID].Path
			inputBytes, err := os.ReadFile(filepath.Join(candidateRoot, filepath.FromSlash(inputPath)))
			if err != nil {
				t.Fatal(err)
			}
			write(candidateRoot, inputPath, string(inputBytes)+"Unconfirmed requirement.\n")
			if _, complete, err := d.f.candidateEvidence(snap.State, finalIntent, false, new(bool)); err == nil || !strings.Contains(err.Error(), inputPath) || complete {
				t.Fatalf("unconfirmed formal input reused the original candidate receipt: complete=%t err=%v", complete, err)
			}
			restored, complete, err := d.f.candidateEvidence(snap.State, finalIntent, true, new(bool))
			if err != nil || !complete || restored.Candidate == nil || !reflect.DeepEqual(*restored.Candidate, final) {
				t.Fatalf("the program's own workspace did not regain its confirmed requirement: complete=%t err=%v", complete, err)
			}
			// A changed immutable test entry cannot reuse the accepted judgment.
			changed := filepath.Join(t.TempDir(), "changed")
			git(root, "worktree", "add", "--detach", changed, final.Identity)
			write(changed, "test_app.py", reviewedTest+"# altered oracle\n")
			git(changed, "add", "--all")
			git(changed, "commit", "-qm", "Changed test input")
			before, after := map[string]bool{}, map[string]bool{}
			checkOwnership := func() error {
				identity := git(changed, "rev-parse", "HEAD")
				changes, err := d.f.vcs.Changes(finalParams.Base, identity)
				if err != nil {
					t.Fatal(err)
				}
				return reviewedArtifactOwnership(snap.State, finalParams, identity, changes, treeEntryReader(d.f.vcs), before, after)
			}
			if err := checkOwnership(); err == nil || !strings.Contains(err.Error(), "entry changed") {
				t.Fatalf("changed source reused review: %v", err)
			}
			mismatched := finalParams
			mismatched.QAArtifacts = map[qa.ReviewKind]workflow.CandidateArtifact{qa.ReviewWhitebox: {Identity: git(changed, "rev-parse", "HEAD"), Paths: paths}}
			if reviewedArtifact(snap.State, mismatched) == nil {
				t.Fatal("changed artifact identity reused accepted review")
			}
			git(changed, "reset", "--hard", final.Identity)
			write(changed, "app.py", "def valid(value):\n    return False\n")
			git(changed, "add", "--all")
			git(changed, "commit", "-qm", "Changed production input")
			if err := checkOwnership(); err == nil || !strings.Contains(err.Error(), "outside its reviewed artifacts") {
				t.Fatalf("extra production change asserted equality: %v", err)
			}
			currentSet := snap.State.Validation.Sets[qa.ReviewWhitebox]
			currentSet.Manifest.Cases[0].Files = []string{"runtime.json"}
			if reviewedArtifact(snap.State, finalParams) == nil {
				t.Fatal("changed material relation reused accepted review")
			}
			d.chooseValidation(workflow.ValidationRequest{Kind: "THAW", Category: "CASE_EXECUTABILITY", Mode: qa.ReviewWhitebox, AffectedCases: []string{"valid"}}, "")
			d.reopen()
			snap, err = d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			set = snap.State.Validation.Sets[qa.ReviewWhitebox]
			if set.Status != "THAWED" || set.Review != nil || set.Candidate != "" || !reflect.DeepEqual(set.ReviewHistory, originalHistory) || snap.State.Validation.Candidate != nil {
				t.Fatal("thaw did not revoke current approval while retaining original reviewed source")
			}
			if observed, complete, err := d.f.candidateEvidence(snap.State, finalIntent, false, new(bool)); err == nil || complete || observed.Candidate != nil {
				t.Fatalf("thawed artifact retained final ownership authority: complete=%v err=%v actual=%+v", complete, err, observed.Candidate)
			}
			t.Logf("existing Python artifact %s independently reviewed; final %s retained %d native changes and excluded only test_app.py", ri.Binding.Candidate, final.Identity, len(actual))
		})
	}
}
