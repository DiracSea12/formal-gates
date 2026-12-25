package canary

import (
	"bytes"
	"encoding/json"
	"fmt"
	"formal-gates/internal/app"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/installation"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestFaultMatrixReportsPreparedRollback(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := portablePackageFixture(t)
	binary := filepath.Join(root, "bin", installation.NativeBinaryName())
	if output, err := exec.Command(binary, "package", "validate", "--root", root).CombinedOutput(); err != nil {
		t.Fatalf("verify isolated candidate: %v\n%s", err, output)
	} else {
		t.Log(string(output))
	}
	for _, fixture := range []struct{ name, check string }{
		{"runtime", "fault-copy-component:runtime"},
		{"verify-stage:installed-target", "fault-verify-stage:installed-target"},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			out, err := exec.Command(binary, "canary", "fault-matrix", "--root", root, "--fixture", fixture.name).CombinedOutput()
			if err != nil {
				t.Fatalf("fault matrix: %v\n%s", err, out)
			}
			var report InstallFaultMatrixReport
			if err := json.Unmarshal(out, &report); err != nil || len(report.Checks) != 1 || report.Checks[0].Name != fixture.check || report.Checks[0].Status != "PASS" {
				t.Fatalf("unexpected fault matrix: %s %v", out, err)
			}
			t.Log(string(out))
		})
	}
}

func TestPortableCanaryBoundsEachUnchangedCheckWait(t *testing.T) {
	var wait canaryCheckWait
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	check := func(id string) workflow.HostActionIntent {
		return workflow.HostActionIntent{ActionID: id, Adapter: &workflow.AdapterHostAction{Operation: "op.check"}}
	}
	run := app.Run{Revision: 1, AdapterIntents: map[string]workflow.HostActionIntent{"first": check("first")}}
	if wait.expired(run, start) || wait.expired(run, start.Add(maxCanaryCheckWait-time.Millisecond)) {
		t.Fatal("unchanged check expired before five minutes")
	}
	if !wait.expired(run, start.Add(maxCanaryCheckWait)) {
		t.Fatal("unchanged check did not expire at five minutes")
	}
	next := start.Add(maxCanaryCheckWait)
	run.AdapterIntents = map[string]workflow.HostActionIntent{"second": check("second")}
	if wait.expired(run, next) || wait.expired(run, next.Add(maxCanaryCheckWait-time.Millisecond)) {
		t.Fatal("new check inherited the previous wait")
	}
	run.Revision++
	progress := next.Add(maxCanaryCheckWait - time.Millisecond)
	if wait.expired(run, progress) || !wait.expired(run, progress.Add(maxCanaryCheckWait)) {
		t.Fatal("workflow progress did not restart the unchanged-wait limit")
	}
}

func TestPortableCanaryGitExcludesInstalledRuntimeLeaves(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	tool := ".codex/skills/formal-gates/internal/engine/acceptance/installed_candidate_test.go"
	peer := ".codex/skills/formal-gates/prompts/user.md"
	for path, body := range map[string]string{
		tool: "installed runtime\n", peer: "user material\n",
		"requirement.md": "confirmed requirement\n", "go.mod": "module portablefixture\n",
		".gates/engine/canary/state.json": "runtime evidence\n",
	} {
		writeFixtureFile(t, filepath.Join(root, filepath.FromSlash(path)), body)
	}
	files := vcs.RuntimeFiles{Files: []string{vcs.CanonicalPath(filepath.Join(root, filepath.FromSlash(tool)))}}
	if err := initializeCanaryGit(root, files); err != nil {
		t.Fatal(err)
	}
	p := vcs.New(root, nil).WithRuntimeFiles(files)
	base, err := p.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	entries, err := p.TreeEntries(base)
	if err != nil {
		t.Fatal(err)
	}
	if _, tracked := entries[tool]; tracked {
		t.Fatal("installed runtime entered the delivery candidate")
	}
	if len(entries) != 4 {
		t.Fatalf("candidate must contain only fixture delivery files: %v", entries)
	}
	for _, path := range []string{".gitignore", "requirement.md", "go.mod", peer} {
		if _, tracked := entries[path]; !tracked {
			t.Fatalf("delivery file omitted: %s", path)
		}
	}
	if err := p.VerifyReady(); err != nil {
		t.Fatal(err)
	}
	workspace := filepath.Join(t.TempDir(), "workspace")
	if err := p.AddWorktree(workspace, base); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(workspace, filepath.FromSlash(tool))); !os.IsNotExist(err) {
		t.Fatalf("isolated candidate copied the installed runtime: %v", err)
	}
	if body, err := os.ReadFile(filepath.Join(workspace, filepath.FromSlash(peer))); err != nil || string(body) != "user material\n" {
		t.Fatalf("isolated candidate lost adjacent user material: %q %v", body, err)
	}
	if body, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(tool))); err != nil || string(body) != "installed runtime\n" {
		t.Fatalf("candidate creation changed installed runtime: %q %v", body, err)
	}
}

