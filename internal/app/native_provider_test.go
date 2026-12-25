package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/settings"
	"formal-gates/internal/testservice"
)

func nativeFixtureDirectory(t *testing.T) string {
	t.Helper()
	if evidence := os.Getenv("NATIVE_VCS_EVIDENCE"); evidence != "" {
		path, err := os.MkdirTemp(evidence, strings.ReplaceAll(t.Name(), "/", "-")+"-")
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("native fixture: %s", path)
		return path
	}
	return t.TempDir()
}

// deliveryMark opens the line of a delivery message that names its run.
const deliveryMark = "formal-gates 流程："

type nativeProviderRunner struct {
	port, user, client  string
	tickets             string
	server              *testservice.Service
	log                 *os.File
	lost                bool
	interruptedMessage  string
	interruptDelivery   bool
	interruptOperation  string
	deliverySubmissions []string
	synchronizations    int
}

func (r *nativeProviderRunner) Run(dir, command string, args ...string) (string, error) {
	b, e := r.RunRaw(dir, command, nil, args...)
	return strings.TrimSpace(string(b)), e
}
func (r *nativeProviderRunner) RunRaw(dir, command string, input []byte, args ...string) ([]byte, error) {
	if command == "p4" {
		prefix := []string{"-p", r.port, "-u", r.user}
		hasClient := false
		for i := 0; i < len(args) && strings.HasPrefix(args[i], "-"); i++ {
			if args[i] == "-c" {
				hasClient = true
				break
			}
			if args[i] == "-p" || args[i] == "-u" || args[i] == "-C" {
				i++
			}
		}
		if !hasClient && r.client != "" {
			prefix = append(prefix, "-c", r.client)
		}
		args = append(prefix, args...)
	}
	start := time.Now()
	var body []byte
	var err error
	if command == "p4" {
		absolute, pathErr := filepath.Abs(dir)
		if pathErr != nil {
			return nil, pathErr
		}
		cmd := exec.Command(command, append([]string{"-d", absolute}, args...)...)
		cmd.Dir, cmd.Stdin = dir, bytes.NewReader(input)
		cmd.Env = append(os.Environ(), "P4PORT="+r.port, "P4TICKETS="+r.tickets)
		body, err = cmd.Output()
		if err != nil {
			detail := err.Error()
			if exit, ok := err.(*exec.ExitError); ok && len(exit.Stderr) != 0 {
				detail = strings.TrimSpace(string(exit.Stderr))
			}
			err = fmt.Errorf("%s: cwd=%q argv=%q: %s", command, dir, cmd.Args, detail)
		}
	} else {
		body, err = (vcs.ExecRunner{}).RunRaw(dir, command, input, args...)
	}
	fmt.Fprintf(r.log, "%s %q dir=%q stdin=%q elapsed=%s error=%v\nstdout=%q\n", command, args, dir, input, time.Since(start), err, body)
	if command == "svn" && len(args) > 0 && args[0] == "update" || command == "p4" && slices.Contains(args, "sync") {
		r.synchronizations++
	}
	operationMessages := slices.Clone(args)
	if command == "svn" && args[0] == "commit" {
		operationMessages = append(operationMessages, string(input))
	}
	if command == "p4" && slices.Contains(args, "submit") && slices.Contains(args, "-i") {
		if _, description, ok := strings.Cut(string(input), "Description:\n\t"); ok {
			if message, _, ok := strings.Cut(description, "\nFiles:"); ok {
				operationMessages = append(operationMessages, strings.ReplaceAll(message, "\n\t", "\n"))
			}
		}
	}
	for _, arg := range operationMessages {
		delivery := strings.Contains(arg, deliveryMark)
		if delivery {
			r.deliverySubmissions = append(r.deliverySubmissions, arg)
		}
		interrupted := delivery && r.interruptDelivery || r.interruptOperation != "" && strings.Contains(arg, "formal-gates "+r.interruptOperation+" ")
		if err == nil && !r.lost && interrupted {
			r.lost = true
			r.interruptedMessage = arg
			return nil, fmt.Errorf("fixture lost completed native response")
		}
	}
	return body, err
}

const nativeInputCallerSource = "package main\nimport(\"command\";\"os\")\nfunc main(){if len(os.Args)!=2 || !command.Valid(os.Args[1]){os.Exit(2)}}\n"

func nativeInputCommand(argument string) []string {
	return []string{"go", "run", "-buildvcs=false", "./.gates/input-call", argument}
}

