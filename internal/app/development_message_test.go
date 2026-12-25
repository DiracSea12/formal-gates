package app

import (
	"encoding/xml"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
)

// projectHistory lists the messages of the user's own line of history, oldest
// first. For Git these are the commits HEAD went through, delivery included.
func projectHistory(t *testing.T, d *validationDriver, runner vcs.Runner) []string {
	t.Helper()
	root := d.f.root
	var messages []string
	switch d.f.vcs.Name() {
	case "git":
		out, err := runner.Run(root, "git", "log", "--walk-reflogs", "-z", "--format=%B")
		if err != nil {
			t.Fatal(err)
		}
		for _, message := range strings.Split(out, "\x00") {
			messages = append(messages, strings.TrimSpace(message))
		}
		slices.Reverse(messages)
	case "svn":
		var log struct {
			Entries []struct {
				Message string `xml:"msg"`
			} `xml:"logentry"`
		}
		body, err := runner.RunRaw(root, "svn", nil, "log", "--xml", "-r", "1:HEAD", "^/trunk")
		if err == nil {
			err = xml.Unmarshal(body, &log)
		}
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range log.Entries {
			messages = append(messages, entry.Message)
		}
	case "p4":
		out, err := runner.Run(root, "p4", "-ztag", "-F", "%change%", "changes", "-s", "submitted", "//depot/main/...")
		if err != nil {
			t.Fatal(err)
		}
		changes := strings.Fields(out)
		slices.Reverse(changes)
		for _, change := range changes {
			description, err := runner.Run(root, "p4", "-ztag", "-F", "%Description%", "change", "-o", change)
			if err != nil {
				t.Fatal(err)
			}
			messages = append(messages, strings.TrimSpace(strings.ReplaceAll(description, "\r\n", "\n")))
		}
	}
	return messages
}

// deliverWithRepair completes a run of two serial batches whose first batch
// needs one repair. freeze advances the run over its first commit.
func deliverWithRepair(t *testing.T, d *validationDriver, freeze func()) {
	t.Helper()
	p := commandPlan()
	first, second := p.Batches[0], p.Batches[0]
	first.Deliverable = "校验命令参数"
	second.ID, second.DependsOn, second.Deliverable = "report", []string{first.ID}, "输出校验结果"
	second.Subtasks = []developmentplan.DevelopmentSubtask{{ID: "report-body", Description: "implement report"}}
	p.Batches = []developmentplan.DevelopmentBatch{first, second}
	passPreDevelopmentReviews(t, d, p)
	d.confirmRoute(routeDecisionForGates([]string{"quality"}))
	d.drive()
	develop := func(batch string) {
		id, in := planBatchAction(d, batch)
		if err := os.WriteFile(filepath.Join(in.Workspace.Path, "app.go"), []byte("package command\n\n// "+batch+"\nfunc Valid(s string) bool { return s != \"\" }\n"), 0644); err != nil {
			t.Fatal(err)
		}
		d.recordBusinessResult(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Development: batchEvidence(in)})
	}
	develop(first.ID)
	freeze()
	failDevelopmentGate(d, "quality", "P1")
	repairDevelopmentGate(d, "package command\n\nfunc Valid(s string) bool { return len(s) > 0 }\n")
	passDevelopmentBatchGates(d)
	develop(second.ID)
	d.drive()
	for d.run.Status != "COMPLETE" {
		id, in := d.gateAction("quality")
		d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS"})
		d.drive()
	}
}

// losesFirstFreeze reopens a Git run whose program stopped after its first
// development commit, before recording it.
func losesFirstFreeze(t *testing.T, d *validationDriver) func() {
	return func() {
		runner := &mergeInterruption{Runner: vcs.ExecRunner{}, point: "candidate"}
		testkit.WithVCSRunner(d.f.root, runner)
		d.f.vcs = vcs.New(d.f.root, runner)
		func() {
			defer func() { _ = recover() }()
			_, _ = d.f.Drive()
		}()
		if !runner.interrupted {
			t.Fatal("the first freeze was not interrupted")
		}
		testkit.WithVCSRunner(d.f.root, vcs.ExecRunner{})
		d.reopen()
		d.drive()
	}
}

