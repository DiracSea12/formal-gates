package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/lifecycle"
)

func TestReviewReadyFreezesDeliveryWithoutConfirmedAttachments(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, scenario := range []string{"new candidate", "existing material copy"} {
		t.Run(scenario, func(t *testing.T) {
			root := t.TempDir()
			base := snapshotRepoCommits(t, root, "base")[0]
			native := vcs.New(root, nil)
			workspace := filepath.Join(t.TempDir(), "candidate")
			if err := native.AddWorktree(workspace, base); err != nil {
				t.Fatal(err)
			}
			const requirementPath, attachment = "requirements.md", "qa-evidence.json"
			const document, original = "# Confirmed product requirement\n", "{\"approvedEvidence\":true}\n"
			write := func(dir, path, body string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, path), []byte(body), 0600); err != nil {
					t.Fatal(err)
				}
			}
			write(root, attachment, original)
			legacy := scenario == "existing material copy"
			if legacy {
				write(workspace, attachment, original)
			}
			revision := RequirementContentRevision([]byte(document))
			r := workflow.NativeResource{ID: "editing", Owner: "candidate", Role: "candidate", Path: workspace, Source: base, Identity: base, Status: "READY"}
			state := &workflow.State{RunID: "candidate", NativeRoot: root, NativeResources: map[string]workflow.NativeResource{r.ID: r}, Validation: &workflow.Validation{RequirementRevision: revision}, IntakeConfirmationReceipt: &workflow.IntakeConfirmationReceipt{
				RequirementSource: requirementPath,
				Artifacts:         []workflow.IntakeArtifact{{Path: requirementPath, Revision: revision}, {Path: attachment, Revision: RequirementContentRevision([]byte(original))}},
			}}
			state.Validation.Document.Content = document
			f := &Application{root: root, vcs: native, admission: *testAdmission(t, root, "candidate", "sha256:candidate", fixtureProvider)}
			issued := workflow.WorkspaceParameters{Resource: r, RequirementRevision: revision}
			var invoked bool
			if ready, err := f.injectRequirements(state, issued, true, &invoked); err != nil || !ready {
				t.Fatal("candidate did not prepare its confirmed requirement", err)
			}
			if !legacy {
				if _, err := os.Lstat(filepath.Join(workspace, attachment)); !os.IsNotExist(err) {
					t.Fatal("fresh candidate copied a review-only attachment", err)
				}
			}
			paths := []string{"app.go", requirementPath}
			params, err := evidenceFields(workflow.CandidateParameters{Stage: "REVIEW_READY", WorkspaceID: r.ID, Base: base, Paths: paths, RequirementRevision: revision})
			if err != nil {
				t.Fatal(err)
			}
			intent := workflow.HostActionIntent{ActionID: "freeze", PayloadDigest: "confirmed-input", Adapter: &workflow.AdapterHostAction{Operation: "op.candidate", Params: params}}
			reject := func(path string) {
				t.Helper()
				invoked = false
				if _, complete, err := f.candidateEvidence(state, intent, true, &invoked); err == nil || err.Error() != "candidate contains undeclared change: "+path || complete || invoked {
					t.Fatalf("unapproved candidate change passed or mutated the tree: %v %v %v", err, complete, invoked)
				}
			}
			if legacy {
				write(workspace, attachment, "modified attachment")
				reject(attachment)
				write(workspace, attachment, original)
				declared := append(slices.Clone(paths), attachment)
				changes, _, err := f.resourceWorkspace(state, r).WithDeliveryPaths(declared).ValidateDeclaredChanges(base, declared)
				if err != nil || !slices.Contains(changes, attachment) {
					t.Fatal("explicit declaration did not take priority over preserved evidence", changes, err)
				}
			}
			const unrelated = "unapproved.json"
			write(workspace, unrelated, original)
			reject(unrelated)
			if err := os.Remove(filepath.Join(workspace, unrelated)); err != nil {
				t.Fatal(err)
			}
			result, complete, err := f.candidateEvidence(state, intent, true, &invoked)
			if err != nil || !complete || !invoked || result.Candidate == nil {
				t.Fatal("original intent did not freeze the declared delivery", complete, invoked, err)
			}
			invoked = false
			replay, complete, err := f.candidateEvidence(state, intent, false, &invoked)
			if err != nil || !complete || invoked || !reflect.DeepEqual(replay.Candidate, result.Candidate) {
				t.Fatal("original intent did not reconcile its own candidate", complete, invoked, err)
			}
			observation, err := f.observeResource(state, intent)
			if err != nil || observation.Prefix == nil || !observation.Prefix.Clean || observation.Prefix.Head != result.Candidate.Identity {
				t.Fatal("native resource observation classified the original candidate differently", observation.Prefix, err)
			}
			if changed := result.Candidate.Changes; len(changed) != 1 || changed[0].Path != requirementPath {
				t.Fatalf("candidate has unexpected delivery changes: %+v", changed)
			}
			captured, err := native.CompareSnapshots(base, result.Candidate.Identity)
			if err != nil || len(captured) != 1 || captured[0].Path != requirementPath || string(captured[0].Content) != document {
				t.Fatal("native snapshot lost the exact confirmed requirement", captured, err)
			}
			if got, err := native.Entry(result.Candidate.Identity, attachment); err != nil || got != "" {
				t.Fatalf("read-only evidence entered the native snapshot: %s %v", got, err)
			}
			if legacy {
				if got, err := os.ReadFile(filepath.Join(workspace, attachment)); err != nil || string(got) != original {
					t.Fatal("candidate modified the old workspace copy", err)
				}
			}
		})
	}
}

type candidateDiffRunner struct {
	vcs.ExecRunner
	tipPairs map[[2]string]int
}