func TestNativeProviderInputCommandPreservesInputIdentity(t *testing.T) {
	root := t.TempDir()
	for path, body := range map[string]string{
		"go.mod":                    "module command\n\ngo 1.22\n",
		"app.go":                    "package command\nfunc Valid(s string) bool { return s != \"\" }\n",
		".gates/input-call/main.go": nativeInputCallerSource,
	} {
		target := filepath.Join(root, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	for _, argument := range []string{"valid", ""} {
		command := nativeInputCommand(argument)
		body, err := (vcs.ExecRunner{}).RunRaw(root, command[0], nil, command[1:]...)
		t.Logf("argv=%q stdout=%q error=%v", command, body, err)
		if argument == "valid" && err != nil {
			t.Fatal("public caller rejected valid input", err)
		}
		if argument == "" && (err == nil || !strings.Contains(err.Error(), "exit status 2")) {
			t.Fatal("public caller did not reject the actual empty argument", err)
		}
	}
}

func nativeProviderFixture(t *testing.T, name string) (string, string, *nativeProviderRunner) {
	t.Helper()
	requireNativeVCSTools(t, name)
	directory := os.Getenv("NATIVE_VCS_EVIDENCE")
	if directory == "" {
		directory = nativeFixtureDirectory(t)
	}
	log, err := os.Create(filepath.Join(directory, strings.ReplaceAll(t.Name(), "/", "-")+".native-commands.log"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { log.Close() })
	runner := &nativeProviderRunner{log: log}
	root := filepath.Join(nativeFixtureDirectory(t), "main")
	command := func(dir, cmd string, args ...string) string {
		t.Helper()
		out, err := runner.Run(dir, cmd, args...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if name == "svn" {
		repo := filepath.Join(nativeFixtureDirectory(t), "repository")
		command("", "svnadmin", "create", repo)
		repositoryURL := (&url.URL{Scheme: "file", Path: "/" + strings.TrimPrefix(filepath.ToSlash(repo), "/")}).String()
		command("", "svn", "mkdir", repositoryURL+"/trunk", "-m", "fixture trunk")
		command("", "svn", "checkout", repositoryURL+"/trunk", root)
	} else {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := listener.Addr().String()
		listener.Close()
		serverRoot := nativeFixtureDirectory(t)
		server := exec.Command("p4d", "-r", serverRoot, "-p", port)
		server.Stdout, server.Stderr = log, log
		owned, err := testservice.Start(server)
		if err != nil {
			t.Fatal(err)
		}
		runner.server = owned
		t.Cleanup(func() { _ = owned.Stop() })
		runner.port, runner.user, runner.client = port, "fixture", "main"
		runner.tickets = filepath.Join(serverRoot, "tickets")
		ready := false
		for i := 0; i < 50; i++ {
			if _, err := runner.Run("", "p4", "info"); err == nil {
				ready = true
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if !ready {
			t.Fatal("private p4d did not start")
		}
		const password = "Fixture-Local-73!Password"
		if _, err := runner.RunRaw("", "p4", []byte(password+"\n"+password+"\n"), "passwd"); err != nil {
			t.Fatal(err)
		}
		if _, err := runner.RunRaw("", "p4", []byte(password+"\n"), "login"); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(root, 0755); err != nil {
			t.Fatal(err)
		}
		spec := "Client: main\nOwner: fixture\nRoot: " + root + "\nLineEnd: unix\nView:\n\t//depot/main/... //main/...\n"
		if _, err := runner.RunRaw(root, "p4", []byte(spec), "client", "-i"); err != nil {
			t.Fatal(err)
		}
	}
	for path, body := range map[string]string{"go.mod": "module command\n\ngo 1.22\n", "app.go": "package command\nfunc Valid(s string) bool { return s != \"\" }\n", ".gates/requirements.md": validationDocument, ".gates/input-call/main.go": nativeInputCallerSource} {
		target := filepath.Join(root, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	p := vcs.NewNative(root, name, runner)
	if err := p.Track([]string{"go.mod", "app.go", ".gates/requirements.md", ".gates/input-call/main.go"}); err != nil {
		t.Fatal(err)
	}
	if name == "svn" {
		command(root, "svn", "propset", "svn:ignore", "config.json\nconfig.json.lock", ".gates")
	}
	if err := p.Commit("fixture project", "HEAD"); err != nil {
		t.Fatal(err)
	}
	base, err := p.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	return root, base, runner
}
func startNativeProviderDriver(t *testing.T, name string) (*validationDriver, *nativeProviderRunner) {
	t.Helper()
	root, base, runner := nativeProviderFixture(t, name)
	ensureEditableConfiguration(t, root)
	revision := fmt.Sprintf("%x", sha256.Sum256([]byte(validationDocument)))
	receipt := testReceipt()
	receipt.RequirementSource, receipt.Artifacts[0].Path = ".gates/requirements.md", ".gates/requirements.md"
	receipt.RequirementRevision, receipt.Artifacts[0].Revision = revision, revision
	if err := CompleteIntakeClarification(&receipt); err != nil {
		t.Fatal(err)
	}
	f, run, err := startWithSelectedIntake(t, StartOptions{Root: testkit.WithVCSRunner(root, runner), Capacity: 16, Admission: testAdmission(t, root, "candidate", "sha256:package", fixtureProvider), Request: StartRequest{VCS: name, RunID: "validation", Provider: fixtureProvider, BaseSnapshot: base, IntakeConfirmationReceipt: receipt}})
	if err != nil {
		t.Fatal(err)
	}
	d := &validationDriver{t: t, f: f, run: run, revision: revision, git: f.vcs}
	d.drive()
	return d, runner
}
func reopenNativeProviderDriver(t *testing.T, d *validationDriver, name string, runner *nativeProviderRunner) {
	t.Helper()
	testkit.WithVCSRunner(d.f.root, runner)
	d.reopen()
	if d.f.vcs.Name() != name {
		t.Fatalf("reopened provider = %s, want %s", d.f.vcs.Name(), name)
	}
}

// requireNativeVCSTools fails an end-to-end test whose local client or private
// server is missing, so an unverified provider never reports success.
func requireNativeVCSTools(t *testing.T, name string) {
	t.Helper()
	tools := map[string][]string{"git": {"git"}, "svn": {"svn", "svnadmin"}, "p4": {"p4", "p4d"}}[name]
	for _, tool := range tools {
		if _, err := exec.LookPath(tool); err != nil {
			t.Fatalf("end-to-end %s tests need %s on PATH: %v", name, tool, err)
		}
	}
}

// Startup metadata and persisted state carry the selected native provider into
// reopened workspace planning and creation on real repositories.
func TestStartPersistsSelectedVCS(t *testing.T) {
	requireEndToEnd(t)
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, name := range []string{"git", "svn", "p4"} {
		t.Run(name, func(t *testing.T) {
			requireNativeVCSTools(t, name)
			var root, base, requirement string
			var runner vcs.Runner
			if name == "git" {
				root = nativeFixtureDirectory(t)
				base = snapshotRepoCommits(t, root)[0]
				requirement = "requirements.md"
			} else {
				var nativeRunner *nativeProviderRunner
				root, base, nativeRunner = nativeProviderFixture(t, name)
				runner = nativeRunner
				if name == "p4" {
					t.Setenv("P4PORT", nativeRunner.port)
					t.Setenv("P4USER", nativeRunner.user)
					t.Setenv("P4CLIENT", nativeRunner.client)
					t.Setenv("P4TICKETS", nativeRunner.tickets)
				}
				requirement = ".gates/requirements.md"
			}
			admission := testAdmission(t, root, "candidate", "sha256:package", fixtureProvider)
			inputs := []string{name, strings.ToUpper(name)}
			if name == "git" {
				inputs = append([]string{""}, inputs...)
			}
			for i, input := range inputs {
				preview, err := prepareIdentifiedIntake(t, root, requirement, "", nil, true)
				if err != nil {
					t.Fatal(err)
				}
				runID := fmt.Sprintf("selected-%s-%d", name, i)
				f, _, err := startWithSelectedIntake(t, StartOptions{Root: testkit.WithVCSRunner(root, runner), ArtifactRoot: root, Capacity: 16, Admission: admission, Request: StartRequest{VCS: input, RunID: runID, BaseSnapshot: base, IntakeConfirmationReceipt: preview.IntakeCandidate}})
				if err != nil {
					t.Fatalf("start with VCS %q: %v", input, err)
				}
				request, err := f.request()
				if err != nil || request.VCS != name || f.vcs.Name() != name || request.BaseSnapshot != base {
					t.Fatalf("persisted request for VCS %q: %+v, %v; provider %s", input, request, err, f.vcs.Name())
				}
				statePath := filepath.Join(f.stateDir, "state.json")
				body, err := os.ReadFile(statePath)
				if err != nil {
					t.Fatal(err)
				}
				var persisted struct {
					Content workflow.State `json:"content"`
				}
				if err := json.Unmarshal(body, &persisted); err != nil {
					t.Fatal(err)
				}
				if persisted.Content.VCSName != name || persisted.Content.NativeVCS() != name || persisted.Content.BaseSnapshot != base {
					t.Fatalf("persisted native identity for VCS %q: %s %s %s", input, persisted.Content.VCSName, persisted.Content.NativeVCS(), persisted.Content.BaseSnapshot)
				}
				reopened, err := testDependencies().Open(root, runID)
				if err != nil {
					t.Fatal(err)
				}
				snapshot, err := reopened.engine.Load()
				if err != nil || snapshot.State.VCSName != name || reopened.vcs.Name() != name {
					t.Fatalf("reopen VCS %q: %+v, %v", input, snapshot, err)
				}
				handle := vcs.PlanWorkspace(snapshot.State.NativeVCS(), base, runID, "candidate")
				if handle.Source != base || name == "svn" && handle.URL == "" || name == "p4" && (handle.Client == "" || handle.Depot == "") {
					t.Fatalf("workspace handle for VCS %q: %+v", input, handle)
				}
				workspace := filepath.Join(nativeFixtureDirectory(t), "candidate-"+runID)
				if err := reopened.vcs.CreateWorkspace(workspace, base, "formal-gates workspace "+runID, handle); err != nil {
					t.Fatalf("create reopened VCS %q workspace: %v", input, err)
				}
				identity, exists, err := reopened.vcs.ObservedWorkspace(workspace, base, "formal-gates workspace "+runID, handle)
				if err != nil || !exists || identity == "" {
					t.Fatalf("native copy lineage for VCS %q: %s %t %v", input, identity, exists, err)
				}
				t.Logf("input VCS=%q request/state/reopened provider=%s handle=%+v", input, name, handle)
			}
		})
	}
}

func TestStartRejectsUnsupportedNativeVCS(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	verifiedStartFixture(t, root)
	_, _, err := startWithSelectedIntake(t, StartOptions{Root: root, Admission: testAdmission(t, root, "candidate", "sha256:package", fixtureProvider), Request: StartRequest{VCS: "unsupported-vcs", RunID: "bad-vcs", BaseSnapshot: testkit.FrozenSnapshot, IntakeConfirmationReceipt: testReceipt()}})
	if err == nil || !strings.Contains(err.Error(), `unsupported VCS "unsupported-vcs"`) {
		t.Fatalf("unsupported native provider was accepted: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(root, EngineNamespace, "bad-vcs")); !os.IsNotExist(statErr) {
		t.Fatalf("rejected start created a run directory: %v", statErr)
	}
}

func nativeIncompleteState(t *testing.T, d *validationDriver, operation string, interruptedMessage ...string) workflow.HostActionIntent {
	t.Helper()
	state := driverState(t, d)
	for _, intent := range state.PendingHostActions {
		if intent.Adapter == nil || string(intent.Adapter.Operation) != operation {
			continue
		}
		if len(interruptedMessage) != 0 && !vcs.NamesOperation(interruptedMessage[0], nativeOperation(strings.TrimPrefix(operation, "op."), state, intent)) {
			continue
		}
		if _, accepted := state.HostActionReceipts[intent.ActionID]; accepted {
			continue
		}
		if len(state.HostActionFailures[intent.ActionID]) != 0 || !state.NativeActionWritable(intent, d.f.definition) {
			t.Fatal("observed effect lost its original execution responsibility")
		}
		if directory := os.Getenv("NATIVE_VCS_EVIDENCE"); directory != "" {
			body, err := json.MarshalIndent(state, "", "  ")
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(directory, strings.ReplaceAll(t.Name(), "/", "-")+"-"+operation+"-incomplete-state.json")
			if err := os.WriteFile(path, body, 0644); err != nil {
				t.Fatal(err)
			}
		}
		return intent
	}
	t.Fatal("lost response has no original pending native intent")
	return workflow.HostActionIntent{}
}

func nativeWhiteboxReady(t *testing.T, d *validationDriver) {
	t.Helper()
	nativeWhiteboxCandidate(t, d)
	passNativeWork(t, d, definition.HandlerQAExecution, definition.HandlerGate)
}

// nativeWhiteboxCandidate completes development and both case sets, and leaves
// the executions and the gate of the final candidate open.
func nativeWhiteboxCandidate(t *testing.T, d *validationDriver) {
	t.Helper()
	dev, di := d.action("engine.development.batch.v6")
	design, qi := d.action("engine.qa.design.v6")
	if len(d.run.PendingActions) != 2 {
		t.Fatal("development and blackbox design are not concurrent")
	}
	manifest := simpleManifest(qi)
	for i := range manifest.Cases {
		test := "TestValid"
		if manifest.Cases[i].CaseID == "invalid" {
			test = "TestInvalid"
		}
		manifest.Cases[i].PublicEntry = "public Valid input function"
		manifest.Cases[i].Steps = "invoke the reviewed public input contract test " + test
		manifest.Cases[i].Operations = []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{"go", "test", "-timeout=0", "-count=1", "-buildvcs=false", "-run", "^" + test + "$", "."}}}
	}
	d.business(design, workflow.ValidationResult{Binding: qi.Binding, Status: "PASS", Manifest: &manifest})
	d.drive()
	id, in := d.action("engine.qa.review.rationale.v2")
	review := approvedReview(manifest)
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Review: &review})
	d.drive()
	if err := os.WriteFile(filepath.Join(di.Workspace.Path, "app.go"), []byte("package command\nfunc Valid(s string) bool { return len(s) > 1 }\n"), 0644); err != nil {
		t.Fatal(err)
	}
	d.business(dev, workflow.ValidationResult{Binding: di.Binding, Status: "PASS", Development: batchEvidence(di)})
	d.drive()
	id, in = d.action("engine.qa.design.v6")
	if in.Manifest.Binding.ReviewKind != qa.ReviewWhitebox {
		t.Fatal("whitebox authoring not selected")
	}
	manifest = in.Manifest
	for _, row := range []struct{ id, scenario, ref string }{{"white-success", "SUCCESS", "TestValid"}, {"white-misuse", "MISUSE", "TestInvalid"}} {
		manifest.Cases = append(manifest.Cases, qa.AcceptanceCase{CaseID: row.id, Scenario: row.scenario, TestRef: "app_test.go::" + row.ref, Oracle: "specified input outcome"})
		manifest.Edges = append(manifest.Edges, qa.CoverageEdge{SourceID: "REQ-001", PointID: "AC-001", CaseID: row.id})
	}
	body := "package command\nimport \"testing\"\nfunc TestValid(t *testing.T){if !Valid(\"ok\"){t.Fatal(\"valid input\")}}\nfunc TestInvalid(t *testing.T){if Valid(\"\"){t.Fatal(\"invalid input\")}}\n"
	if err := os.WriteFile(filepath.Join(in.Workspace.Path, "app_test.go"), []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Manifest: &manifest, Development: &workflow.DevelopmentEvidence{Paths: []string{"app_test.go"}}})
	d.drive()
	id, in = d.action("engine.qa.review.rationale.v2")
	review = approvedReview(manifest)
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Review: &review})
	d.drive()
	if d.run.Validation.Candidate == nil {
		t.Fatal("final native candidate not frozen")
	}
	if len(d.run.PendingActions) != 3 {
		t.Fatal("blackbox/whitebox/quality did not issue together")
	}
	for _, input := range d.run.ValidationInputs {
		if input.Handler == "engine.qa.execution.v4" || input.Handler == "engine.gate.v3" {
			if _, err := (vcs.ExecRunner{}).Run(input.Workspace.Path, "go", "test", "-timeout=0", "-buildvcs=false", "./..."); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// passNativeWork passes every action of the given handlers, and leaves the
// drive that follows the last open action of the run to the test.
func passNativeWork(t *testing.T, d *validationDriver, handlers ...string) {
	t.Helper()
	for {
		var id string
		for action, input := range d.run.ValidationInputs {
			if slices.Contains(handlers, input.Handler) {
				id = action
				break
			}
		}
		if id == "" {
			return
		}
		input := d.run.ValidationInputs[id]
		result := workflow.ValidationResult{Binding: input.Binding, Status: "PASS"}
		if input.Handler == definition.HandlerQAExecution {
			report := executionFor(input)
			result.Execution = &report
			result = nativeExecutionResult(input, result)
		}
		if len(d.run.ValidationInputs) == 1 {
			d.recordBusinessResult(id, result)
			return
		}
		d.business(id, result)
		d.drive()
	}
}

func recordNativeRoute(d *validationDriver, route developmentplan.RouteDecision) {
	d.t.Helper()
	d.configureRoute(&route)
	candidate, err := d.f.prepareReviewDecisions([]ControlInput{planDecision(d.t, d.run, "CONFIRM")})
	if err != nil {
		d.t.Fatal(err)
	}
	accepted, run, err := submitDirectUser(d.t, d.f, candidate.Event)
	if err != nil || accepted.Status != "ACCEPTED" {
		d.t.Fatal("original route decision was not accepted", accepted, err)
	}
	d.run = run
}

func TestNativeProviderPublicCandidatePromotionAndCleanup(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, name := range []string{"svn", "p4"} {
		for _, lost := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/lost=%t", name, lost), func(t *testing.T) {
				t.Parallel()
				d, runner := startNativeProviderDriver(t, name)
				passPreDevelopmentReviews(t, d, commandPlan())

				recordNativeRoute(d, routeDecisionForGates([]string{"blackbox", "whitebox", "quality"}))
				var workspaceIntent workflow.HostActionIntent

				if lost {
					runner.interruptOperation = "workspace"
					if _, err := d.f.Drive(); err == nil || !runner.lost {
						t.Fatalf("completed workspace response not lost: %v", err)
					}
					workspaceIntent = nativeIncompleteState(t, d, "op.workspace", runner.interruptedMessage)
					reopenNativeProviderDriver(t, d, name, runner)
					runner.interruptOperation, runner.lost = "", false
				}
				d.drive()
				if lost {
					receipt := driverState(t, d).HostActionReceipts[workspaceIntent.ActionID]
					if receipt.Status != workflow.HostActionStatusExecuted || receipt.PayloadDigest != workspaceIntent.PayloadDigest {
						t.Fatal("reopened workspace did not settle its original operation", receipt)
					}
				}
				record := filepath.Join(d.f.root, "owner-notes.md")
				if err := os.WriteFile(record, []byte("owner decisions\n"), 0600); err != nil {
					t.Fatal(err)
				}
				if err := d.f.RecordWorkspaceWrites(workflow.WorkspaceWriter{Session: "owner"}, []string{record}); err != nil {
					t.Fatal(err)
				}
				if err := d.f.vcs.Track([]string{"owner-notes.md"}); err != nil {
					t.Fatal(err)
				}
				nativeWhiteboxReady(t, d)
				candidate := d.run.Validation.Candidate.Identity
				digest := d.run.Validation.Candidate.Digest
				runner.interruptDelivery = lost
				_, err := d.f.PrepareCandidate("verified native candidate")
				var original workflow.HostActionIntent
				if lost {
					if err == nil || !runner.lost {
						t.Fatalf("native completed delivery response not lost: %v", err)
					}
					original = nativeIncompleteState(t, d, "op.candidate")
					reopenNativeProviderDriver(t, d, name, runner)
				} else if err != nil {
					t.Fatal(err)
				}
				errors := make(chan error, 2)
				for i := 0; i < 2; i++ {
					go func() { _, err := d.f.PrepareCandidate("verified native candidate"); errors <- err }()
				}
				for i := 0; i < 2; i++ {
					if err := <-errors; err != nil {
						t.Fatal(err)
					}
				}
				state := driverState(t, d)
				if state.CandidatePromotion == nil || state.CandidatePromotion.Provider != name || state.PromotedDigest != digest {
					t.Fatal("promotion receipt lost native provider/full digest")
				}
				proof := state.CandidatePromotion
				if proof.Source != candidate || proof.SourceDigest != digest || proof.FinalDigest != digest || lost && proof.OperationID != original.ActionID {
					t.Fatalf("promotion did not preserve the original candidate/operation: %+v", proof)
				}
				retained := state.ReconciledEffects[proof.OperationID].Intent
				if retained == nil || retained.ActionID != proof.OperationID {
					t.Fatal("promotion did not retain its settled original intent")
				}
				var params workflow.CandidateParameters
				if err := decodeNativeParams(*retained, &params); err != nil || params.Promotion == nil {
					t.Fatalf("promotion has no original signed parameters: %v", err)
				}
				if len(runner.deliverySubmissions) != 1 || runner.deliverySubmissions[0] != params.Promotion.Message {
					t.Fatalf("native submitted another operation: %q", runner.deliverySubmissions)
				}
				count, err := d.f.vcs.CommitCount(proof.TargetStart.Head, proof.Final)
				if err != nil || count != 1 {
					t.Fatalf("delivery history does not have one native commit: %d %v", count, err)
				}
				before, syncs := len(runner.deliverySubmissions), runner.synchronizations
				if _, err := d.f.PrepareCandidate("verified native candidate"); err != nil || len(runner.deliverySubmissions) != before || runner.synchronizations != syncs {
					t.Fatalf("repeated promotion performed another native writer: %v", err)
				}
				if lost {
					runner.interruptDelivery = false
					runner.interruptOperation, runner.lost = "cleanup", false
					if _, err := d.f.Drive(); err == nil || !runner.lost {
						t.Fatalf("completed cleanup response not lost: %v", err)
					}
					nativeIncompleteState(t, d, "op.cleanup")
					reopenNativeProviderDriver(t, d, name, runner)
					runner.interruptOperation = ""
				}
				d.drive()
				if d.run.Status != "COMPLETE" {
					t.Fatalf("native cleanup not complete: %+v", d.run.Next)
				}
				if d.run.Termination == nil || d.run.Termination.CandidatePromotion == nil || !reflect.DeepEqual(*d.run.Termination.CandidatePromotion, *proof) {
					t.Fatal("terminal summary lost the exact promotion receipt")
				}
				if got := d.f.ReadOutcome(d.run).Outcome; got.Unread != "" || got.Version != vcs.Revision(proof.Final) || len(got.Committed) == 0 {
					t.Fatalf("completed run does not tell its native delivery: %+v", got)
				}
				for _, path := range []string{"app.go", "app_test.go"} {
					validated, err := d.f.vcs.Entry(candidate, path)
					if err != nil || validated == "" {
						t.Fatalf("validated native content is missing: %s %v", path, err)
					}
					final, err := d.f.vcs.Entry(proof.Final, path)
					if err != nil || final != validated {
						t.Fatalf("final native bytes/metadata differ: %s %v", path, err)
					}
				}
				if data, err := os.ReadFile(record); err != nil || string(data) != "owner decisions\n" {
					t.Fatalf("owner record lost: %q %v", data, err)
				}
				if entry, err := d.f.vcs.Entry(proof.Final, "owner-notes.md"); err != nil || entry != "" {
					t.Fatalf("owner record absorbed: %q %v", entry, err)
				}
				pending, err := d.f.vcs.ChangedPaths()
				if err != nil || !slices.Contains(pending, "owner-notes.md") {
					t.Fatalf("owner record registration lost: %v %v", pending, err)
				}
				observed, err := vcs.NewNative(d.f.root, name, runner).TreeDigest(candidate)
				if err != nil || observed != digest {
					t.Fatalf("cleaned native candidate not reproducible: %v", err)
				}
			})
		}
	}
}

// Blackbox cases stay with the program and whitebox tests belong to the project
// on every version control system: only the latter form another candidate, and
// the delivery holds no program file.
func TestNativeCaseRevisionsFollowTheProjectContent(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, name := range []string{"svn", "p4"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d, _ := startNativeProviderDriver(t, name)
			passPreDevelopmentReviews(t, d, commandPlan())
			recordNativeRoute(d, routeDecisionForGates([]string{"blackbox", "whitebox", "quality"}))
			d.drive()
			nativeWhiteboxReady(t, d)
			before := driverState(t, d)
			prior := before.Validation.Waves[len(before.Validation.Waves)-1]
			d.chooseValidation(workflow.ValidationRequest{Kind: "THAW", Mode: qa.ReviewBlackbox, Category: "CASE_EXECUTABILITY", AffectedCases: []string{"invalid"}}, "")
			design, input := qaModeAction(d, "engine.qa.design.v6", qa.ReviewBlackbox)
			manifest := input.Manifest
			for i := range manifest.Cases {
				if manifest.Cases[i].CaseID == "invalid" {
					manifest.Cases[i].Oracle = "the reviewed test reports that the empty input is rejected"
				}
			}
			d.business(design, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Manifest: &manifest})
			review, reviewed := qaModeAction(d, "engine.qa.review.rationale.v2", qa.ReviewBlackbox)
			approved := approvedReview(manifest)
			d.business(review, workflow.ValidationResult{Binding: reviewed.Binding, Status: "PASS", Review: &approved})
			_, execution := awaitQAInput(t, d, func(in workflow.ValidationInput) bool { return len(in.ExecutionFacts) != 0 })
			state := driverState(t, d)
			wave := state.Validation.Waves[len(state.Validation.Waves)-1]
			if wave.ID == prior.ID || wave.Candidate != prior.Candidate {
				t.Fatal("revised blackbox cases must be checked in a new wave of the same candidate", wave.Candidate, prior.Candidate)
			}
			if !slices.Equal(execution.RequiredCases, []string{"invalid"}) || len(d.run.ValidationInputs) != 1 {
				t.Fatal("only the revised case is owed", execution.RequiredCases, len(d.run.ValidationInputs))
			}
			reviseWhiteboxTests(t, d)
			passNativeWork(t, d, definition.HandlerQAExecution, definition.HandlerGate)
			assertDeliveryHoldsOnlyProjectFiles(t, d)
		})
	}
}

