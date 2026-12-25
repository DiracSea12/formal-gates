package installation

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/settings"
)

func TestRepairInstallsPromotedCandidateRebindsAndRecoversWithoutReinstall(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	source := copyPackageFixture(t)
	repository := repoRootValidateTest(t)
	copyValidateTestFile(t, repository, source, "go.sum")
	if err := copyTreeForBackup(filepath.Join(repository, "internal"), filepath.Join(source, "internal")); err != nil {
		t.Fatal(err)
	}
	testkit.ConfigureNativePaths(t, source, "claude")
	for path, body := range map[string]string{
		"requirements.md": testRequirementDocument("Original run requirement."),
		"findings.md":     "8. Repair the original documented workflow.\n   Owner: install and resume automatically.\n",
		".gitignore":      "/.claude/\n/CLAUDE.md\n/.gates/\n",
		"contract.json":   "{}",
		"cmd/formal-gates/main.go": strings.Replace(installPackageContractProgram, `if len(os.Args) == 2 && os.Args[1] == "--version" {`, `if len(os.Args)==5 && os.Args[1]=="install" && os.Args[2]=="check-run" {
            data,err:=os.ReadFile(filepath.Join(os.Args[3],".gates","engine",os.Args[4],"request.json"));fail(err)
            var request struct{RunID string `+"`json:\"runId\"`"+`};fail(json.Unmarshal(data,&request))
            if request.RunID!=os.Args[4]{fail(fmt.Errorf("compatibility input identity mismatch"))};return
        }
        if len(os.Args) == 2 && os.Args[1] == "--version" {`, 1),
	} {
		full := filepath.Join(source, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(full), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	runner := vcs.ExecRunner{}
	manifestPath := filepath.Join(source, "formal-gates.manifest.json")
	manifestBytes, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	var manifest map[string]any
	if err := json.Unmarshal(manifestBytes, &manifest); err != nil {
		t.Fatal(err)
	}
	manifest["package_parts"] = append(manifest["package_parts"].([]any), "contract.json")
	manifestBytes, err = json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifestPath, manifestBytes, 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init"}, {"config", "user.name", "Repair test"}, {"config", "user.email", "repair@example.invalid"}, {"add", "."}, {"commit", "-m", "Source candidate"}} {
		if out, err := runner.Run(source, "git", args...); err != nil {
			t.Fatalf("git %v: %s %v", args, out, err)
		}
	}
	options := InstallOptions{Source: source, Host: "claude", Scope: "global", RegistryPath: filepath.Join(home, "registry.json"), BinaryTarget: filepath.Join(home, "bin", NativeBinaryName()), Force: true, SkipHooks: true}
	report, err := Install(options)
	if err != nil {
		t.Fatal(err)
	}
	_, original, err := repairStartEngine(source, report.Targets[0].TargetPath, options.RegistryPath, "run-original")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fixtureRegisteredInvocation(options.RegistryPath, report.Targets[0].TargetPath, report.Targets[0].RegistryRecordID))
	preview, err := app.PrepareRepairRequirement(source, original.RunID, []app.RepairSource{{Path: "findings.md", Entry: 8}}, "")
	if err != nil {
		t.Fatal(err)
	}
	base, err := vcs.New(source, nil).Resolve()
	if err != nil {
		t.Fatal(err)
	}
	run := app.Run{RunID: "run-program-repair", Status: "COMPLETE", PromotedSnapshot: base, IntakeReceipt: &app.IntakeReceipt{Confirmation: preview.IntakeCandidate}, Configuration: workflow.ConfigurationSelection{Configuration: settings.DefaultConfiguration()}}
	statePath := filepath.Join(source, app.EngineNamespace, original.RunID, "state.json")
	state, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	for _, status := range []string{"ACTIVE", "ABORTED"} {
		negative := run
		negative.Status = status
		if _, err := InstallCompletedRepair(context.Background(), source, negative); err == nil {
			t.Fatal("non-complete repair installed", status)
		}
	}
	binding, err := InstallCompletedRepair(context.Background(), source, run)
	if err != nil {
		t.Fatal(err)
	}
	if binding == nil || binding.RunID != original.RunID {
		t.Fatalf("binding=%+v", binding)
	}
	after, err := os.ReadFile(statePath)
	if err != nil || !bytes.Equal(state, after) {
		t.Fatal("installation changed workflow state", err)
	}
	doc, err := LoadRegistry(options.RegistryPath)
	if err != nil {
		t.Fatal(err)
	}
	generation := doc.Records[0].Generation
	if generation <= binding.Admission.Generation || doc.Records[0].VCSIdentity != "git:"+base {
		t.Fatal("installation did not bind promoted candidate", doc.Records[0])
	}
	requestBytes, err := os.ReadFile(filepath.Join(filepath.Dir(statePath), "request.json"))
	if err != nil {
		t.Fatal(err)
	}
	var request app.StartRequest
	if err := json.Unmarshal(requestBytes, &request); err != nil {
		t.Fatal(err)
	}
	if request.AdmissionGeneration != generation {
		t.Fatal("original run was not rebound")
	}
	if _, err := os.Stat(filepath.Join(source, ".gates", "tmp", "repair-install", run.RunID)); !os.IsNotExist(err) {
		t.Fatal("build workspace remained", err)
	}
	if _, err := InstallCompletedRepair(context.Background(), source, run); err != nil {
		t.Fatal("recovery", err)
	}
	doc, err = LoadRegistry(options.RegistryPath)
	if err != nil || doc.Records[0].Generation != generation {
		t.Fatal("recovery installed twice", err)
	}
	if _, err := validateDependencies().Open(source, original.RunID); err != nil {
		t.Fatal("original run cannot reopen", err)
	}
}