// Development commits stay in the user's history where the delivery adds no
// commit of its own, so each says what it brings.
func TestDevelopmentCommitsSayWhatTheyBring(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, name := range []string{"git", "svn", "p4"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var d *validationDriver
			var runner vcs.Runner = vcs.ExecRunner{}
			var freeze func()
			if name == "git" {
				d = nativeMasterDriver(t)
				freeze = losesFirstFreeze(t, d)
			} else {
				native, recorded := startNativeProviderDriver(t, name)
				d, runner = native, recorded
				freeze = func() {
					recorded.interruptOperation = "candidate"
					if _, err := d.f.Drive(); !recorded.lost {
						t.Fatalf("the response to the first freeze was not lost: %v", err)
					}
					recorded.interruptOperation = ""
					reopenNativeProviderDriver(t, d, name, recorded)
					d.drive()
				}
			}
			started := len(projectHistory(t, d, runner))
			deliverWithRepair(t, d, freeze)

			history := projectHistory(t, d, runner)[started:]
			t.Logf("history: %q", history)
			var titles []string
			for _, message := range history {
				title, identity, _ := strings.Cut(message, "\n\n")
				if strings.HasPrefix(identity, "formal-gates candidate "+d.run.RunID+" ") {
					titles = append(titles, title)
				}
			}
			if want := []string{"校验命令参数", "修复检查发现的问题", "输出校验结果"}; !slices.Equal(titles, want) {
				t.Errorf("development commits = %q, want %q", titles, want)
			}
			if name != "git" && len(history) != 3 {
				t.Errorf("the project history gained %d commits, want its 3 development commits", len(history))
			}
		})
	}
}

// Projects have hooks that put a task number or an identifier into the user's
// commit messages; a run develops, resumes and delivers beside them.
func TestRunDeliversBesideProjectCommitHooks(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	d := nativeMasterDriver(t)
	for name, script := range map[string]string{
		"prepare-commit-msg": "#!/bin/sh\nprintf '[TASK-7] %s\\n' \"$(cat \"$1\")\" > \"$1\"\n",
		"commit-msg":         "#!/bin/sh\nprintf '\\nChange-Id: I0123456789\\n' >> \"$1\"\n",
	} {
		if err := os.WriteFile(filepath.Join(d.f.root, ".git", "hooks", name), []byte(script), 0755); err != nil {
			t.Fatal(err)
		}
	}
	deliverWithRepair(t, d, losesFirstFreeze(t, d))

	delivered, err := d.f.vcs.Message(d.run.PromotedSnapshot)
	if err != nil || !strings.HasPrefix(delivered, "命令\n\n"+deliveryMark+d.run.RunID) {
		t.Fatalf("delivered commit message = %q, %v", delivered, err)
	}
}

// The project's own working copy keeps its earlier revision when the program
// stops between the commit and the update that follows it. That is not a move
// by the user, so the start finds its commit and finishes.
func TestProjectWorkspaceStartResumesAfterItsCommit(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	root, _, runner := nativeProviderFixture(t, "svn")
	native := vcs.NewNative(root, "svn", runner)
	commit := func(body string) string {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, "app.go"), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		if err := native.Commit("fixture change", "HEAD"); err != nil {
			t.Fatal(err)
		}
		identity, err := native.Resolve()
		if err != nil {
			t.Fatal(err)
		}
		return identity
	}
	start := commit("package command // accepted\n")
	current := commit("package command // later\n")
	resource := workflow.NativeResource{ID: "project", Owner: "run", Role: "development", Path: root, Source: current, Identity: current, Status: "READY", Borrowed: true}
	params := workflow.WorkspaceParameters{Resource: resource, Start: start}
	intent := workflow.HostActionIntent{ActionID: "workspace-start", PayloadDigest: "accepted-start"}
	state := &workflow.State{RunID: "run", VCSName: "svn", IntakeConfirmationReceipt: &workflow.IntakeConfirmationReceipt{}}
	f := &Application{root: root, vcs: native, admission: *testAdmission(t, root, "run", "sha256:workspace-package", fixtureProvider)}
	runner.interruptOperation = "workspace"
	if _, _, err := f.startWorkspace(state, intent, params, true, new(bool)); err == nil || !runner.lost {
		t.Fatalf("the response to the start commit was not lost: %v", err)
	}

	result, done, err := f.startWorkspace(state, intent, params, true, new(bool))
	if err != nil || !done || result.Workspace == nil {
		t.Fatalf("the committed start did not finish: done=%t %v", done, err)
	}
	identity := result.Workspace.Resource.Identity
	if count, err := native.CommitCount(current, identity); err != nil || count != 1 {
		t.Fatalf("the start made %d commits: %v", count, err)
	}
	if message, err := native.Message(identity); err != nil || message != "准备本次开发的起始内容\n\nformal-gates workspace run workspace-start accepted-start" {
		t.Fatalf("start commit message = %q, %v", message, err)
	}
}