func TestSVNCandidateDirectoryPermissions(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, scenario := range []string{"new-parents", "existing-parent", "explicit-empty", "explicit-property", "undeclared-sibling", "extra-empty", "new-parent-property", "existing-parent-property", "test-package"} {
		t.Run(scenario, func(t *testing.T) {
			root, base, runner := nativeProviderFixture(t, "svn")
			native := vcs.NewNative(root, "svn", runner)
			write := func(path, body string) {
				t.Helper()
				target := filepath.Join(root, filepath.FromSlash(path))
				if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(target, []byte(body), 0644); err != nil {
					t.Fatal(err)
				}
			}
			paths := []string{"nested/input.txt"}
			stage := "DEVELOPMENT"
			switch scenario {
			case "existing-parent", "existing-parent-property":
				paths = []string{".gates/input.txt"}
			case "explicit-empty":
				paths = []string{"empty"}
			case "explicit-property":
				paths = []string{".gates"}
			case "test-package":
				paths, stage = []string{"nested/input_test.go"}, "QA_ARTIFACT"
			}
			if scenario == "explicit-empty" {
				if err := os.Mkdir(filepath.Join(root, "empty"), 0755); err != nil {
					t.Fatal(err)
				}
			} else if scenario == "explicit-property" {
				if _, err := runner.Run(root, "svn", "propset", "custom:directory", " exact \n", ".gates"); err != nil {
					t.Fatal(err)
				}
			} else if scenario == "test-package" {
				write(paths[0], "package nested\nimport \"testing\"\nfunc TestInput(t *testing.T) {}\n")
			} else {
				write(paths[0], " exact input \n\n")
			}
			switch scenario {
			case "undeclared-sibling":
				write("nested/other.txt", "undeclared")
			case "extra-empty":
				if err := os.Mkdir(filepath.Join(root, "extra"), 0755); err != nil {
					t.Fatal(err)
				}
			case "new-parent-property":
				if err := native.Track(paths); err != nil {
					t.Fatal(err)
				}
				if _, err := runner.Run(root, "svn", "propset", "custom:directory", "unauthorized", "nested"); err != nil {
					t.Fatal(err)
				}
			case "existing-parent-property":
				if _, err := runner.Run(root, "svn", "propset", "custom:directory", "unauthorized", ".gates"); err != nil {
					t.Fatal(err)
				}
			}
			r := workflow.NativeResource{ID: "candidate", Owner: "directory", Role: "development", Path: root, Source: base, Identity: base, Status: "READY"}
			s := &workflow.State{RunID: "directory", VCSName: "svn", NativeResources: map[string]workflow.NativeResource{r.ID: r}}
			params, err := evidenceFields(workflow.CandidateParameters{Stage: stage, WorkspaceID: r.ID, Base: base, Paths: paths})
			if err != nil {
				t.Fatal(err)
			}
			intent := workflow.HostActionIntent{ActionID: "freeze", PayloadDigest: "sha256:directories", Adapter: &workflow.AdapterHostAction{Operation: "op.candidate", Params: params}}
			f := &Application{root: root, vcs: native, admission: *testAdmission(t, root, "directory", "sha256:package", fixtureProvider)}
			result, complete, err := f.candidateEvidence(s, intent, true, new(bool))
			rejected := scenario == "undeclared-sibling" || scenario == "extra-empty" || scenario == "new-parent-property" || scenario == "existing-parent-property"
			if rejected {
				if err == nil || complete || result.Candidate != nil {
					t.Fatalf("undeclared native value accepted: %+v %t %v", result, complete, err)
				}
				head, resolveErr := native.Resolve()
				if resolveErr != nil || head != base {
					t.Fatalf("rejection committed values: %s %v", head, resolveErr)
				}
				return
			}
			if err != nil || !complete || result.Candidate == nil {
				t.Fatalf("declared native values rejected: %+v %t %v", result, complete, err)
			}
			want, err := native.Changes(base, result.Candidate.Identity)
			if err != nil || !reflect.DeepEqual(want, result.Candidate.Changes) {
				t.Fatalf("directory evidence omitted native values: %+v %v", result.Candidate, err)
			}
			if scenario == "test-package" && (result.Candidate.TestOnly || result.Candidate.ProductionViewEqual || result.Candidate.GateView != nil) {
				t.Fatal("unreviewed test directory asserted ownership approval")
			}
			recovered, observed, err := f.candidateEvidence(s, intent, false, new(bool))
			if err != nil || !observed || !reflect.DeepEqual(recovered, result) {
				t.Fatalf("observation changed native proof: %+v %v", recovered, err)
			}
		})
	}
}