func (r *candidateDiffRunner) RunRaw(dir, command string, input []byte, args ...string) ([]byte, error) {
	if command == "git" && len(args) == 8 && slices.Equal(args[:5], []string{"diff", "--raw", "--no-abbrev", "--no-renames", "-z"}) && args[7] == "--" {
		r.tipPairs[[2]string{args[5], args[6]}]++
	}
	return r.ExecRunner.RunRaw(dir, command, input, args...)
}

func TestReviewReadyCandidateComparesEachRequiredRevisionPairOnce(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	root := t.TempDir()
	previous := snapshotRepoCommits(t, root)[0]
	native := vcs.New(root, nil)
	const testPath = "app_test.go"
	if err := os.WriteFile(filepath.Join(root, testPath), []byte("package main\nimport \"testing\"\nfunc TestApp(t *testing.T) {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "--", testPath}, {"commit", "-m", "Add test input"}} {
		if _, err := (vcs.ExecRunner{}).Run(root, "git", args...); err != nil {
			t.Fatal(err)
		}
	}
	base, err := native.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, reviewBase string
		testPaths        []string
	}{
		{"same base", base, []string{}},
		{"distinct base", previous, []string{testPath}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workspace := filepath.Join(t.TempDir(), "candidate")
			if err := native.AddWorktree(workspace, base); err != nil {
				t.Fatal(err)
			}
			const path, document = "requirements.md", "# Confirmed requirement\n"
			if err := os.WriteFile(filepath.Join(workspace, path), []byte(document), 0600); err != nil {
				t.Fatal(err)
			}
			revision := RequirementContentRevision([]byte(document))
			r := workflow.NativeResource{ID: "editing", Owner: "candidate", Role: "candidate", Path: workspace, Source: base, Identity: base, Status: "READY"}
			state := &workflow.State{RunID: "candidate", NativeRoot: root, NativeResources: map[string]workflow.NativeResource{r.ID: r}, Validation: &workflow.Validation{RequirementRevision: revision}, IntakeConfirmationReceipt: &workflow.IntakeConfirmationReceipt{
				RequirementSource: path,
				Artifacts:         []workflow.IntakeArtifact{{Path: path, Revision: revision}},
			}}
			params, err := evidenceFields(workflow.CandidateParameters{Stage: "REVIEW_READY", WorkspaceID: r.ID, Base: base, ReviewBase: tc.reviewBase, Paths: []string{path}, RequirementRevision: revision})
			if err != nil {
				t.Fatal(err)
			}
			intent := workflow.HostActionIntent{ActionID: "freeze", PayloadDigest: "confirmed-input", Adapter: &workflow.AdapterHostAction{Operation: "op.candidate", Params: params}}
			runner := &candidateDiffRunner{tipPairs: map[[2]string]int{}}
			f := &Application{root: root, vcs: vcs.New(root, runner), admission: *testAdmission(t, root, "candidate", "sha256:candidate", fixtureProvider)}
			check := func(mayWrite bool) *workflow.CandidateEvidence {
				t.Helper()
				clear(runner.tipPairs)
				var invoked bool
				result, complete, err := f.candidateEvidence(state, intent, mayWrite, &invoked)
				if err != nil || !complete || invoked != mayWrite || result.Candidate == nil {
					t.Fatalf("candidate complete=%t invoked=%t error=%v", complete, invoked, err)
				}
				evidence := result.Candidate
				head, err := native.At(workspace).Resolve()
				if err != nil || evidence.Identity != head || head == base {
					t.Fatalf("result identity %s does not identify the committed delivery %s: %v", evidence.Identity, head, err)
				}
				for pair := range map[[2]string]bool{{base, head}: true, {tc.reviewBase, head}: true} {
					if got := runner.tipPairs[pair]; got != 1 {
						t.Errorf("write=%t: git compared %s with %s %d times, want 1", mayWrite, pair[0], pair[1], got)
					}
				}
				want, err := native.Changes(tc.reviewBase, head)
				if err != nil || !reflect.DeepEqual(evidence.Changes, want) || evidence.GateView == nil || !slices.Equal(evidence.GateView.TestOwnedPaths, tc.testPaths) {
					t.Fatalf("comparison against review base %s: changes=%+v gate=%+v, want %+v and %v: %v", tc.reviewBase, evidence.Changes, evidence.GateView, want, tc.testPaths, err)
				}
				return evidence
			}
			written := check(true)
			if observed := check(false); !reflect.DeepEqual(written, observed) {
				t.Fatalf("observed candidate differs from its original evidence: %+v, want %+v", observed, written)
			}
		})
	}
}