func TestCodexHookProbeRecordsWithoutMakingHookDecision(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	root := t.TempDir()
	payload := []byte(fmt.Sprintf(` {"hook_event_name":"PreToolUse","tool_name":"Shell","input":{"command":%q},"session_id":"owner","transcript_path":"/owner.jsonl"}`+"\n", "formal-gates workflow start --root "+fmt.Sprintf("%q", root)+" --run-id hook-probe"))

	probe, result := CodexHookProbe(CodexHookProbeOptions{
		PayloadDir: dir,
		Payload:    payload,
	})
	if !result.OK() {
		t.Fatalf("expected hook probe to pass, got %#v", result.Failures)
	}
	if probe.ExitCode != 0 {
		t.Fatalf("expected passive recorder to exit successfully, got %#v", probe)
	}
	data, err := os.ReadFile(filepath.FromSlash(probe.PayloadPath))
	if err != nil || !bytes.Equal(data, payload) {
		t.Fatalf("original payload changed: %q, %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(root, ".gates")); !os.IsNotExist(err) {
		t.Fatalf("passive probe must not write project state: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("passive probe must only write raw input: %v %v", entries, err)
	}
}

func TestPortableComparisonUsesIssuedNativeCaseEvidence(t *testing.T) {
	t.Parallel()
	cases := []struct {
		item       qa.AcceptanceCase
		evidence   workflow.CheckEvidence
		comparison string
	}{
		{qa.AcceptanceCase{CaseID: "delivery-blackbox"}, workflow.CheckEvidence{StdoutText: canaryDeliveryContents}, fmt.Sprintf("expected stdout=%q and exit=0; actual stdout=%q exit=0; equal=true", canaryDeliveryContents, canaryDeliveryContents)},
		{qa.AcceptanceCase{CaseID: "missing-blackbox", Steps: "Read absent-marker.txt from the delivered HEAD"}, workflow.CheckEvidence{ExitCode: 128, StderrText: "fatal: path 'absent-marker.txt' does not exist in 'HEAD'"}, "expected Git to reject absent-marker.txt with no stdout; actual exit=128 stdout=\"\" stderr=\"fatal: path 'absent-marker.txt' does not exist in 'HEAD'\""},
		{qa.AcceptanceCase{CaseID: "delivery-whitebox", TestRef: "whitebox_delivered_test.go::TestWhiteboxDirectBehavior"}, workflow.CheckEvidence{GoTestName: "TestWhiteboxDirectBehavior", GoResult: "pass"}, "expected exact Go test TestWhiteboxDirectBehavior to pass; actual test=TestWhiteboxDirectBehavior result=pass exit=0"},
	}
	for _, item := range cases {
		kind := qa.ReviewBlackbox
		if item.item.TestRef != "" {
			kind = qa.ReviewWhitebox
		}
		value, err := portableComparison(kind, item.item, workflow.ExecutionFact{CaseID: item.item.CaseID, Operations: []workflow.ExecutionOperationFact{{Evidence: item.evidence}}})
		if err != nil || value.Result != qa.ExecutedPass || value.Comparison != item.comparison {
			t.Fatalf("lost actual native comparison: %+v %v", value, err)
		}
	}
}

func TestPortableComparisonRetainsActualExecutionFailures(t *testing.T) {
	t.Parallel()
	for _, item := range []struct {
		name   string
		c      qa.AcceptanceCase
		e      workflow.CheckEvidence
		actual string
	}{
		{"missing-delivery", qa.AcceptanceCase{CaseID: "delivery-blackbox"}, workflow.CheckEvidence{ExitCode: 128}, "exit=128"},
		{"mismatched-delivery", qa.AcceptanceCase{CaseID: "delivery-blackbox"}, workflow.CheckEvidence{StdoutText: "unexpected delivery\n"}, "unexpected delivery"},
		{"present-absent-artifact", qa.AcceptanceCase{CaseID: "missing-blackbox", Steps: "Read absent-marker.txt from the delivered HEAD"}, workflow.CheckEvidence{StdoutText: "artifact exists"}, "artifact exists"},
		{"wrong-whitebox-test", qa.AcceptanceCase{TestRef: "whitebox_delivered_test.go::TestWhiteboxDirectBehavior"}, workflow.CheckEvidence{GoResult: "pass", GoTestName: "AnotherTest"}, "actual test=AnotherTest"},
		{"whitebox-fail", qa.AcceptanceCase{TestRef: "whitebox_delivered_test.go::TestWhiteboxDirectBehavior"}, workflow.CheckEvidence{ExitCode: 1, GoResult: "fail", GoTestName: "TestWhiteboxDirectBehavior"}, "result=fail exit=1"},
		{"whitebox-unmatched", qa.AcceptanceCase{TestRef: "whitebox_delivered_test.go::TestWhiteboxDirectBehavior"}, workflow.CheckEvidence{GoResult: "not-executed"}, "result=not-executed"},
		{"whitebox-skip", qa.AcceptanceCase{TestRef: "whitebox_delivered_test.go::TestWhiteboxDirectBehavior"}, workflow.CheckEvidence{GoResult: "skip", GoTestName: "TestWhiteboxDirectBehavior"}, "result=skip"},
	} {
		t.Run(item.name, func(t *testing.T) {
			kind := qa.ReviewBlackbox
			if item.c.TestRef != "" {
				kind = qa.ReviewWhitebox
			}
			value, err := portableComparison(kind, item.c, workflow.ExecutionFact{Operations: []workflow.ExecutionOperationFact{{Evidence: item.e}}})
			if err != nil || value.Result != qa.ExecutedFail || !strings.Contains(value.Comparison, item.actual) {
				t.Fatalf("native failure became PASS or lost actual evidence: %+v %v", value, err)
			}
		})
	}
}

func TestPortableDesignUsesIssuedScriptContract(t *testing.T) {
	t.Parallel()
	for _, kind := range []qa.ReviewKind{qa.ReviewBlackbox, qa.ReviewWhitebox, qa.ReviewMerge} {
		t.Run(string(kind), func(t *testing.T) {
			input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec,
				Handler: definition.HandlerQADesign, Provider: "engine",
				Pending:    workflow.PendingAction{ActionID: "design", AttemptID: "attempt"},
				Validation: &workflow.ValidationInput{Handler: definition.HandlerQADesign}}
			input.Validation.Manifest.Binding.ReviewKind = kind
			var paths []string
			if kind == qa.ReviewWhitebox {
				input.Validation.Workspace = &workflow.NativeResource{Path: t.TempDir()}
				paths = []string{"whitebox_delivered_test.go"}
			}
			var facts []worker.LocationFact
			value, err := portableWorkerResult(input, map[string]bool{}, &facts)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(value)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := worker.DecodeSubmission(input, raw, paths, facts); err != nil {
				t.Fatal(err)
			}
			event, err := worker.DecodeResultWithFacts(input, "result", raw, definition.Digest(raw), paths, facts)
			if err != nil {
				t.Fatal(err)
			}
			for index, item := range value.(*worker.Design).Cases {
				oracle := event.Result.Validation.Manifest.Cases[index].Oracle
				if oracle != item.Oracle {
					t.Fatalf("the design changed the declared oracle to %q", oracle)
				}
			}
			checkPortableReview(t, *event.Result.Validation.Manifest)
		})
	}
}

func checkPortableReview(t *testing.T, manifest qa.AcceptanceManifest) {
	t.Helper()
	kind := manifest.Binding.ReviewKind
	input := workflow.WorkerInput{
		InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec,
		Handler: definition.HandlerQAReview, Provider: "engine",
		Pending:    workflow.PendingAction{ActionID: "review", AttemptID: "review-attempt"},
		Validation: &workflow.ValidationInput{Handler: definition.HandlerQAReview, Manifest: manifest, ReviewScope: qa.ScopeFull, Workspace: &workflow.NativeResource{Path: t.TempDir()}},
	}
	checked := map[string]bool{}
	var facts []worker.LocationFact
	result, err := portableWorkerResult(input, checked, &facts)
	if err != nil || !checked["review:"+string(kind)] {
		t.Fatal("review of the original design failed", err)
	}
	raw, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := worker.DecodeSubmission(input, raw, nil, facts); err != nil {
		t.Fatal(err)
	}
	event, err := worker.DecodeResultWithFacts(input, "review", raw, definition.Digest(raw), nil, facts)
	if err != nil {
		t.Fatal(err)
	}
	decisions := result.(*worker.CaseReview).CaseDecisions
	review := event.Result.Validation.Review
	if len(decisions) != 2 || review.Verdict() != qa.StatusPass {
		t.Fatal("review omitted a delivery or rejection case")
	}
	if decisions[0].Reason == decisions[1].Reason {
		t.Fatal("delivery and rejection require distinct reasons for their methods")
	}
	for index, decision := range decisions {
		item := manifest.Cases[index]
		record := review.CaseDecisions[index]
		if record.ID != item.CaseID || !strings.Contains(record.Reason, decision.Reason) {
			t.Fatal("decision lost its issued case or rationale", record)
		}
	}
	changed := slices.Clone(manifest.Cases)
	changed[0].TestRef, changed[0].Operations = changed[1].TestRef, changed[1].Operations
	input.Validation.Manifest.Cases = changed
	checked = map[string]bool{}
	if _, err := portableWorkerResult(input, checked, &facts); err == nil || checked["review:"+string(kind)] {
		t.Fatal("review silently approved another case's verification method")
	}
}

func TestPortableWhiteboxCasesObserveArtifacts(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	input := workflow.WorkerInput{Validation: &workflow.ValidationInput{Handler: definition.HandlerQADesign, Workspace: &workflow.NativeResource{Path: workspace}}}
	input.Validation.Manifest.Binding.ReviewKind = qa.ReviewWhitebox
	var facts []worker.LocationFact
	value, err := portableWorkerResult(input, map[string]bool{}, &facts)
	if err != nil {
		t.Fatal(err)
	}
	design := value.(*worker.Design)
	if len(design.Cases) != 2 || len(facts) != 1 {
		t.Fatalf("whitebox fixture requires two cases and their original read: %+v %+v", design, facts)
	}
	actual, err := os.ReadFile(filepath.Join(workspace, "whitebox_delivered_test.go"))
	if err != nil || !bytes.Equal(actual, facts[0].Content) || string(actual) != whiteboxDeliveredTestCode {
		t.Fatalf("delivered source differs from its original read: %s %v", actual, err)
	}
	symbols, err := qa.GoTestSymbols(facts[0].Paths[0], facts[0].Content)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"TestWhiteboxDirectBehavior", "TestWhiteboxMissingArtifact"}
	if len(symbols) != len(want) {
		t.Fatalf("fixture has unrelated test symbols: %v", symbols)
	}
	for index, item := range design.Cases {
		selection := item.Test
		if selection == nil || selection.Read != 1 || selection.Symbol != index+1 || symbols[index] != want[index] {
			t.Fatalf("case %d lost its original source/symbol binding: %+v %v", index, selection, symbols)
		}
	}
	if err := os.WriteFile(filepath.Join(workspace, "go.mod"), []byte("module portablefixture\n\ngo 1.22\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, item := range []struct {
		name, delivery string
		marker         bool
		selected       []string
		result         string
	}{
		{"valid-artifacts", "delivery\n", false, symbols, "pass"},
		{"wrong-delivery", "wrong\n", false, symbols[:1], "fail"},
		{"present-missing-artifact", "delivery\n", true, symbols[1:], "fail"},
	} {
		t.Run(item.name, func(t *testing.T) {
			if err := os.WriteFile(filepath.Join(workspace, "delivery.txt"), []byte(item.delivery), 0600); err != nil {
				t.Fatal(err)
			}
			if item.marker {
				if err := os.WriteFile(filepath.Join(workspace, "absent-marker.txt"), []byte("existing artifact\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			argv := []string{"go", "test", "-timeout=0", "-count=1", "-run", "^(" + strings.Join(item.selected, "|") + ")$", "-json", "."}
			command := exec.Command(argv[0], argv[1:]...)
			command.Dir = workspace
			var stdout, stderr bytes.Buffer
			command.Stdout, command.Stderr = &stdout, &stderr
			err := command.Run()
			code := 0
			if err != nil {
				if exit, ok := err.(*exec.ExitError); ok {
					code = exit.ExitCode()
				} else {
					t.Fatal(err)
				}
			}
			t.Logf("argv=%q cwd=%q exit=%d stdout=%s stderr=%s", argv, workspace, code, &stdout, &stderr)
			if (code == 0) != (item.result == "pass") {
				t.Fatalf("selected %v execution result differs: exit=%d", item.selected, code)
			}
			observed := map[string]string{}
			output := map[string]string{}
			decoder := json.NewDecoder(&stdout)
			for decoder.More() {
				var event struct{ Action, Test, Output string }
				if err := decoder.Decode(&event); err != nil {
					t.Fatal(err)
				}
				output[event.Test] += event.Output
				if event.Test != "" && (event.Action == "pass" || event.Action == "fail") {
					observed[event.Test] = event.Action
				}
			}
			for _, name := range item.selected {
				if observed[name] != item.result {
					t.Fatalf("selected test %s did not report %s: %v", name, item.result, observed)
				}
			}
		})
	}
}