// The public workflow must validate and deliver the same complete deletion snapshot.
func TestP4PublicDeletionPreservesCandidateAndDelivery(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, lost := range []bool{false, true} {
		t.Run(fmt.Sprintf("lost=%t", lost), func(t *testing.T) {
			t.Parallel()
			root, _, runner := nativeProviderFixture(t, "p4")
			ensureEditableConfiguration(t, root)
			path := filepath.Join(root, "unused.txt")
			if err := os.WriteFile(path, []byte("retired command notes\n"), 0644); err != nil {
				t.Fatal(err)
			}
			native := vcs.NewNative(root, "p4", runner)
			if err := native.Track([]string{"unused.txt"}); err != nil {
				t.Fatal(err)
			}
			if err := native.Commit("tracked command notes", "HEAD"); err != nil {
				t.Fatal(err)
			}
			base, err := native.Resolve()
			if err != nil {
				t.Fatal(err)
			}
			revision := fmt.Sprintf("%x", sha256.Sum256([]byte(validationDocument)))
			receipt := testReceipt()
			receipt.RequirementSource, receipt.Artifacts[0].Path = ".gates/requirements.md", ".gates/requirements.md"
			receipt.RequirementRevision, receipt.Artifacts[0].Revision = revision, revision
			if err := CompleteIntakeClarification(&receipt); err != nil {
				t.Fatal(err)
			}
			f, run, err := startWithSelectedIntake(t, StartOptions{Root: testkit.WithVCSRunner(root, runner), Capacity: 16, Admission: testAdmission(t, root, "candidate", "sha256:package", fixtureProvider), Request: StartRequest{VCS: "p4", RunID: "validation", Provider: fixtureProvider, BaseSnapshot: base, IntakeConfirmationReceipt: receipt}})
			if err != nil {
				t.Fatal(err)
			}
			d := &validationDriver{t: t, f: f, run: run, revision: revision, git: f.vcs}
			d.drive()
			plan := commandPlan()
			plan.Batches[0].Artifacts = []string{"unused.txt"}
			plan.Batches[0].Deliverable = "Remove retired command notes"
			passPreDevelopmentReviews(t, d, plan)

			d.confirmRoute(routeDecisionForGates([]string{"quality"}))
			d.drive()
			action, input := d.action("engine.development.batch.v6")
			if err := os.Remove(filepath.Join(input.Workspace.Path, "unused.txt")); err != nil {
				t.Fatal(err)
			}
			if _, err := (vcs.ExecRunner{}).Run(input.Workspace.Path, "go", "test", "-timeout=0", "-buildvcs=false", "./..."); err != nil {
				t.Fatal(err)
			}
			d.recordBusinessResult(action, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: batchEvidence(input)})
			if lost {
				runner.interruptOperation = "candidate"
				_, err := d.f.Drive()
				if !runner.lost {
					t.Fatal("completed deletion commit response was not lost", err)
				}
				if err != nil {
					nativeIncompleteState(t, d, "op.candidate", runner.interruptedMessage)
					reopenNativeProviderDriver(t, d, "p4", runner)
				}
				runner.interruptOperation = ""
			}
			d.drive()
			if d.run.Validation.Candidate == nil {
				t.Fatal("no immutable deletion candidate")
			}
			if lost {
				state := driverState(t, d)
				fields := strings.Fields(runner.interruptedMessage)
				intent, issued := state.HostIntent(fields[len(fields)-2])
				if !issued || !vcs.NamesOperation(runner.interruptedMessage, nativeOperation("candidate", state, intent)) {
					t.Fatal("recovered deletion did not retain the interrupted intent")
				}
				params, evidence, err := workflow.ReadCandidateReceipt(intent, state.HostActionReceipts[intent.ActionID])
				if err != nil || params.Stage != "CHECK_SOURCE" || evidence.Identity != driverState(t, d).DevelopmentSnapshot() ||
					!slices.ContainsFunc(evidence.Changes, func(change vcs.Change) bool { return change.Path == "unused.txt" && change.Kind == "D" }) {
					t.Fatalf("original deletion did not settle the accepted check source: stage=%s changes=%+v error=%v", params.Stage, evidence.Changes, err)
				}
				count, err := d.f.vcs.CommitCount(params.Base, evidence.Identity)
				if err != nil || count != 1 {
					t.Fatalf("deletion freeze produced %d native commits: %v", count, err)
				}
			}
			candidate, digest := d.run.Validation.Candidate.Identity, d.run.Validation.Candidate.Digest
			for _, identity := range []string{driverState(t, d).DevelopmentSnapshot(), candidate} {
				entry, err := d.f.vcs.Entry(identity, "unused.txt")
				if err != nil || entry != "" {
					t.Fatalf("frozen snapshot retained deleted content: %q %v", entry, err)
				}
			}
			gate, gateInput := d.action("engine.gate.v3")
			if _, err := (vcs.ExecRunner{}).Run(gateInput.Workspace.Path, "go", "test", "-timeout=0", "-buildvcs=false", "./..."); err != nil {
				t.Fatal(err)
			}
			d.recordBusinessResult(gate, workflow.ValidationResult{Binding: gateInput.Binding, Status: "PASS"})
			for i := 0; i < 2; i++ {
				if _, err := d.f.PrepareCandidate("verified command notes removal"); err != nil {
					t.Fatal(err)
				}
			}
			state := driverState(t, d)
			proof := state.CandidatePromotion
			if proof == nil || proof.Source != candidate || proof.SourceDigest != digest || proof.FinalDigest != digest {
				t.Fatalf("deletion promotion lost its exact candidate and operation: %+v", proof)
			}
			retained := state.ReconciledEffects[proof.OperationID].Intent
			if retained == nil || retained.ActionID != proof.OperationID {
				t.Fatal("deletion promotion lost its settled original intent")
			}
			var params workflow.CandidateParameters
			if err := decodeNativeParams(*retained, &params); err != nil || params.Promotion == nil {
				t.Fatalf("deletion promotion lost its signed inputs: %v", err)
			}
			count, err := d.f.vcs.CommitCount(proof.TargetStart.Head, proof.Final)
			if err != nil || count != 0 || len(runner.deliverySubmissions) != 0 {
				t.Fatalf("deletion promotion resubmitted: count=%d submissions=%q %v", count, runner.deliverySubmissions, err)
			}
			d.drive()
			if d.run.Status != "COMPLETE" || d.run.Termination == nil || !reflect.DeepEqual(d.run.Termination.CandidatePromotion, proof) {
				t.Fatal("public completion lost the deletion promotion receipt")
			}
			if _, err := os.ReadFile(path); !os.IsNotExist(err) {
				t.Fatalf("delivered deleted file remains: %v", err)
			}
			for _, file := range []string{"app.go", "go.mod", ".gates/requirements.md"} {
				validated, err := d.f.vcs.Entry(candidate, file)
				if err != nil || validated == "" {
					t.Fatalf("candidate content is missing: %s %v", file, err)
				}
				final, err := d.f.vcs.Entry(proof.Final, file)
				if err != nil || final != validated {
					t.Fatalf("delivered native bytes or metadata differ: %s %v", file, err)
				}
			}
			finalDigest, err := d.f.vcs.TreeDigest(proof.Final)
			if err != nil || finalDigest != digest {
				t.Fatalf("final deletion content differs from candidate: %s %v", finalDigest, err)
			}
		})
	}
}