func TestCandidateFreezeProtectsUnrelatedStagedRuntimeFiles(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, test := range []struct{ stage, path, body string }{
		{"DEVELOPMENT", "app.go", "package main\nfunc main() { println(\"candidate\") }\n"},
		{"QA_ARTIFACT", "app_test.go", "package main\nimport \"testing\"\nfunc TestCandidate(t *testing.T) {}\n"},
	} {
		for _, staged := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/%s/staged=%t", test.stage, test.path, staged), func(t *testing.T) {
				root := t.TempDir()
				snapshotRepoCommits(t, root)
				// Every runtime consumer projects saved settings out of business changes.
				native := vcs.New(root, nil).WithRuntimeFiles(lifecycle.VCSRuntimeFiles(vcs.RuntimeFiles{}))
				const configuration = ".gates/config.json"
				base, entry := trackedProjectConfiguration(t, native, []byte("original settings\n"), nil)
				workspace := filepath.Join(t.TempDir(), "editing")
				if err := native.AddWorktree(workspace, base); err != nil {
					t.Fatal(err)
				}
				editing := native.At(workspace)
				settings := []byte("saved settings\n")
				if err := os.WriteFile(filepath.Join(workspace, configuration), settings, 0600); err != nil {
					t.Fatal(err)
				}
				target := filepath.Join(workspace, filepath.FromSlash(test.path))
				if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(target, []byte(test.body), 0600); err != nil {
					t.Fatal(err)
				}
				if staged {
					if err := editing.Track([]string{configuration}); err != nil {
						t.Fatal(err)
					}
				}
				state := &workflow.State{RunID: "candidate", VCSName: "git", Validation: &workflow.Validation{Sets: map[qa.ReviewKind]*workflow.CaseSet{}}, NativeResources: map[string]workflow.NativeResource{
					"editing": {ID: "editing", Owner: "candidate", Role: "development", Path: workspace, Source: base, Identity: base, Status: "READY"},
				}}
				params, err := evidenceFields(workflow.CandidateParameters{Stage: test.stage, WorkspaceID: "editing", Base: base, Paths: []string{test.path}, TestFiles: []string{test.path}})
				if err != nil {
					t.Fatal(err)
				}
				intent := workflow.HostActionIntent{ActionID: "freeze", PayloadDigest: "declared-input", Adapter: &workflow.AdapterHostAction{Operation: "op.candidate", Params: params}}
				f := &Application{root: root, vcs: native, admission: *testAdmission(t, root, "candidate", "sha256:candidate", fixtureProvider)}
				invoked := false
				expectedBody := test.body
				result, complete, err := f.candidateEvidence(state, intent, true, &invoked)
				if err != nil || !complete || result.Candidate == nil {
					t.Fatalf("saved configuration blocked declared candidate: %+v complete=%t error=%v", result, complete, err)
				}
				if got, err := editing.Entry(result.Candidate.Identity, configuration); err != nil || got != entry {
					t.Fatalf("configuration entered candidate: %s %v", got, err)
				}
				if got, err := editing.Entry(result.Candidate.Identity, test.path); err != nil || got == "" {
					t.Fatalf("declared candidate output missing: %s %v", got, err)
				}

				if got, err := os.ReadFile(filepath.Join(workspace, configuration)); err != nil || !bytes.Equal(got, settings) {
					t.Fatalf("candidate changed saved settings: %q %v", got, err)
				}
				if got, err := os.ReadFile(target); err != nil || string(got) != expectedBody {
					t.Fatalf("candidate changed declared working bytes: %q %v", got, err)
				}
			})
		}
	}
}

