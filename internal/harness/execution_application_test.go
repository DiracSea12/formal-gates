package harness_test

import (
	"bytes"
	"context"
	"encoding/json"
	"formal-gates/internal/installation"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/atomicfile"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
	"formal-gates/internal/validate/nativefixture"
)

func TestApplicationNativePeerRegistersAndCompletesOriginalExecution(t *testing.T) {
	for name, controller := range map[string]string{"another platform's controller": host.Codex, "its own platform's controller": host.Devin} {
		t.Run(name, func(t *testing.T) { completeNativePeerExecution(t, controller) })
	}
}

func completeNativePeerExecution(t *testing.T, runProvider string) {
	f, dependencies, services, root, controller := newNativeExecutionApplication(t, host.Devin, "local-peer", runProvider)
	result, err := f.AdmitAndAdvance(context.Background(), controller)
	if err != nil || len(result.Blocked) != 0 || len(result.Operations) != 1 {
		t.Fatalf("issued execution=%+v %v", result, err)
	}
	op := result.Operations[0]
	if op.Provider != host.Devin || op.Parent != "" || op.Kind != workflow.ExecutionStart {
		t.Fatalf("original runner selection=%+v", op)
	}
	material, err := os.ReadFile(op.Material.Path)
	if err != nil {
		t.Fatal(err)
	}
	var native map[string]any
	readExecutionJSON(t, filepath.Join(op.Directory, "native-request.json"), &native)
	var supervised struct{ Argv []string }
	readExecutionJSON(t, filepath.Join(op.Directory, "request.json"), &supervised)
	originalSupervisorRequest, err := os.ReadFile(filepath.Join(op.Directory, "request.json"))
	if err != nil {
		t.Fatal(err)
	}
	var registry installation.RegistryDocument
	var metadata app.StartRequest
	readExecutionJSON(t, filepath.Join(root, app.EngineNamespace, native["engine"].(map[string]any)["runId"].(string), "request.json"), &metadata)
	readExecutionJSON(t, metadata.AdmissionRegistryPath, &registry)
	launcher := registry.Records[0].LauncherPath
	if !slices.Equal(supervised.Argv, []string{launcher, "harness", "native", op.Directory}) || native["package_root"] != registry.Records[0].Target {
		t.Fatal("issued program or package root differs from original installation", supervised, native["package_root"], registry.Records[0])
	}
	originalRequest := append([]byte(nil), op.Request...)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	first, err := harness.PerformExecution(ctx, op, services)
	if err != nil || first.Ref != op.Ref || first.RequestDigest != op.RequestDigest {
		t.Fatalf("actual start=%+v %v", first, err)
	}
	defer func() {
		if harness.NativeJobAlive(op.Directory) {
			_ = harness.StopNativeJob(op.Directory)
		}
	}()
	archiveExecutionEvidence(t, root, op.Directory)

	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	var ended workflow.ExecutionObservation
	for {
		current, err := f.ExecutionOperation(op.Ref)
		if err != nil {
			t.Fatal(err)
		}
		ended, err = harness.PerformExecution(ctx, current, services)
		if err == nil && ended.Kind == workflow.ExecutionEnded {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("native completion timeout: %+v %v", ended, err)
		case <-ticker.C:
		}
	}
	if ended.Cause != workflow.ExecutionCompleted || ended.SourceResult == "" {
		t.Fatalf("original terminal=%+v", ended)
	}
	for _, command := range []string{"supervise", "native"} {
		actual, err := os.ReadFile(filepath.Join(op.Directory, "fixture-"+command+"-launcher"))
		if err != nil || !vcs.SamePath(string(actual), launcher) {
			t.Fatalf("%s did not run the registered launcher: %q %v", command, actual, err)
		}
	}
	for {
		reopened, err := dependencies.Open(root, "native-execution")
		if err != nil {
			t.Fatal(err)
		}
		result, err = reopened.AdmitAndAdvance(ctx, app.Session{ObserveOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		attempt, active := result.Run.Attempts[op.Ref.Task]
		if !active {
			attempt = result.Run.EndedAttempts[op.Ref.Task]
		}
		admitted := false
		for _, execution := range attempt.Executions {
			admitted = admitted || execution.ID == op.Ref.ExecutionID && execution.Observed != nil && execution.Observed.Kind == workflow.ExecutionEnded
		}
		if admitted {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("original callback did not admit terminal: %+v", result)
		case <-ticker.C:
		}
	}
	if result.Run.Next.Operator == nil && len(result.Run.PendingAsks) == 0 && len(result.Operations) == 0 {
		t.Fatalf("completion lost its next duty: %+v", result.Run.Next)
	}
	var originalSource map[string]any
	readExecutionJSON(t, ended.SourceResult, &originalSource)
	evidence, err := harness.NativeWorkerResultEvidence("devin", op.Directory, originalSource, services)
	if err != nil || !strings.Contains(string(evidence.Answer), "Original input ") || evidence.Identity == "" {
		t.Fatalf("original semantic result=%s %v", evidence.Answer, err)
	}
	if after, err := os.ReadFile(op.Material.Path); err != nil || !bytes.Equal(material, after) {
		t.Fatal("execution mutated immutable material", err)
	}
	if after, err := os.ReadFile(filepath.Join(op.Directory, "native-request.json")); err != nil || !bytes.Equal(originalRequest, after) {
		t.Fatal("execution mutated its signed native request", err)
	}
	repeated, err := harness.PerformExecution(ctx, op, services)
	if err != nil || repeated.Kind != workflow.ExecutionEnded || repeated.EventID != ended.EventID {
		t.Fatalf("repeated start changed original execution: %+v %v", repeated, err)
	}
	if after, err := os.ReadFile(filepath.Join(op.Directory, "request.json")); err != nil || !bytes.Equal(originalSupervisorRequest, after) {
		t.Fatal("execution mutated its original supervisor request", err)
	}
	if after, err := os.ReadFile(filepath.Join(op.Directory, "native-request.json")); err != nil || !bytes.Equal(originalRequest, after) {
		t.Fatal("repeated execution mutated its signed native request", err)
	}
	t.Logf("original execution=%s provider=%s native=%s cause=%s result=%s next=%+v", op.Ref.ExecutionID, op.Provider, evidence.Identity, ended.Cause, evidence.Answer, result.Run.Next.Operator)
}

// newNativeExecutionApplication starts a run that runProvider's original
// conversation controls and whose product review runs on provider. The
// returned session is that conversation: its identity owns the run and its
// current permission record lies in the host configuration the run freezes.
func newNativeExecutionApplication(t *testing.T, provider, model, runProvider string) (*app.Application, app.Dependencies, harness.ExecutionServices, string, app.Session) {
	t.Helper()
	root, home := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("APPDATA", home)
	t.Setenv("DEVIN_API_KEY", "")
	source, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	peer := filepath.Join(t.TempDir(), "native-peer.exe")
	testkit.BuildBinary(t, source, "./internal/harness/testdata/native_platform_peer.go", peer)
	testkit.ConfigureNativePaths(t, root, host.Codex, host.Devin)
	configPath := filepath.Join(root, ".gates", "config.json")
	config := map[string]any{}
	readExecutionJSON(t, configPath, &config)
	config["devinExecutable"] = peer
	writeExecutionJSON(t, configPath, config)
	controllerHome := home
	if configured, ok := config[runProvider+"Home"].(string); ok {
		controllerHome = configured
	}
	controller, err := nativefixture.Controller(runProvider, root, nativefixture.Options{Home: controllerHome})
	if err != nil {
		t.Fatal(err)
	}
	document := "# Delivery\n\n## 需求点\n\n### REQ-001：命令\n\n#### 要求\n命令验证输入。\n\n#### 验收条件\n- AC-001：正常输入成功，错误输入拒绝。\n\n#### 来源\n用户要求。\n"
	if err := os.WriteFile(filepath.Join(root, "requirements.md"), []byte(document), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := settings.SaveConfiguration(root, home, "project", "native-execution", "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := settings.EditConfiguration(root, home, "project", "native-execution", nil, func(c *settings.Configuration) error {
		c.Execution = map[string]settings.ExecutionChoice{"product-review": {Provider: provider, Model: model}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := settings.UseConfiguration(root, home, "project", "native-execution", nil); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) string {
		t.Helper()
		body, err := (vcs.ExecRunner{}).RunRaw(root, "git", nil, args...)
		if err != nil {
			t.Fatalf("git %v: %s %v", args, body, err)
		}
		return strings.TrimSpace(string(body))
	}
	git("init", "-q")
	git("add", ".")
	git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "Original requirement")
	registry, target, generation, lease, token := testkit.Installation(t, root, "execution-peer", "sha256:execution-package", runProvider)
	for _, name := range []string{"prompts", "gates"} {
		if err := filepath.WalkDir(filepath.Join(source, name), func(path string, entry os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			relative, err := filepath.Rel(source, path)
			if err != nil {
				return err
			}
			destination := filepath.Join(target, relative)
			if entry.IsDir() {
				return os.MkdirAll(destination, 0700)
			}
			body, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			return os.WriteFile(destination, body, 0600)
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(target, "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	testkit.BuildBinary(t, source, "./internal/app/testdata/native_runtime.go", filepath.Join(target, "bin", "formal-gates.exe"))
	manifest, err := os.ReadFile(filepath.Join(source, "formal-gates.manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "formal-gates.manifest.json"), manifest, 0600); err != nil {
		t.Fatal(err)
	}
	installed, err := installation.PackageReceipt(target)
	if err != nil {
		t.Fatal(err)
	}
	var registered installation.RegistryDocument
	readExecutionJSON(t, registry, &registered)
	registered.Records[0].InstalledDigest = installed.Digest
	launcher, err := os.ReadFile(filepath.Join(target, "bin", "formal-gates.exe"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(registered.Records[0].LauncherPath, launcher, 0700); err != nil {
		t.Fatal(err)
	}
	writeExecutionJSON(t, registry, registered)
	writeExecutionJSON(t, registry+".bootstrap.json", installation.BootstrapReceipt{Accepted: true, PackageDigest: registered.Records[0].PackageDigest, Records: registered.Records})
	originalProgram := os.Args[0]
	os.Args[0] = registered.Records[0].LauncherPath
	t.Cleanup(func() { os.Args[0] = originalProgram })
	admission := &app.Admission{LauncherPath: registered.Records[0].LauncherPath, RegistryPath: registry, Target: target, Root: root, Provider: runProvider, PackageDigest: "sha256:execution-package", InstalledTargetIdentity: "execution-peer", Generation: generation, Lease: lease, Token: token}
	var services harness.ExecutionServices
	dependencies := app.Dependencies{
		ResolveInstallation:    testkit.FixtureInstallation[app.Admission],
		NativeExecutionBinding: harness.NativeBinding, NativeConfigRoot: harness.NativeConfigRoot, NativeJobAlive: harness.NativeJobAlive,
		NativeStartVerifier: harness.VerifyNativeStart,
		WorkerTools:         harness.WorkerToolDeclarations,
		WorkerResultEvidence: func(provider, directory string, value map[string]any) (worker.ResultSource, error) {
			return harness.NativeWorkerResultEvidence(provider, directory, value, services)
		},
	}
	services = harness.ExecutionServices{Observed: dependencies.ExecutionObserved, Reference: dependencies.ExecutionReference, Context: dependencies.ExecutionContext,
		WorkspacePaths: dependencies.WorkerWorkspacePaths, AdmitWorkspace: dependencies.AdmitWorkspaceExecution, EvidenceWindow: dependencies.WorkerEvidenceWindow}
	preview, err := app.PrepareIntake(root, "requirements.md", "", nil, true)
	if err == nil {
		err = app.CompleteIntakeClarification(&preview.IntakeCandidate)
	}
	if err == nil {
		err = app.IdentifyIntake(&preview.IntakeCandidate)
	}
	if err != nil {
		t.Fatal(err)
	}
	intake := filepath.Join(root, ".gates", "tmp", "intake")
	intakePath, _, err := app.SaveOriginalCandidate(intake, preview.IntakeCandidate)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.SelectIntake(context.Background(), root, intakePath, "native-execution", func(app.IntakeSelection, settings.Effective, app.IntakePreview) error { return nil }, nil, ""); err != nil {
		t.Fatal(err)
	}
	f, _, err := dependencies.Start(app.StartOptions{Root: root, Capacity: 2, Admission: admission, Owner: app.OwnerBinding{Session: controller.Session}, Request: app.StartRequest{RunID: "native-execution", Provider: runProvider, VCS: "git", BaseSnapshot: git("rev-parse", "HEAD"), IntakeConfirmationReceipt: preview.IntakeCandidate}})
	if err != nil {
		t.Fatal(err)
	}
	return f, dependencies, services, root, app.Session{Provider: runProvider, Parent: controller.Session, Caller: controller, ReceiveOperations: func() bool { return true }}
}

func archiveExecutionEvidence(t *testing.T, root, directory string) {
	t.Helper()
	t.Cleanup(func() {
		output := os.Getenv("FORMAL_GATES_EXECUTION_EVIDENCE")
		if output == "" {
			return
		}
		if err := filepath.WalkDir(filepath.Dir(directory), func(path string, entry os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			relative, err := filepath.Rel(filepath.Dir(directory), path)
			if err != nil {
				return err
			}
			target := filepath.Join(output, "native", relative)
			if entry.IsDir() {
				return os.MkdirAll(target, 0700)
			}
			body, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			return os.WriteFile(target, body, 0600)
		}); err != nil {
			t.Error(err)
		}
		for _, name := range []string{"state.json", "events.jsonl"} {
			body, err := os.ReadFile(filepath.Join(root, ".gates", "engine", "native-execution", name))
			if err == nil {
				if err := os.WriteFile(filepath.Join(output, name), body, 0600); err != nil {
					t.Error(err)
				}
			}
		}
	})
}

func readExecutionJSON(t *testing.T, path string, value any) {
	t.Helper()
	body, err := atomicfile.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(body, value); err != nil {
		t.Fatal(err)
	}
}

func writeExecutionJSON(t *testing.T, path string, value any) {
	t.Helper()
	body, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0600); err != nil {
		t.Fatal(err)
	}
}