// Native child admission and delivery preserve each registered scope, original
// workspace proof and complete slice content through the common final candidate.
func TestNativeProviderSplitDeliveryPreservesWorkspaceProofs(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, lost := range []bool{false, true} {
		t.Run(fmt.Sprintf("svn/lost=%t", lost), func(t *testing.T) {
			t.Parallel()
			nativeSplitDelivery(t, "svn", lost)
		})
	}
}

// A repeated slice merges onto the revision that the main line, or its repair,
// already reached.
func TestSVNRepeatedSliceMergesOntoMainline(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, repaired := range []bool{false, true} {
		t.Run(fmt.Sprintf("repaired=%t", repaired), func(t *testing.T) {
			t.Parallel()
			master, _ := startNativeProviderDriver(t, "svn")
			home, err := os.UserHomeDir()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := settings.EditConfiguration(master.f.root, home, "project", driverState(t, master).ConfigurationName(), nil, func(value *settings.Configuration) error {
				value.FlowSelection = &workflow.FlowSelection{Disabled: []string{"qa"}}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			saveVerificationRoute(t, master, "quality")
			plan := slicePlan("core", "tooling")
			passPreDevelopmentReviews(t, master, plan)
			master.adoptPlan()
			master.drive()
			r := &answeredRun{validationDriver: master, plan: plan, version: "first", clause: "command", repairs: "ordering.go", hold: definition.HandlerGate}
			r.deliver()
			want := map[string]string{"core.go": repairedFile, "tooling.go": developedFile("first", "tooling")}
			if repaired {
				r.finding, r.hold = settings.MergeGateID, definition.HandlerRepair
				r.settle()
				r.hold = definition.HandlerGate
				r.settle()
				want["ordering.go"] = repairedFile
			}
			r.reset("core", "quality")
			r.assertDelivered(3, want)
		})
	}
}

// The p4 client reads its private server from the process environment, the
// same way a user's configured Perforce environment reaches every child run.
func TestNativeP4SplitDeliveryPreservesWorkspaceProofs(t *testing.T) {
	requireEndToEnd(t)
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, lost := range []bool{false, true} {
		t.Run(fmt.Sprintf("lost=%t", lost), func(t *testing.T) {
			nativeSplitDelivery(t, "p4", lost)
		})
	}
}

func nativeSplitDelivery(t *testing.T, name string, lost bool) {
	t.Helper()
	master, runner := startNativeProviderDriver(t, name)
	if name == "p4" {
		t.Setenv("P4PORT", runner.port)
		t.Setenv("P4USER", runner.user)
		t.Setenv("P4TICKETS", runner.tickets)
	}
	development := splitCommandPlan("core", "tooling")
	for i := range development.Batches {
		batch := &development.Batches[i]
		if batch.Owner != "master-merge" {
			batch.Artifacts = []string{batch.Owner + ".go"}
		}
	}
	passPreDevelopmentReviews(t, master, development)
	route := routeDecisionForGates([]string{"blackbox", "quality", "security"})
	master.configureRoute(&route)

	topology := &developmentplan.TopologyDecision{Decision: "split", Slices: []string{"core", "tooling"}, ACOwners: []developmentplan.ACOwner{{AC: "AC-001", Owner: "master-merge"}}, SplitCount: 2, Parallel: "independent command modules"}
	adoptPlanBeforeChildren(t, master)
	prepared := prepareChildFrontier(t, master)
	if lost {
		runner.interruptOperation = "workspace"
		if _, err := master.f.Drive(); err == nil || !runner.lost {
			t.Fatal("completed workspace response was not lost", err)
		}
		nativeIncompleteState(t, master, "op.workspace")
		reopenNativeProviderDriver(t, master, name, runner)
		runner.interruptOperation = ""
	}
	master.drive()
	parent := driverState(t, master)
	if !reflect.DeepEqual(parent.ChildCreation, prepared.ChildCreation) || len(parent.SliceChildren) != len(topology.Slices) {
		t.Fatal("join changed the original creation or released partial membership")
	}
	for _, plan := range parent.ChildCreation.Children {
		proof, found := parent.ChildWorkspaceProof(plan)
		resource := parent.NativeResources[plan.ResourceID]
		child, err := testDependencies().Open(master.f.root, plan.RunID)
		if err != nil {
			t.Fatal(err)
		}
		state, err := child.engine.Load()
		if err != nil {
			t.Fatal(err)
		}
		exists, err := master.f.vcs.WorkspaceExists(resource.Path, resource.Handle)
		if err != nil || !exists || !found || proof.Resource != resource || proof.Digest != parent.ChildCreation.Digest || proof.SourceDigest != parent.ChildCreation.Digest || state.State.InitialSnapshot != proof.Resource.Identity || state.State.NativeRoot != resource.Path || state.State.NativeHandle != resource.Handle || state.State.NativeVCS() != name || state.State.Phase != workflow.PhaseDevelopmentParallel || state.State.SliceChild.MasterRunID != parent.RunID || state.State.SliceChild.SliceID != plan.SliceID || state.State.RequirementRevision() != master.revision {
			t.Fatal("child did not consume its exact original native proof/scope", err)
		}
		inherited, err := parent.SliceDevelopmentPlan(plan.SliceID)
		if err != nil || !state.State.RouteConfirmed || state.State.RouteConfirmationDue(child.definition) || state.State.SliceChild.PlanID != parent.ChildCreation.PlanID || state.State.SliceChild.PlanID == "" || !reflect.DeepEqual(state.State.InheritedDevelopmentPlan(), inherited) {
			t.Fatal("child lost its exact parent-confirmed development plan", err)
		}
		body, err := os.ReadFile(filepath.Join(resource.Path, ".gates", "requirements.md"))
		if err != nil || string(body) != validationDocument {
			t.Fatal("child lost complete requirement bytes", err)
		}
		digest, err := child.vcs.TreeDigest(state.State.InitialSnapshot)
		if err != nil || digest != proof.Digest {
			t.Fatal("child initial native values differ from its proof", err)
		}
		if _, err := child.Drive(); err != nil {
			t.Fatal(err)
		}
	}
	before := installationFiles(t, master.f.root)
	reopenNativeProviderDriver(t, master, name, runner)
	master.drive()
	if !reflect.DeepEqual(before, installationFiles(t, master.f.root)) {
		t.Fatal("released join replay changed retained material")
	}
	design, input := master.action("engine.qa.design.v6")
	manifest := simpleManifest(input)
	for i := range manifest.Cases {
		argument := "valid"
		if manifest.Cases[i].CaseID == "invalid" {
			argument = ""
		}
		manifest.Cases[i].PublicEntry = "public Valid input function"
		manifest.Cases[i].Steps = "invoke the public input function through its isolated caller"
		manifest.Cases[i].Operations = []qa.Operation{{Kind: qa.OperationArgv, Argv: nativeInputCommand(argument)}}
	}
	master.business(design, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Manifest: &manifest})
	master.drive()
	id, input := master.action("engine.qa.review.rationale.v2")
	review := approvedReview(manifest)
	master.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Review: &review})
	master.drive()
	receipts := make(map[string]workflow.SliceReceipt)
	entries := make(map[string]string)
	for _, plan := range parent.ChildCreation.Children {
		f, err := testDependencies().Open(master.f.root, plan.RunID)
		if err != nil {
			t.Fatal(err)
		}
		run, err := f.Show()
		if err != nil {
			t.Fatal(err)
		}
		child := &validationDriver{t: t, f: f, run: run, revision: master.revision, git: f.vcs}
		reopenNativeProviderDriver(t, child, name, runner)
		path := plan.SliceID + ".go"
		child.drive()
		id, input := planBatchAction(child, driverState(t, child).InheritedDevelopmentPlan().Batches[0].ID)
		body := "package command\n// " + plan.SliceID + " behavior\n"
		if err := os.WriteFile(filepath.Join(input.Workspace.Path, path), []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
		if _, err := (vcs.ExecRunner{}).Run(input.Workspace.Path, "go", "test", "-timeout=0", "-buildvcs=false", "./..."); err != nil {
			t.Fatal(err)
		}
		child.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: batchEvidence(input)})
		child.drive()
		completeSliceGates(t, child)
		promoted := driverState(t, child)
		promotion := promoted.CandidatePromotion
		if promotion == nil || promoted.Validation.Candidate == nil || promotion.Provider != name || promotion.Source != promoted.Validation.Candidate.Identity || promotion.SourceDigest != promoted.Validation.Candidate.Digest || promotion.Final != promoted.PromotedSnapshot || promotion.FinalDigest != promoted.PromotedDigest {
			t.Fatal("automatic slice delivery lost its original native promotion proof")
		}
		child.drive()
		if child.run.Status != "SLICE_READY" {
			t.Fatal("child delivery did not freeze its checkpoint")
		}
		receipt := readSliceReceipt(t, child)
		if receipt.Receipt.ChildRunID != plan.RunID || receipt.Receipt.MasterRunID != parent.RunID || receipt.Receipt.SliceID != plan.SliceID || receipt.Receipt.RequirementRevision != master.revision || receipt.Receipt.CanonicalDigest() != receipt.Digest || driverState(t, master).SliceReceipts[plan.RunID].Digest != receipt.Digest || receipt.Receipt.Snapshot != promotion.Final || receipt.Receipt.Tree != promotion.FinalDigest {
			t.Fatal("checkpoint/handoff lost original identity or material")
		}
		digest, err := child.f.vcs.TreeDigest(receipt.Receipt.Snapshot)
		if err != nil || digest != receipt.Receipt.Tree {
			t.Fatal("checkpoint did not retain its complete native values", err)
		}
		entries[path], err = child.f.vcs.Entry(receipt.Receipt.Snapshot, path)
		if err != nil || entries[path] == "" {
			t.Fatal("checkpoint lacks slice bytes/metadata", err)
		}
		bytes, err := os.ReadFile(filepath.Join(child.f.vcs.Root(), path))
		if err != nil || string(bytes) != body {
			t.Fatal("promoted slice bytes differ from development", err)
		}
		receipts[plan.RunID] = receipt
	}
	master.drive()
	state := driverState(t, master)
	if state.Validation.Candidate == nil || len(state.Validation.Waves) != 1 || len(state.Validation.Waves[0].Targets) != 7 {
		t.Fatal("common final candidate did not include merge QA/gate, the complete checks and all selected slice gates")
	}
	candidate := state.Validation.Candidate
	for _, input := range master.run.ValidationInputs {
		if input.Binding.Candidate != candidate.Identity {
			t.Fatal("final validation mixed native candidates")
		}
		if _, err := (vcs.ExecRunner{}).Run(input.Workspace.Path, "go", "test", "-timeout=0", "-buildvcs=false", "./..."); err != nil {
			t.Fatal(err)
		}
	}
	for path, want := range entries {
		got, err := master.f.vcs.Entry(candidate.Identity, path)
		if err != nil || got != want {
			t.Fatal("fixed merge changed slice bytes or metadata", path, err)
		}
	}
	passMainlineTargets(t, master)
	master.drive()
	if master.run.Status != "COMPLETE" || master.run.Termination.PromotedDigest != candidate.Digest {
		t.Fatal("native split promotion/cleanup did not complete")
	}
	for childID, receipt := range receipts {
		if !reflect.DeepEqual(master.run.Termination.SliceReceipts[childID], receipt) {
			t.Fatal("terminal authority changed the complete slice receipt")
		}
		for _, name := range []string{"state.json", "slice-receipt.json"} {
			if _, err := os.Stat(filepath.Join(master.f.root, EngineNamespace, childID, name)); !os.IsNotExist(err) {
				t.Fatal("child active evidence survived terminal cleanup", err)
			}
		}
	}
	for _, resource := range master.run.Termination.NativeResources {
		if resource.Status != "CLEANED" {
			t.Fatal("native resource did not clean up")
		}
		if exists, err := master.f.vcs.WorkspaceExists(resource.Path, resource.Handle); err != nil || exists {
			t.Fatal("native workspace survived cleanup", err)
		}
	}
	for path, want := range entries {
		got, err := master.f.vcs.Entry(master.run.Termination.PromotedSnapshot, path)
		if err != nil || got != want {
			t.Fatal("final promotion changed complete slice content", err)
		}
	}
}