func TestCandidateFreezePreservesDeclaredArtifactsWithoutStagingInstalledFiles(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	root := t.TempDir()
	snapshotRepoCommits(t, root, "base")
	const installed = ".codex/skills/formal-gates/SKILL.md"
	const tracked = ".codex/skills/formal-gates/tracked.md"
	const ignored = ".gates/results/delivery.txt"
	git := func(args ...string) string {
		t.Helper()
		out, err := (vcs.ExecRunner{}).Run(root, "git", args...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	write := func(path, body string) string {
		t.Helper()
		absolute := filepath.Join(root, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(absolute), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(absolute, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		return vcs.CanonicalPath(absolute)
	}
	write(tracked, "original tracked content\n")
	write(".gitignore", ".gates/results/\n")
	git("add", "--", ".gitignore", tracked)
	git("commit", "-qm", "record project inputs")
	base := git("rev-parse", "HEAD")
	files := vcs.RuntimeFiles{Files: []string{write(installed, "installed\n"), write(tracked, "updated tracked content\n")}}
	write(ignored, "declared artifact\n")
	state := &workflow.State{RunID: "candidate", VCSName: "git", NativeResources: map[string]workflow.NativeResource{
		"editing": {ID: "editing", Owner: "candidate", Borrowed: true, Path: root, Source: base, Identity: base, Status: "READY"},
	}}
	f := &Application{root: root, vcs: vcs.New(root, nil).WithRuntimeFiles(files), admission: *testAdmission(t, root, "candidate", "sha256:candidate-package", fixtureProvider)}
	paths := []string{installed, tracked, ignored}
	intent := nativeCandidateIntent(t, "CHECK_SOURCE", base, paths...)
	var invoked bool
	result, complete, err := f.candidateEvidence(state, intent, true, &invoked)
	if err != nil || !complete || !invoked || result.Candidate == nil {
		t.Fatalf("candidate froze incorrectly: %+v %v %v %v", result, complete, invoked, err)
	}
	if !reflect.DeepEqual(result.Candidate.Paths, paths) {
		t.Fatalf("the original candidate request changed: %+v", result.Candidate.Paths)
	}
	changed := git("diff-tree", "--no-commit-id", "--name-only", "-r", result.Candidate.Identity)
	if changed != tracked+"\n"+ignored {
		t.Fatalf("candidate committed unexpected paths: %q", changed)
	}
	invoked = false
	observed, complete, err := f.candidateEvidence(state, intent, false, &invoked)
	if err != nil || !complete || invoked || !reflect.DeepEqual(observed, result) {
		t.Fatalf("candidate observation changed its evidence: %+v %v %v %v", observed, complete, invoked, err)
	}
}

func TestUnknownGitCandidateObservesNormalizedFileWithoutWriting(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	root := t.TempDir()
	snapshotRepoCommits(t, root, "base")
	native := vcs.New(root, nil)
	git := func(dir string, args ...string) string {
		t.Helper()
		out, err := (vcs.ExecRunner{}).Run(dir, "git", args...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	git(root, "config", "core.autocrlf", "true")
	leaf := "docs/usage.md"
	body := []byte("# Usage\n\n- Pass one word\n")
	if err := os.MkdirAll(filepath.Join(root, "docs"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(leaf)), body, 0600); err != nil {
		t.Fatal(err)
	}
	git(root, "add", "--", leaf)
	git(root, "commit", "-qm", "Usage document")
	base := git(root, "rev-parse", "HEAD")
	workspace := filepath.Join(t.TempDir(), "review")
	git(root, "worktree", "add", "--detach", workspace, base)
	if err := os.WriteFile(filepath.Join(workspace, filepath.FromSlash(leaf)), body, 0600); err != nil {
		t.Fatal(err)
	}
	state := &workflow.State{RunID: "candidate", VCSName: "git", Validation: &workflow.Validation{Sets: map[qa.ReviewKind]*workflow.CaseSet{}}, NativeResources: map[string]workflow.NativeResource{
		"editing": {ID: "editing", Owner: "candidate", Path: workspace, Source: base, Identity: base, Status: "READY"},
	}, HostActionReceipts: map[string]workflow.HostActionReceipt{
		"review": {ActionID: "review", AdapterOperation: "op.candidate", Status: workflow.HostActionStatusUnknown},
	}}
	params, err := evidenceFields(workflow.CandidateParameters{Stage: "REVIEW_READY", WorkspaceID: "editing", Base: base, Paths: []string{leaf}})
	if err != nil {
		t.Fatal(err)
	}
	intent := workflow.HostActionIntent{ActionID: "review", PayloadDigest: "original-candidate", Adapter: &workflow.AdapterHostAction{Operation: "op.candidate", Params: params}}
	f := &Application{root: root, vcs: native, admission: *testAdmission(t, root, "candidate", "sha256:candidate-package", fixtureProvider)}
	index := git(workspace, "rev-parse", "--path-format=absolute", "--git-path", "index")
	before, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		invoked := false
		result, complete, err := f.candidateEvidence(state, intent, false, &invoked)
		if err != nil || !complete || invoked || result.Candidate == nil || result.Candidate.Identity != base || len(result.Candidate.Changes) != 0 {
			t.Fatalf("UNKNOWN observer failed without a semantic change: %+v complete=%t invoked=%t %v", result, complete, invoked, err)
		}
		if git(workspace, "rev-parse", "HEAD") != base {
			t.Fatal("observation committed another candidate")
		}
		after, err := os.ReadFile(index)
		if err != nil || sha256.Sum256(after) != sha256.Sum256(before) {
			t.Fatal("read-only observation rewrote the index", err)
		}
		actual, err := os.ReadFile(filepath.Join(workspace, filepath.FromSlash(leaf)))
		if err != nil || !reflect.DeepEqual(actual, body) {
			t.Fatal("observation rewrote the declared file", err)
		}
	}
}

// A native workspace keeps its copied source and its accepted editing prefix
// as separate facts. These fixtures use real private repositories and clients.
func nativeCandidateWorkspace(t *testing.T, name string) (*Application, *workflow.State, *vcs.Provider, *nativeProviderRunner) {
	t.Helper()
	root, source, runner := nativeProviderFixture(t, name)
	native := vcs.NewNative(root, name, runner)
	resource := workflow.NativeResource{ID: "editing", Owner: "candidate", Role: "development", Path: filepath.Join(nativeFixtureDirectory(t), "editing"), Source: source, Status: "PLANNED"}
	resource.Handle = vcs.PlanWorkspace(name, source, resource.Owner, resource.ID)
	params, err := evidenceFields(workflow.WorkspaceParameters{Resource: resource})
	if err != nil {
		t.Fatal(err)
	}
	issued := workflow.HostActionIntent{ActionID: resource.ID, PayloadDigest: "workspace-input", Operation: workflow.HostActionExecuteAdapterOperation, Adapter: &workflow.AdapterHostAction{Operation: "op.workspace", Params: params}}
	if err := native.CreateWorkspace(resource.Path, source, "formal-gates workspace candidate editing workspace-input", resource.Handle); err != nil {
		t.Fatal(err)
	}
	editing := native.At(resource.Path, resource.Handle)
	resource.Status = "READY"
	resource.Identity, err = editing.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	sourceDigest, err := native.TreeDigest(source)
	if err != nil {
		t.Fatal(err)
	}
	digest, err := editing.TreeDigest(resource.Identity)
	if err != nil || digest != sourceDigest {
		t.Fatalf("workspace did not preserve actual native source: %s %s %v", digest, sourceDigest, err)
	}
	proof := workflow.WorkspaceEvidence{ParametersDigest: "workspace-input", Resource: resource, Digest: digest, SourceDigest: sourceDigest}
	values, err := evidenceFields(proof)
	if err != nil {
		t.Fatal(err)
	}
	state := &workflow.State{RunID: resource.Owner, VCSName: name, Validation: &workflow.Validation{Sets: map[qa.ReviewKind]*workflow.CaseSet{}}, NativeResources: map[string]workflow.NativeResource{resource.ID: resource}, HostActionReceipts: map[string]workflow.HostActionReceipt{
		issued.ActionID: {ActionID: issued.ActionID, AdapterOperation: "op.workspace", Status: workflow.HostActionStatusExecuted, AdapterEvidence: &workflow.AdapterEvidence{Values: values}},
	}, ReconciledEffects: map[string]workflow.ReconciledEffect{
		issued.ActionID: {ActionID: issued.ActionID, Operation: issued.Operation, AdapterOperation: "op.workspace", Status: "FULFILLED", Intent: &issued},
	}}
	f := &Application{root: root, vcs: native, admission: *testAdmission(t, root, resource.Owner, "sha256:candidate-package", fixtureProvider)}
	return f, state, editing, runner
}

func nativeCandidateIntent(t *testing.T, stage, base string, paths ...string) workflow.HostActionIntent {
	t.Helper()
	params, err := evidenceFields(workflow.CandidateParameters{Stage: stage, WorkspaceID: "editing", Base: base, Paths: paths})
	if err != nil {
		t.Fatal(err)
	}
	return workflow.HostActionIntent{ActionID: stage, PayloadDigest: "candidate-input-" + stage, Adapter: &workflow.AdapterHostAction{Operation: "op.candidate", Params: params}}
}

func TestNativeCandidateFreezeKeepsAcceptedSourcePrefix(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, name := range []string{"svn", "p4"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, state, native, runner := nativeCandidateWorkspace(t, name)
			resource := state.NativeResources["editing"]
			start := resource.Identity
			if err := os.WriteFile(filepath.Join(resource.Path, "app.go"), []byte("package command\nfunc Valid(s string) bool { return len(s) > 1 }\n"), 0644); err != nil {
				t.Fatal(err)
			}
			intent := nativeCandidateIntent(t, "CHECK_SOURCE", start, "app.go")
			result, complete, err := f.candidateEvidence(state, intent, true, new(bool))
			if err != nil || !complete || result.Candidate == nil {
				t.Fatalf("freeze editing source: %+v %t %v", result, complete, err)
			}
			count, err := native.CommitCount(start, result.Candidate.Identity)
			if err != nil || count != 1 {
				t.Fatalf("source freeze does not have one native commit: %d %v", count, err)
			}
			resource.Identity = result.Candidate.Identity
			state.NativeResources[resource.ID] = resource
			intent = nativeCandidateIntent(t, "DEVELOPMENT", resource.Identity, "app.go")
			head, err := native.Resolve()
			if err != nil || head != resource.Identity || state.ResourceStartIdentity(resource) == head {
				t.Fatalf("accepted source prefix fixture is not exact: head=%s base=%s start=%s %v", head, resource.Identity, state.ResourceStartIdentity(resource), err)
			}
			invoked := false
			result, complete, err = f.candidateEvidence(state, intent, true, &invoked)
			if err != nil || !complete || result.Candidate == nil || result.Candidate.Identity != head || len(result.Candidate.Changes) != 0 {
				t.Fatalf("HEAD equals issued source, but development freeze failed: %+v complete=%t invoked=%t error=%v", result, complete, invoked, err)
			}
			// A reopened observer uses the original parameters even while the
			// completion receipt remains UNKNOWN; it creates no second commit.
			state.HostActionReceipts[intent.ActionID] = workflow.HostActionReceipt{ActionID: intent.ActionID, AdapterOperation: "op.candidate", Status: workflow.HostActionStatusUnknown}
			reopened := &Application{root: f.root, vcs: vcs.NewNative(f.root, name, runner), admission: f.admission}
			invoked = false
			observed, complete, err := reopened.candidateEvidence(state, intent, false, &invoked)
			if err != nil || !complete || invoked || !reflect.DeepEqual(observed, result) {
				t.Fatalf("source-prefix observation changed native evidence: %+v %t %t %v", observed, complete, invoked, err)
			}
			t.Logf("HEAD==issued Base; source freeze has one commit; development and reopened UNKNOWN observation preserve exact identity/digest/changes without another commit; observation writes nothing")
		})
	}
}

func TestNativeCandidateFreezeMapsCopiedSourceAndRejectsForeignCommits(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, name := range []string{"svn", "p4"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, state, native, runner := nativeCandidateWorkspace(t, name)
			resource := state.NativeResources["editing"]
			intent := nativeCandidateIntent(t, "AUTHORING", resource.Source, "app_test.go")
			result, complete, err := f.candidateEvidence(state, intent, true, new(bool))
			if err != nil || !complete || result.Candidate == nil || result.Candidate.Identity != resource.Identity {
				t.Fatalf("copied source authoring failed: %+v %t %v", result, complete, err)
			}
			if err := os.WriteFile(filepath.Join(resource.Path, "app_test.go"), []byte("package command\nimport \"testing\"\nfunc TestValid(t *testing.T) { if !Valid(\"yes\") { t.Fatal(\"valid input\") } }\n"), 0644); err != nil {
				t.Fatal(err)
			}
			intent = nativeCandidateIntent(t, "QA_ARTIFACT", resource.Source, "app_test.go")
			result, complete, err = f.candidateEvidence(state, intent, true, new(bool))
			if err != nil || !complete || result.Candidate == nil {
				t.Fatalf("copied source artifact failed: %+v %t %v", result, complete, err)
			}
			changes, err := native.Changes(resource.Source, result.Candidate.Identity)
			if err != nil || !reflect.DeepEqual(changes, result.Candidate.Changes) {
				t.Fatalf("artifact native values differ: %+v %v", result.Candidate, err)
			}
			invoked := false
			observed, complete, err := f.candidateEvidence(state, intent, false, &invoked)
			if err != nil || !complete || invoked || !reflect.DeepEqual(observed, result) {
				t.Fatalf("artifact commit reobservation differs: %+v %t %v", observed, complete, err)
			}
			t.Run("review-ready", func(t *testing.T) {
				t.Parallel()
				reviewer, reviewing, reviewNative, _ := nativeCandidateWorkspace(t, name)
				copy := reviewing.NativeResources["editing"]
				copy.Role = "candidate"
				reviewing.NativeResources[copy.ID] = copy
				ready := nativeCandidateIntent(t, "REVIEW_READY", copy.Source)
				result, complete, err := reviewer.candidateEvidence(reviewing, ready, true, new(bool))
				if err != nil || !complete || result.Candidate == nil || result.Candidate.Identity != copy.Identity || len(result.Candidate.Changes) != 0 {
					t.Fatalf("copied review source failed: %+v %t %v", result, complete, err)
				}
				invoked := false
				observed, complete, err := reviewer.candidateEvidence(reviewing, ready, false, &invoked)
				if err != nil || !complete || invoked || !reflect.DeepEqual(observed, result) {
					t.Fatalf("copied review source observation differs: %+v %t %v", observed, complete, err)
				}
				head, err := reviewNative.Resolve()
				if err != nil || head != copy.Identity {
					t.Fatalf("unchanged review freeze created a native commit: %s %v", head, err)
				}
			})
			base := result.Candidate.Identity
			for i, scenario := range []string{"foreign-message", "multiple-commits"} {
				intent = nativeCandidateIntent(t, "CHECK_SOURCE", base, "app.go")
				message := "foreign native commit"
				if i != 0 {
					message = "formal-gates candidate " + state.RunID + " " + intent.ActionID + " " + intent.PayloadDigest
				}
				if err := os.WriteFile(filepath.Join(resource.Path, "app.go"), []byte(fmt.Sprintf("package command\nfunc Valid(s string) bool { return len(s) > %d }\n", i+2)), 0644); err != nil {
					t.Fatal(err)
				}
				if err := native.Track([]string{"app.go"}); err != nil {
					t.Fatal(err)
				}
				if err := native.Commit(message, "HEAD"); err != nil {
					t.Fatal(err)
				}
				before := runner.synchronizations
				invoked = false
				bad, complete, err := f.candidateEvidence(state, intent, false, &invoked)
				if err == nil || complete || bad.Candidate != nil || invoked || runner.synchronizations != before {
					t.Fatalf("%s accepted or mutated: %+v %t %t %v", scenario, bad, complete, invoked, err)
				}
				t.Logf("%s rejected with native message/range proof: %v", scenario, err)
			}
		})
	}
}

func TestNativeWhiteboxArtifactRetainsMaterialsAcrossSemanticAndFileRevisions(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, name := range []string{"svn", "p4"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, state, native, runner := nativeCandidateWorkspace(t, name)
			resource := state.NativeResources["editing"]
			base := resource.Source
			materialContents := map[string]string{}
			write := func(name, body string) {
				t.Helper()
				materialContents[name] = body
				if err := os.WriteFile(filepath.Join(resource.Path, name), []byte(body), 0644); err != nil {
					t.Fatal(err)
				}
			}
			freeze := func(id string, paths []string) nativeResult {
				t.Helper()
				intent := nativeCandidateIntent(t, "QA_ARTIFACT", base, paths...)
				intent.ActionID, intent.PayloadDigest = id, "candidate-input-"+id
				actual, complete, err := f.candidateEvidence(state, intent, true, new(bool))
				if err != nil || !complete || actual.Candidate == nil {
					t.Fatalf("freeze %s: %+v %t %v", id, actual, complete, err)
				}
				reopened := &Application{root: f.root, vcs: vcs.NewNative(f.root, name, runner), admission: f.admission}
				invoked := false
				observed, complete, err := reopened.candidateEvidence(state, intent, false, &invoked)
				if err != nil || !complete || invoked || !reflect.DeepEqual(actual, observed) {
					t.Fatalf("observe %s: %+v %t %t %v", id, observed, complete, invoked, err)
				}
				resource.Identity = actual.Candidate.Identity
				state.NativeResources[resource.ID] = resource
				return actual
			}
			write("retained_test.go", "package command\nimport \"testing\"\nfunc TestRetained(t *testing.T) { if !Valid(\"yes\") { t.Fatal(\"valid\") } }\n")
			write("removed_test.go", "package command\nimport \"testing\"\nfunc TestRemoved(t *testing.T) { if Valid(\"\") { t.Fatal(\"invalid\") } }\n")
			first := freeze("initial-tests", []string{"removed_test.go", "retained_test.go"})
			paths, err := native.ChangedPathsFrom(base)
			if err != nil || !reflect.DeepEqual(paths, []string{"removed_test.go", "retained_test.go"}) {
				t.Fatal("committed material paths lost", paths, err)
			}
			semantic := freeze("oracle-clarification", paths)
			if semantic.Candidate.Identity != first.Candidate.Identity || !reflect.DeepEqual(semantic.Candidate.Changes, first.Candidate.Changes) {
				t.Fatal("semantic revision changed actual material", semantic)
			}
			if err := os.Remove(filepath.Join(resource.Path, "removed_test.go")); err != nil {
				t.Fatal(err)
			}
			write("added_test.go", "package command\nimport \"testing\"\nfunc TestAdded(t *testing.T) { if !Valid(\"word\") { t.Fatal(\"valid\") } }\n")
			paths, err = native.ChangedPathsFrom(base)
			if err != nil || !reflect.DeepEqual(paths, []string{"added_test.go", "retained_test.go"}) {
				t.Fatal("actual add/remove diff lost", paths, err)
			}
			revised := freeze("changed-tests", paths)
			for _, path := range []string{"added_test.go", "retained_test.go"} {
				entry, err := native.Entry(revised.Candidate.Identity, path)
				if err != nil || entry == "" {
					t.Fatal("candidate lacks actual retained/addition material", path, err)
				}
				var stored struct{ Content []byte }
				if err := json.Unmarshal([]byte(entry), &stored); err != nil || string(stored.Content) != materialContents[path] {
					t.Fatal("candidate material content differs from the actual assertion", path, err)
				}
			}
			entry, err := native.Entry(revised.Candidate.Identity, "removed_test.go")
			if err != nil || entry != "" {
				t.Fatal("candidate kept removed material", entry, err)
			}
			for _, path := range []string{"added_test.go", "retained_test.go"} {
				if err := os.Remove(filepath.Join(resource.Path, path)); err != nil {
					t.Fatal(err)
				}
			}
			paths, err = native.ChangedPathsFrom(base)
			if err != nil || len(paths) != 0 {
				t.Fatal("removal back to development has a false artifact diff", paths, err)
			}
			removed := freeze("remove-all-tests", paths)
			if len(removed.Candidate.Changes) != 0 {
				t.Fatal("removed candidate differs from development", removed)
			}
			status, err := native.Status()
			if err != nil || status != "" {
				t.Fatal("net-empty deletion left native debt", status, err)
			}
		})
	}
}

