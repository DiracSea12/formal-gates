package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"formal-gates/internal/installation"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/prompts"
	"formal-gates/internal/settings"
)

func TestInstalledRuntimeInventoryStaysOutsideOriginalProjectMaterials(t *testing.T) {
	dependencies := testDependencies()
	if testkit.RunNativePackageTest(t) {
		return
	}
	originalResolver := dependencies.ResolveInstallation
	dependencies.ResolveInstallation = installation.ResolveRunInstallation
	t.Cleanup(func() { dependencies.ResolveInstallation = originalResolver })
	cache := t.TempDir()
	t.Setenv("LOCALAPPDATA", cache)
	t.Setenv("XDG_CACHE_HOME", cache)
	clearHostEnv(t)
	source := writeInstallSource(t, "Installed runtime Submit marker")
	if err := os.RemoveAll(filepath.Join(source, "prompts", "actions")); err != nil {
		t.Fatal(err)
	}
	for _, role := range prompts.RequiredActionIDs {
		mustWriteCLI(t, filepath.Join(source, "prompts", "actions", role+".md"), "Perform only the issued semantic duty.")
	}

	project := t.TempDir()
	testkit.ConfigureNativePaths(t, project, "codex")
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	launcher := filepath.Join(home, ".local", "bin", installTestBinaryName())
	previous := os.Args[0]
	os.Args[0] = launcher
	defer func() {
		os.Args[0] = previous
	}()
	report, err := installation.Install(installation.InstallOptions{Source: source, Host: "codex", Scope: "project", Project: project, BinaryTarget: launcher, Force: true})
	if err != nil {
		t.Fatal(err)
	}
	target := report.Targets[0].TargetPath
	if _, err := installation.Install(installation.InstallOptions{Source: source, Host: "codex", Scope: "project", Project: project, BinaryTarget: launcher, Bootstrap: true}); err != nil {
		t.Fatal(err)
	}
	admission, err := installation.ResolveEngineAdmission(project, target)
	if err != nil {
		t.Fatal(err)
	}
	if !admission.RuntimeFiles.ContainsFile(filepath.Join(target, "README.md")) {
		t.Fatal("the installed package is missing from the inventory")
	}
	mustWriteCLI(t, filepath.Join(project, ".codex", "user-notes.md"), "Submit original project note\n")
	mustWriteCLI(t, filepath.Join(project, "requirements.md"), cliStructuredRequirement("Return accepted output.")+"\n## 方案\n\nUse the existing output owner.\n")
	for _, args := range [][]string{{"init"}, {"config", "user.name", "Fixture"}, {"config", "user.email", "fixture@example.invalid"}, {"add", "requirements.md", "AGENTS.md", ".codex/hooks.json", ".codex/config.toml", ".codex/user-notes.md"}, {"commit", "-m", "Confirmed inputs"}} {
		cliGit(t, project, args...)
	}
	var output, failures bytes.Buffer
	if code := Run("formal-gates", []string{"workflow", "start", "--root", project, "--precheck", "--materials"}, IO{Application: dependencies, Services: testExecutionServices(), Stdout: &output, Stderr: &failures}); code != 0 {
		t.Fatal(code, &failures)
	}
	choices := repliedMaterials(t, output.String())
	note := false
	for _, item := range choices {
		if admission.RuntimeFiles.ContainsFile(filepath.Join(project, filepath.FromSlash(item.Path))) {
			t.Fatal("installed leaf was published", item)
		}
		note = note || item.Path == ".codex/user-notes.md"
	}
	if !note {
		t.Fatal("ordinary host-adjacent user material was hidden")
	}
	base := strings.TrimSpace(cliGit(t, project, "rev-parse", "HEAD"))
	setIntakePanelPreference(t, project, false)
	output.Reset()
	failures.Reset()
	if code := Run("formal-gates", []string{"workflow", "start", "--root", project, "--precheck", "--clarification-complete", "--requirement", "requirements.md"}, IO{Application: dependencies, Services: testExecutionServices(), Stdout: &output, Stderr: &failures}); code != 0 {
		t.Fatal(code, &failures)
	}
	intake, _ := repliedIntake(t, project, output.String())
	// A selection is the user's own interaction; the fixture records it directly.
	chooseCLIIntake(t, project, &intake.IntakeCandidate, settings.DefaultConfigurationName)
	f, run, err := dependencies.Start(app.StartOptions{Root: project, ArtifactRoot: project, Owner: controllerBinding(project, admission.Provider, feedbackParent), Admission: &app.Admission{LauncherPath: admission.LauncherPath, RegistryPath: admission.RegistryPath, Target: admission.Target, Provider: admission.Provider, PackageDigest: admission.PackageDigest, InstalledTargetIdentity: admission.RecordID, Generation: admission.Generation, Lease: admission.Lease, Token: admission.Token}, Request: app.StartRequest{RunID: "inventory", VCS: "git", Provider: admission.Provider, BaseSnapshot: base, DefinitionSource: app.DefaultDefinitionSource, DefinitionDigest: definition.WorkflowDefinitionDigest, IntakeConfirmationReceipt: intake.IntakeCandidate}})
	if err != nil {
		t.Fatal(err)
	}
	requestPath := filepath.Join(project, app.EngineNamespace, run.RunID, "request.json")
	requestBody, err := os.ReadFile(requestPath)
	if err != nil {
		t.Fatal(err)
	}
	var startRequest map[string]json.RawMessage
	if err := json.Unmarshal(requestBody, &startRequest); err != nil {
		t.Fatal(err)
	}
	if _, exists := startRequest["runtimeFiles"]; exists {
		t.Fatal("start request repeats the verified installation inventory")
	}
	for len(run.WorkerMaterials) == 0 {
		run, err = f.Drive()
		if err != nil {
			t.Fatal(err)
		}
		if run.Next.Operator != nil {
			t.Fatal(run.Next)
		}
	}
	// Older requests may carry inventory from their original installation.
	// Reopening and workspace access still use the verified current installation.
	startRequest["runtimeFiles"], err = json.Marshal(map[string]any{"files": []string{filepath.Join(project, ".codex", "user-notes.md")}})
	if err != nil {
		t.Fatal(err)
	}
	legacyRequest, err := json.Marshal(startRequest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(requestPath, legacyRequest, 0600); err != nil {
		t.Fatal(err)
	}
	reopened, err := dependencies.Open(project, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	for action := range run.WorkerMaterials {
		operation := workflowExecutionFixture(t, reopened, action)
		if accepted, _, err := reopened.Submit(workflowExecutionEvent(t, operation, workflow.ExecutionStarted, "")); err != nil || accepted.Status != "ACCEPTED" {
			t.Fatal(accepted, err)
		}
		directory := operation.Directory
		published, err := os.ReadFile(filepath.Join(directory, "native-request.json"))
		if err != nil || !bytes.Equal(published, operation.Request) || definition.Digest(published) != operation.RequestDigest {
			t.Fatal("published native request differs from the issued claim", err)
		}
		for attempt := 0; attempt < 2; attempt++ {
			var result, errors bytes.Buffer
			query := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"workspace","arguments":{"action":"search","query":"Submit"}}}`
			if code := harness.NativeTools(directory, strings.NewReader(query), &result, &errors, harness.ExecutionServices{AdmitWorkspace: dependencies.AdmitWorkspaceExecution}); code != 0 {
				t.Fatal(code, &errors)
			}
			var reply struct {
				Result struct {
					Content []struct{ Text string }
					IsError bool
				}
			}
			if err := json.Unmarshal(result.Bytes(), &reply); err != nil || reply.Result.IsError {
				t.Fatal(result.String(), err)
			}
			var matches struct{ Matches []struct{ Path, Text string } }
			if err := json.Unmarshal([]byte(reply.Result.Content[0].Text), &matches); err != nil {
				t.Fatal(err)
			}
			found := false
			for _, match := range matches.Matches {
				if admission.RuntimeFiles.ContainsFile(filepath.Join(project, filepath.FromSlash(match.Path))) {
					t.Fatal("original admitted search published installed runtime", match)
				}
				if filepath.ToSlash(match.Path) == ".codex/user-notes.md" {
					if match.Text != "Submit original project note\n" {
						t.Fatal("original user content changed", match)
					}
					found = true
				}
			}
			if !found {
				t.Fatal("original user content was not read", result.String())
			}
		}
	}
	// Editing an installed program file outside the installer leaves the open run
	// and project discovery on the registered installation.
	mustWriteCLI(t, filepath.Join(target, "README.md"), "changed runtime")
	materials, _, err := intakeMaterials(project, "")
	if err != nil {
		t.Fatal("project discovery lost the registered installation", err)
	}
	for _, material := range materials {
		if admission.RuntimeFiles.ContainsFile(filepath.Join(project, filepath.FromSlash(material.Path))) {
			t.Fatal("project discovery published an installed file", material)
		}
	}
	current, err := dependencies.Open(project, run.RunID)
	if err != nil {
		t.Fatal("the open run lost its registered installation", err)
	}
	if _, err := current.Drive(); err != nil {
		t.Fatal(err)
	}
	// A new run reads the package and is refused before it leaves any state.
	engine := filepath.Join(project, app.EngineNamespace)
	before, err := os.ReadDir(engine)
	if err != nil {
		t.Fatal(err)
	}
	output.Reset()
	failures.Reset()
	args := []string{"workflow", "start", "--root", project, "--intake", "1", "--configuration", settings.DefaultConfigurationName, "--run-id", "refused"}
	if code := Run("formal-gates", args, IO{Application: dependencies, Services: testExecutionServices(), Stdout: &output, Stderr: &failures}); code == 0 || !strings.Contains(failures.String(), "UNREGISTERED_INSTALL: candidate target identity cannot be verified: ") {
		t.Fatal("a new run accepted a changed installed program", code, output.String(), failures.String())
	}
	after, err := os.ReadDir(engine)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(after) != fmt.Sprint(before) {
		t.Fatal("the refused run left state", before, after)
	}
}