// An exact committed operation explains only WC revision skew. Foreign file,
// property and untracked content cannot be normalized by its continuation.
func TestSVNPromotionRejectsForeignWorkingChanges(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	root, base, runner := nativeProviderFixture(t, "svn")
	native := vcs.NewNative(root, "svn", runner)
	if _, err := runner.Run(root, "svn", "propset", "custom:delivery", "changed", root); err != nil {
		t.Fatal(err)
	}
	message := "修改目录属性\n\n" + deliveryMark + "owned"
	runner.interruptDelivery = true
	if err := native.Commit(message, "HEAD"); err == nil || !runner.lost {
		t.Fatal("actual committed SVN response loss not reached")
	}
	runner.interruptDelivery = false
	observed, found, err := native.ObservedCommit(base, message)
	if err != nil || !found {
		t.Fatal("original operation not found")
	}
	head, err := native.Resolve()
	if err != nil || head != observed {
		t.Fatal("root revision does not identify the successful operation")
	}
	digest, err := native.TreeDigest(observed)
	if err != nil {
		t.Fatal(err)
	}
	params := workflow.CandidateParameters{Stage: "PROMOTION", Promotion: &workflow.PromotionParameters{Source: observed, SourceDigest: digest, TargetRoot: root, TargetBase: base, TargetStart: workflow.PromotionObservation{Head: base}, Message: message}}
	f := &Application{vcs: native}
	invoked := false
	result, complete, err := f.promoteCandidate(&workflow.State{}, workflow.HostActionIntent{}, params, false, &invoked)
	if err != nil || complete || !result.committed || invoked {
		t.Fatalf("mixed WC operation prematurely complete: %+v %t %v", result, complete, err)
	}
	for _, scenario := range []string{"file", "property", "untracked"} {
		t.Run(scenario, func(t *testing.T) {
			path := filepath.Join(root, "app.go")
			switch scenario {
			case "file":
				if err := os.WriteFile(path, []byte("package main // foreign edit\n"), 0600); err != nil {
					t.Fatal(err)
				}
			case "property":
				if _, err := runner.Run(root, "svn", "propset", "custom:foreign", "unrelated", path); err != nil {
					t.Fatal(err)
				}
			case "untracked":
				if err := os.WriteFile(filepath.Join(root, "foreign.txt"), []byte("foreign"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			before := runner.synchronizations
			_, complete, err := f.promoteCandidate(&workflow.State{}, workflow.HostActionIntent{}, params, true, &invoked)
			if err == nil || complete || invoked || runner.synchronizations != before {
				t.Fatalf("foreign %s accepted/synchronized: %t %v", scenario, complete, err)
			}
			if _, err := runner.Run(root, "svn", "revert", "-R", root); err != nil {
				t.Fatal(err)
			}
			if scenario == "untracked" {
				if err := os.Remove(filepath.Join(root, "foreign.txt")); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
	if err := native.VerifyReady(); err == nil {
		t.Fatal("ordinary mixed revision was accepted without its signed continuation")
	}
}

func TestSVNCompletedPromotionAcceptsNextWorkingInput(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	root, base, runner := nativeProviderFixture(t, "svn")
	native := vcs.NewNative(root, "svn", runner)
	baseRevision, err := runner.Run(root, "svn", "info", "--show-item", "revision", root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runner.Run(root, "svn", "propset", "custom:delivery", "changed", root); err != nil {
		t.Fatal(err)
	}
	message := "修改目录属性\n\n" + deliveryMark + "completed"
	runner.interruptDelivery = true
	if err := native.Commit(message, "HEAD"); err == nil || !runner.lost {
		t.Fatal("actual committed SVN response loss not reached")
	}
	runner.interruptDelivery = false
	observed, found, err := native.ObservedCommit(base, message)
	if err != nil || !found {
		t.Fatal("original operation not found", err)
	}
	if err := native.Synchronize(observed); err != nil {
		t.Fatal(err)
	}
	digest, err := native.TreeDigest(observed)
	if err != nil {
		t.Fatal(err)
	}
	params := workflow.CandidateParameters{Stage: "PROMOTION", WorkspaceID: "candidate", Promotion: &workflow.PromotionParameters{SourceWorkspace: "source", Source: observed, SourceDigest: digest, TargetRoot: root, TargetBase: base, TargetStart: workflow.PromotionObservation{Head: base}, Message: message}}
	intent := workflow.HostActionIntent{ActionID: "delivery", PayloadDigest: "parameters"}
	f := &Application{vcs: native}
	path := filepath.Join(root, ".gates", "requirements.md")
	input := validationDocument + "\n\n"
	if err := os.WriteFile(path, []byte(input), 0644); err != nil {
		t.Fatal(err)
	}
	before := runner.synchronizations
	var observation runstate.Observation
	for _, mayWrite := range []bool{false, true} {
		invoked := false
		result, complete, err := f.promoteCandidate(&workflow.State{}, intent, params, mayWrite, &invoked)
		if err != nil || !complete || result.Candidate == nil || invoked {
			t.Fatalf("completed operation denied by next input: %+v %t %v", result, complete, err)
		}
		want := workflow.CandidatePromotionReceipt{OperationID: intent.ActionID, Provider: "svn", SourceWorkspace: "source", Source: observed, SourceDigest: digest, TargetRoot: root, TargetBase: base, TargetStart: params.Promotion.TargetStart, Final: observed, FinalDigest: digest}
		if !reflect.DeepEqual(result.Candidate.Promotion, &want) || result.Candidate.ParametersDigest != intent.PayloadDigest || result.Candidate.WorkspaceID != params.WorkspaceID || result.Candidate.Identity != observed || result.Candidate.Digest != digest {
			t.Fatal("receipt did not retain the original complete operation")
		}
		observation = result.observation
		actual, err := observation.Fingerprint()
		expected, digestErr := observation.Facts.Digest()
		if err != nil || digestErr != nil || actual != expected {
			t.Fatal("completed observation does not reread its sampled sources", err, digestErr)
		}
	}
	if runner.synchronizations != before || len(runner.deliverySubmissions) != 1 {
		t.Fatal("late receipt repeated a completed native effect")
	}
	body, err := os.ReadFile(path)
	if err != nil || string(body) != input {
		t.Fatal("late receipt changed the next working input", err)
	}
	if _, err := runner.Run(root, "svn", "update", "-r", baseRevision, filepath.Join(root, "app.go")); err != nil {
		t.Fatal(err)
	}
	head, err := native.Resolve()
	if err != nil || head != observed {
		t.Fatal("mixed node probe changed the observed root", err)
	}
	actual, err := observation.Fingerprint()
	expected, digestErr := observation.Facts.Digest()
	if err != nil || digestErr != nil || actual == expected {
		t.Fatal("completion observation failed to bind the actual node synchronization", err, digestErr)
	}
}

// Candidate freezing shares the same unfinished SVN commit boundary as delivery.
func TestSVNCandidateResponseLossKeepsOriginalOperation(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	root, base, runner := nativeProviderFixture(t, "svn")
	native := vcs.NewNative(root, "svn", runner)
	if _, err := runner.Run(root, "svn", "propset", "custom:candidate", "changed", root); err != nil {
		t.Fatal(err)
	}
	intent := workflow.HostActionIntent{ActionID: "candidate", PayloadDigest: "parameters"}
	message := "formal-gates candidate run candidate parameters"
	runner.interruptOperation = "candidate"
	if err := native.Commit(message, "HEAD"); err == nil || !runner.lost {
		t.Fatal("actual candidate commit response-loss window not reached")
	}
	runner.interruptOperation = ""
	observed, found, err := native.ObservedCommit(base, message)
	if err != nil || !found {
		t.Fatal("original native candidate commit not observed")
	}
	head, err := native.Resolve()
	if err != nil || head != observed {
		t.Fatal("candidate root did not move to observed operation")
	}
	params := workflow.CandidateParameters{Stage: "DEVELOPMENT", WorkspaceID: "workspace", Base: base, Paths: []string{"app.go"}}
	body, _ := json.Marshal(params)
	var fields map[string]any
	if err := json.Unmarshal(body, &fields); err != nil {
		t.Fatal(err)
	}
	intent.Adapter = &workflow.AdapterHostAction{Operation: "op.candidate", Params: fields}
	state := &workflow.State{RunID: "run", NativeResources: map[string]workflow.NativeResource{"workspace": {ID: "workspace", Path: root, Source: base, Identity: base, Status: "READY", Role: "candidate"}}}
	f := &Application{vcs: native}
	invoked := false
	result, complete, err := f.candidateEvidence(state, intent, false, &invoked)
	if err != nil || complete || !result.committed || invoked {
		t.Fatalf("partially synchronized candidate was prematurely accepted: %+v %t %v", result, complete, err)
	}
	if err := os.WriteFile(filepath.Join(root, "app.go"), []byte("package command // foreign edit\n"), 0600); err != nil {
		t.Fatal(err)
	}
	before := runner.synchronizations
	_, complete, err = f.candidateEvidence(state, intent, true, &invoked)
	if err == nil || complete || invoked || runner.synchronizations != before {
		t.Fatalf("candidate continuation absorbed foreign content: %t %v", complete, err)
	}
}