func TestIdenticalTreeIntegrationCommitsLineageAndResumes(t *testing.T) {
	requireEndToEnd(t)
	root := t.TempDir()
	snapshotRepoCommits(t, root)
	// Every runtime consumer projects saved settings out of business changes.
	native := vcs.New(root, nil).WithRuntimeFiles(lifecycle.VCSRuntimeFiles(vcs.RuntimeFiles{}))
	base, configurationEntry := trackedProjectConfiguration(t, native, []byte("original settings\n"), nil)
	runner := vcs.ExecRunner{}
	branches := map[string]string{}
	for _, branch := range []string{"left", "right"} {
		if _, err := runner.Run(root, "git", "checkout", "-b", branch, base); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "app.go"), []byte("package main\nfunc main() { println(\"same value\") }\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := native.Track([]string{"app.go"}); err != nil {
			t.Fatal(err)
		}
		if err := native.Commit(branch+" identical value", "HEAD"); err != nil {
			t.Fatal(err)
		}
		head, err := native.Resolve()
		if err != nil {
			t.Fatal(err)
		}
		branches[branch] = head
	}
	incomingTree, err := native.TreeDigest(branches["left"])
	if err != nil {
		t.Fatal(err)
	}
	state := &workflow.State{RunID: "integration", VCSName: "git", NativeResources: map[string]workflow.NativeResource{
		"integration": {ID: "integration", Path: root, Source: branches["right"], Identity: branches["right"], Status: "READY"},
	}, HostActionReceipts: map[string]workflow.HostActionReceipt{}}
	f := &Application{root: root, vcs: native, admission: *testAdmission(t, root, "integration", "sha256:integration", fixtureProvider)}
	params := workflow.CandidateParameters{Stage: "MERGE_START", WorkspaceID: "integration", Base: branches["right"], Integration: &workflow.IntegrationParameters{Incoming: branches["left"], IncomingTree: incomingTree}}
	start, complete, err := f.integrationEvidence(state, workflow.HostActionIntent{ActionID: "start", PayloadDigest: "start-input"}, params, true, new(bool))
	if err != nil || !complete || start.Candidate == nil {
		t.Fatalf("merge start: %+v %t %v", start, complete, err)
	}
	if paths, err := native.ChangedPaths(); err != nil || len(paths) != 0 {
		t.Fatalf("identical tree has business differences: %v %v", paths, err)
	}
	saved := []byte("saved settings\n")
	configuration := filepath.Join(root, ".gates", "config.json")
	if err := os.WriteFile(configuration, saved, 0600); err != nil {
		t.Fatal(err)
	}
	if err := native.Track([]string{".gates/config.json"}); err != nil {
		t.Fatal(err)
	}
	values, err := evidenceFields(*start.Candidate)
	if err != nil {
		t.Fatal(err)
	}
	state.HostActionReceipts["start"] = workflow.HostActionReceipt{AdapterEvidence: &workflow.AdapterEvidence{Values: values}}
	params.Stage, params.Integration.StartAction = "MERGE_FINISH", "start"
	intent := workflow.HostActionIntent{ActionID: "finish", PayloadDigest: "finish-input"}
	result, complete, err := f.integrationEvidence(state, intent, params, true, new(bool))
	if err != nil || !complete || result.Candidate == nil {
		t.Fatalf("merge completion: %+v %t %v", result, complete, err)
	}
	parents, err := native.Parents(result.Candidate.Identity)
	if err != nil || !reflect.DeepEqual(parents, []string{branches["right"], branches["left"]}) {
		t.Fatalf("merge parents: %v %v", parents, err)
	}
	if entry, err := native.Entry(result.Candidate.Identity, ".gates/config.json"); err != nil || entry != configurationEntry {
		t.Fatalf("saved settings entered merge: %q %v", entry, err)
	}
	if body, err := os.ReadFile(configuration); err != nil || !bytes.Equal(body, saved) {
		t.Fatalf("merge changed saved settings: %q %v", body, err)
	}
	invoked := false
	observed, complete, err := f.integrationEvidence(state, intent, params, false, &invoked)
	if err != nil || !complete || invoked || observed.Candidate == nil || observed.Candidate.Identity != result.Candidate.Identity {
		t.Fatalf("merge reentry: %+v %t %t %v", observed, complete, invoked, err)
	}
}

func TestUntrackedDeliveryRemainsIncompleteDuringCandidateObservation(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	root := t.TempDir()
	base := snapshotRepoCommits(t, root)[0]
	native := vcs.New(root, nil)
	const leaf = "docs/usage.md"
	if entry, err := native.Entry(base, leaf); err != nil || entry != "" {
		t.Fatalf("base unexpectedly contains the document: %q %v", entry, err)
	}
	body := []byte("# Usage\n\n- Pass one word\n")
	if err := os.MkdirAll(filepath.Join(root, "docs"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(leaf)), body, 0600); err != nil {
		t.Fatal(err)
	}
	state := &workflow.State{RunID: "candidate", VCSName: "git", Validation: &workflow.Validation{Sets: map[qa.ReviewKind]*workflow.CaseSet{}}, NativeResources: map[string]workflow.NativeResource{
		"editing": {ID: "editing", Owner: "candidate", Path: root, Source: base, Identity: base, Status: "READY"},
	}, HostActionReceipts: map[string]workflow.HostActionReceipt{
		"review": {ActionID: "review", AdapterOperation: "op.candidate", Status: workflow.HostActionStatusUnknown},
	}}
	params, err := evidenceFields(workflow.CandidateParameters{Stage: "REVIEW_READY", WorkspaceID: "editing", Base: base, Paths: []string{leaf}})
	if err != nil {
		t.Fatal(err)
	}
	intent := workflow.HostActionIntent{ActionID: "review", PayloadDigest: "original-candidate", Adapter: &workflow.AdapterHostAction{Operation: "op.candidate", Params: params}}
	f := &Application{root: root, vcs: native, admission: *testAdmission(t, root, "candidate", "sha256:candidate-package", fixtureProvider)}
	index, err := (vcs.ExecRunner{}).Run(root, "git", "rev-parse", "--path-format=absolute", "--git-path", "index")
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	for _, pendingPath := range []string{"", "undeclared.txt"} {
		if pendingPath != "" {
			if err := os.WriteFile(filepath.Join(root, pendingPath), []byte("pending user edit"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		invoked := false
		result, complete, observeErr := f.candidateEvidence(state, intent, false, &invoked)
		if after, err := os.ReadFile(index); err != nil || !bytes.Equal(after, before) {
			t.Fatalf("incomplete observation rewrote index: %v", err)
		}
		if head, err := native.Resolve(); err != nil || head != base {
			t.Fatalf("incomplete observation changed HEAD: %s %v", head, err)
		}
		if actual, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(leaf))); err != nil || !bytes.Equal(actual, body) {
			t.Fatalf("incomplete observation changed the document: %q %v", actual, err)
		}
		if observeErr != nil || complete || invoked || result.Candidate != nil {
			t.Fatalf("untracked document was accepted before tracking: %+v complete=%t invoked=%t error=%v", result, complete, invoked, observeErr)
		}
	}
}

func TestBorrowedCandidatePreservesOwnerRecords(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, test := range []struct{ stage, path, body string }{
		{"DEVELOPMENT", "app.go", "package main\nfunc main() { println(\"candidate\") }\n"},
	} {
		for _, staged := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/%s/staged=%t", test.stage, test.path, staged), func(t *testing.T) {
				root := t.TempDir()
				snapshotRepoCommits(t, root)
				native := vcs.New(root, nil)
				const configuration = "notes.md"
				base, err := native.Resolve()
				if err != nil {
					t.Fatal(err)
				}
				entry := ""
				workspace := root
				editing := native.At(workspace)
				settings := []byte("saved settings\n")
				if err := os.WriteFile(filepath.Join(workspace, configuration), settings, 0600); err != nil {
					t.Fatal(err)
				}
				target := filepath.Join(workspace, filepath.FromSlash(test.path))
				if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(target, []byte(test.body), 0600); err != nil {
					t.Fatal(err)
				}
				if staged {
					if err := editing.Track([]string{configuration}); err != nil {
						t.Fatal(err)
					}
				}
				state := &workflow.State{RunID: "candidate", VCSName: "git", Validation: &workflow.Validation{Sets: map[qa.ReviewKind]*workflow.CaseSet{}},
					WorkspaceWrites: map[string][]workflow.WorkspaceWriter{vcs.CanonicalPath(filepath.Join(workspace, configuration)): {{Session: "owner"}}},
					NativeResources: map[string]workflow.NativeResource{
						"editing": {Borrowed: true, ID: "editing", Owner: "candidate", Role: "development", Path: workspace, Source: base, Identity: base, Status: "READY"},
					}}
				params, err := evidenceFields(workflow.CandidateParameters{Stage: test.stage, WorkspaceID: "editing", Base: base, Paths: []string{test.path}, TestFiles: []string{test.path}})
				if err != nil {
					t.Fatal(err)
				}
				intent := workflow.HostActionIntent{ActionID: "freeze", PayloadDigest: "declared-input", Adapter: &workflow.AdapterHostAction{Operation: "op.candidate", Params: params}}
				f := &Application{root: root, vcs: native, admission: *testAdmission(t, root, "candidate", "sha256:candidate", fixtureProvider)}
				invoked := false
				expectedBody := test.body
				result, complete, err := f.candidateEvidence(state, intent, true, &invoked)
				if err != nil || !complete || result.Candidate == nil {
					t.Fatalf("saved configuration blocked declared candidate: %+v complete=%t error=%v", result, complete, err)
				}
				if replay, done, err := f.candidateEvidence(state, intent, false, &invoked); err != nil || !done || replay.Candidate.Identity != result.Candidate.Identity {
					t.Fatalf("replay lost original candidate: %v %v", done, err)
				}
				observed, err := f.observeResource(state, intent)
				if err != nil || observed.Prefix == nil || !observed.Prefix.Clean || len(observed.Prefix.Changes) != 0 {
					t.Fatalf("recovery observation included owner records: %+v %v", observed.Prefix, err)
				}
				if got, err := editing.Entry(result.Candidate.Identity, configuration); err != nil || got != entry {
					t.Fatalf("configuration entered candidate: %s %v", got, err)
				}
				if got, err := editing.Entry(result.Candidate.Identity, test.path); err != nil || got == "" {
					t.Fatalf("declared candidate output missing: %s %v", got, err)
				}

				if got, err := os.ReadFile(filepath.Join(workspace, configuration)); err != nil || !bytes.Equal(got, settings) {
					t.Fatalf("candidate changed saved settings: %q %v", got, err)
				}
				if got, err := os.ReadFile(target); err != nil || string(got) != expectedBody {
					t.Fatalf("candidate changed declared working bytes: %q %v", got, err)
				}
			})
		}
	}
}
