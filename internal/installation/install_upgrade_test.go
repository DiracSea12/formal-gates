package installation

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"formal-gates/internal/app"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/testkit"
)

func TestUpgradeKeepsActiveRunWritable(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	project := repairGitProject(t)
	options := InstallOptions{Source: copyPackageFixture(t), Host: "claude", Scope: "global", RegistryPath: filepath.Join(home, "registry.json"), BinaryTarget: filepath.Join(home, "bin", NativeBinaryName()), Force: true, SkipHooks: true}
	report, err := Install(options)
	if err != nil {
		t.Fatal(err)
	}
	target := report.Targets[0].TargetPath
	old, run, err := repairStartEngine(project, target, options.RegistryPath, "upgrade-owner")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.Drive(); err != nil {
		t.Fatal(err)
	}
	// A compatible plugin repair changes package bytes while retaining workflow rules.
	prompt := filepath.Join(options.Source, "prompts", "actions", "development-worker.md")
	data, err := os.ReadFile(prompt)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(prompt, append(data, []byte("\n安装升级测试材料。\n")...), 0600); err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(project, app.EngineNamespace, run.RunID, "state.json")
	frozenState, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	options.UpgradeRuns = true
	options.ConfirmUpgrade = func(InstallUpgradeCandidate) error { return nil }
	if _, err := Install(options); err != nil {
		t.Fatal("confirmed upgrade cannot preserve active run:", err)
	}
	if _, err := old.Drive(); err == nil || !strings.Contains(err.Error(), "STALE_FENCING_TOKEN") {
		t.Fatal("old writer retained authority", err)
	}
	after, err := os.ReadFile(statePath)
	if err != nil || !bytes.Equal(after, frozenState) {
		t.Fatal("upgrade changed frozen state", err)
	}
	requestData, err := os.ReadFile(filepath.Join(filepath.Dir(statePath), "request.json"))
	if err != nil {
		t.Fatal(err)
	}
	var request app.StartRequest
	if err := json.Unmarshal(requestData, &request); err != nil {
		t.Fatal(err)
	}
	registry, err := LoadRegistry(options.RegistryPath)
	if err != nil {
		t.Fatal(err)
	}
	if request.AdmissionGeneration != registry.Records[0].Generation || request.AdmissionPackageDigest != registry.Records[0].PackageDigest || request.PackageDigest == request.AdmissionPackageDigest {
		t.Fatal("run was not rebound to changed installation", request)
	}
	// This process ran before the upgrade; its next call resolves the new registration.
	f, err := validateDependencies().Open(project, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if f.InstallationGeneration() != registry.Records[0].Generation || f.InstallationGeneration() == old.InstallationGeneration() {
		t.Fatal("the running process kept the retired registration", old.InstallationGeneration(), f.InstallationGeneration())
	}
	if _, err := f.Drive(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(project, app.EngineNamespace, run.RunID, "state.json")); err != nil {
		t.Fatal(err)
	}
}

func TestUpgradeRetainsAdmittedDerivedGlobalRecord(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	project := repairGitProject(t)
	options := InstallOptions{Source: copyPackageFixture(t), Host: "claude", Scope: "global", Project: project,
		RegistryPath: filepath.Join(home, "registry.json"), BinaryTarget: filepath.Join(home, "bin", NativeBinaryName()), Force: true, SkipHooks: true}
	first, err := Install(options)
	if err != nil {
		t.Fatal(err)
	}
	document, err := LoadRegistry(options.RegistryPath)
	if err != nil {
		t.Fatal(err)
	}
	related := document.Records[0]
	related.ID += "-project-admitted"
	repairCommitRegistry(t, options.RegistryPath, related)
	document, err = LoadRegistry(options.RegistryPath)
	if err != nil {
		t.Fatal(err)
	}
	var bootstrap BootstrapReceipt
	data, err := os.ReadFile(options.RegistryPath + ".bootstrap.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &bootstrap); err != nil {
		t.Fatal(err)
	}
	bootstrap.Records, bootstrap.Epoch = document.Records, document.Epoch
	if err := writeJSONAtomically(options.RegistryPath+".bootstrap.json", bootstrap); err != nil {
		t.Fatal(err)
	}
	original, run, err := repairStartEngine(project, related.Target, options.RegistryPath, "related-active", related.ID)
	if err != nil {
		t.Fatal("valid registered derived record did not admit the original run", err)
	}
	old, err := app.UnfinishedRunAdmission(project, run.RunID)
	if err != nil || old == nil || old.InstalledTargetIdentity != related.ID {
		t.Fatal("run did not acquire its registered authority", old, err)
	}
	if _, err := original.Drive(); err != nil {
		t.Fatal("old record did not admit execution", err)
	}
	if _, err := Install(options); !strings.Contains(fmt.Sprint(err), "INSTALL_ACTIVE_RUN") {
		t.Fatal("ordinary install did not protect the active related run", err)
	}
	prompt := filepath.Join(options.Source, "prompts", "actions", "development-worker.md")
	body, err := os.ReadFile(prompt)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(prompt, append(body, []byte("\nRelated installation upgrade.\n")...), 0600); err != nil {
		t.Fatal(err)
	}
	options.UpgradeRuns = true
	options.ConfirmUpgrade = func(candidate InstallUpgradeCandidate) error {
		if len(candidate.Runs) != 1 || candidate.Runs[0].RunID != run.RunID {
			t.Fatal("approval did not identify the existing affected run", candidate.Runs)
		}
		return nil
	}
	replacement, err := Install(options)
	if err != nil {
		t.Fatal("approved upgrade failed to bind the existing related run", err)
	}
	authority, err := app.UnfinishedRunAdmission(project, run.RunID)
	if err != nil || authority == nil || authority.InstalledTargetIdentity != related.ID || authority.Generation != replacement.RegistryEpoch ||
		authority.PackageDigest != replacement.PackageDigest || authority.PackageDigest == first.PackageDigest || authority.Token == old.Token {
		t.Fatal("related run lost its exact target or failed to receive the replaced package authority", authority, err)
	}
	reopened, err := validateDependencies().Open(project, run.RunID)
	if err != nil {
		t.Fatal("new registry and bootstrap did not admit the original run", err)
	}
	current, err := reopened.Drive()
	if err != nil || current.Envelope != run.Envelope {
		t.Fatal("related run could not continue with the same frozen envelope", err)
	}
	t.Logf("approved related record %s rebound generation %d to %d", related.ID, old.Generation, authority.Generation)
}

func TestSharedLauncherUpgradeAffectsOnlyChangedResources(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	project := repairGitProject(t)
	source := copyPackageFixture(t)
	options := InstallOptions{Source: source, Host: "codex", Scope: "global", Project: project, RegistryPath: homeRegistryPath(home), BinaryTarget: filepath.Join(home, "bin", NativeBinaryName()), Force: true, SkipHooks: true}
	global, err := Install(options)
	if err != nil {
		t.Fatal(err)
	}
	globalTarget := global.Targets[0]
	worker, run, err := repairStartEngine(project, globalTarget.TargetPath, options.RegistryPath, "shared-launcher")
	if err != nil {
		t.Fatal(err)
	}
	request := filepath.Join(project, app.EngineNamespace, run.RunID, "request.json")
	read := func(path string) []byte {
		t.Helper()
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return body
	}
	getGlobal := func() RegistryRecord {
		t.Helper()
		doc, err := LoadRegistry(options.RegistryPath)
		if err != nil {
			t.Fatal(err)
		}
		for _, record := range doc.Records {
			if record.ID == globalTarget.RegistryRecordID {
				return record
			}
		}
		t.Fatal("original global record is missing")
		return RegistryRecord{}
	}
	oldRecord, oldRequest := getGlobal(), read(request)
	options.Host, options.Scope = "claude", "project"
	projectInstall, err := Install(options)
	if err != nil || len(projectInstall.ReboundRuns) != 0 || !reflect.DeepEqual(getGlobal(), oldRecord) || !bytes.Equal(read(request), oldRequest) {
		t.Fatal("install without a launcher change affected the other host's original run", projectInstall.ReboundRuns, err)
	}
	if _, err := Uninstall(UninstallOptions{Host: options.Host, Scope: options.Scope, Project: project, RegistryPath: options.RegistryPath}); err != nil {
		t.Fatal("uninstall of another target fenced a run when the shared launcher was retained", err)
	}
	if !reflect.DeepEqual(getGlobal(), oldRecord) || !bytes.Equal(read(request), oldRequest) {
		t.Fatal("disjoint uninstall changed original authority")
	}
	if _, err := worker.Drive(); err != nil {
		t.Fatal("the still-registered original run cannot write", err)
	}
	binary := filepath.Join(source, "bin", NativeBinaryName())
	// The package fixture accepts trailing bytes without changing its commands.
	newLauncher := append(read(binary), []byte("\n# approved launcher bytes\n")...)
	if err := os.WriteFile(binary, newLauncher, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := Install(options); err == nil || !strings.Contains(err.Error(), "INSTALL_ACTIVE_RUN") || !strings.Contains(err.Error(), run.RunID) {
		t.Fatal("changed launcher did not protect the affected sibling run", err)
	}
	options.UpgradeRuns = true
	approved := 0
	options.ConfirmUpgrade = func(candidate InstallUpgradeCandidate) error {
		approved++
		if len(candidate.Runs) != 1 || candidate.Runs[0].RunID != run.RunID {
			t.Fatal("launcher change lost the exact affected run", candidate.Runs)
		}
		return nil
	}
	upgraded, err := Install(options)
	if err != nil || approved != 1 || len(upgraded.ReboundRuns) != 1 || upgraded.ReboundRuns[0].RecordID != oldRecord.ID || !bytes.Equal(read(options.BinaryTarget), newLauncher) {
		t.Fatal("approved launcher replacement did not rebind the original run once", upgraded.ReboundRuns, approved, err)
	}
	actual := getGlobal()
	if actual.Generation != upgraded.RegistryEpoch || actual.Token == oldRecord.Token {
		t.Fatal("affected record did not receive fresh credentials", actual)
	}
	actual.Generation, actual.Lease, actual.Token = oldRecord.Generation, oldRecord.Lease, oldRecord.Token
	if !reflect.DeepEqual(actual, oldRecord) {
		t.Fatal("launcher-only change rewrote the other host's package identity", actual, oldRecord)
	}
	if f, err := validateDependencies().Open(project, run.RunID); err != nil {
		t.Fatal(err)
	} else if current, err := f.Drive(); err != nil || current.Envelope != run.Envelope {
		t.Fatal("rebound installation cannot continue the original run", err)
	}
}

func TestUpgradeRefusalPreservesInstallationAndRun(t *testing.T) {
	for _, scenario := range []string{"no-terminal", "declined", "cancelled", "schema", "definition", "binding", "corrupt", "rollback"} {
		t.Run(scenario, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			project := repairGitProject(t)
			options := InstallOptions{Source: copyPackageFixture(t), Host: "claude", Scope: "global", RegistryPath: filepath.Join(home, "registry.json"), BinaryTarget: filepath.Join(home, "bin", NativeBinaryName()), Force: true, SkipHooks: true}
			report, err := Install(options)
			if err != nil {
				t.Fatal(err)
			}
			_, run, err := repairStartEngine(project, report.Targets[0].TargetPath, options.RegistryPath, "upgrade-owner")
			if err != nil {
				t.Fatal(err)
			}
			state := filepath.Join(project, app.EngineNamespace, run.RunID, "state.json")
			if scenario == "schema" || scenario == "definition" || scenario == "binding" {
				data, err := os.ReadFile(state)
				if err != nil {
					t.Fatal(err)
				}
				var doc map[string]any
				if err := json.Unmarshal(data, &doc); err != nil {
					t.Fatal(err)
				}
				key, value := "stateSchemaVersion", "5"
				if scenario == "definition" {
					key, value = "definitionDigest", "unsupported"
				}
				if scenario == "binding" {
					key, value = "packageDigest", "unsupported"
				}
				doc[key] = value
				data, err = json.Marshal(doc)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(state, data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "corrupt" {
				if err := os.WriteFile(state, []byte("bad state JSON"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			paths := []string{state, filepath.Join(filepath.Dir(state), "request.json"), options.RegistryPath, options.BinaryTarget}
			before := map[string][]byte{}
			for _, path := range paths {
				before[path], err = os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
			}
			calls := 0
			if scenario != "no-terminal" {
				options.ConfirmUpgrade = func(InstallUpgradeCandidate) error {
					calls++
					if scenario == "cancelled" || scenario == "declined" {
						return errors.New("INSTALL_UPGRADE_CANCELLED")
					}
					return nil
				}
			}
			options.UpgradeRuns = true
			if scenario == "rollback" {
				t.Setenv("FORMAL_GATES_INSTALL_FAULT", "registry-commit")
			}
			_, err = Install(options)
			if err == nil {
				t.Fatal("upgrade unexpectedly succeeded")
			}
			code := "INSTALL_UPGRADE_CANCELLED"
			if scenario == "no-terminal" {
				code = "INSTALL_UPGRADE_CONFIRMATION_REQUIRED"
			}
			if scenario == "schema" || scenario == "definition" {
				code = "INSTALL_UPGRADE_INCOMPATIBLE"
			}
			if scenario == "binding" || scenario == "corrupt" {
				code = "INSTALL_UPGRADE_CHECK_FAILED"
				cause := "packageDigest"
				if scenario == "corrupt" {
					cause = "persistence: decode"
				}
				if strings.Contains(err.Error(), "INSTALL_UPGRADE_INCOMPATIBLE") || !strings.Contains(err.Error(), cause) || calls != 0 {
					t.Errorf("check mislabeled the original problem or requested a decision: %v; decisions = %d", err, calls)
				}
			}
			if scenario == "rollback" {
				code = "registry-commit"
			}
			if !strings.Contains(err.Error(), code) {
				t.Fatal(err)
			}
			if (scenario == "schema" || scenario == "definition" || scenario == "no-terminal") && calls != 0 {
				t.Fatal("read user decision before compatibility and terminal checks")
			}
			for path, want := range before {
				got, err := os.ReadFile(path)
				if err != nil || !bytes.Equal(got, want) {
					t.Fatal("rejected upgrade changed", path, err)
				}
			}
		})
	}
}

func TestInstallUpgradeCandidateDecision(t *testing.T) {
	for _, scenario := range []string{"accepted", "declined", "package-changed", "runs-changed", "target-changed", "package-changed-during-decision"} {
		t.Run(scenario, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			project := repairGitProject(t)
			options := InstallOptions{Source: copyPackageFixture(t), Host: "claude", Scope: "global", Project: project, RegistryPath: filepath.Join(home, "registry.json"), BinaryTarget: filepath.Join(home, "bin", NativeBinaryName()), Force: true, SkipHooks: true}
			report, err := Install(options)
			if err != nil {
				t.Fatal(err)
			}
			_, run, err := repairStartEngine(project, report.Targets[0].TargetPath, options.RegistryPath, "upgrade-conversation")
			if err != nil {
				t.Fatal(err)
			}
			options.UpgradeRuns = true
			paths := []string{options.RegistryPath, options.BinaryTarget, filepath.Join(project, app.EngineNamespace, run.RunID, "state.json"), filepath.Join(project, app.EngineNamespace, run.RunID, "request.json")}
			before := map[string][]byte{}
			for _, path := range paths {
				before[path], err = os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
			}
			_, err = Install(options)
			var required *InstallUpgradeRequired
			if !errors.As(err, &required) {
				t.Fatalf("missing program candidate: %v", err)
			}
			candidate := required.Candidate
			body, err := json.Marshal(candidate)
			if err != nil {
				t.Fatal("cannot encode the original installation candidate", err)
			}
			var saved InstallUpgradeCandidate
			if err := json.Unmarshal(body, &saved); err != nil || candidate.Match(saved) != nil {
				t.Fatal("saved candidate changed its original binding", err)
			}
			if candidate.PackageDigest == "" || candidate.RegistryDigest == "" || len(candidate.Runs) != 1 || candidate.Runs[0].RunID != run.RunID || len(candidate.Targets) != 1 {
				t.Fatalf("incomplete candidate: %+v", candidate)
			}
			if scenario == "package-changed" {
				path := filepath.Join(options.Source, "README.md")
				if err := os.WriteFile(path, []byte("changed candidate package\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "runs-changed" {
				candidate.Runs = nil
			}
			if scenario == "target-changed" {
				candidate.Targets = []string{filepath.Join(home, "other-installation")}
			}
			calls := 0
			options.ConfirmUpgrade = func(current InstallUpgradeCandidate) error {
				calls++
				if scenario == "declined" {
					return fmt.Errorf("user declined")
				}
				if scenario == "package-changed-during-decision" {
					if err := os.WriteFile(filepath.Join(options.Source, "README.md"), []byte("changed while deciding\n"), 0600); err != nil {
						return err
					}
				}
				return candidate.Match(current)
			}
			_, err = Install(options)
			if calls != 1 {
				t.Fatalf("confirmation calls: %d, error: %v", calls, err)
			}
			if scenario == "accepted" {
				if err != nil {
					t.Fatal(err)
				}
				f, err := validateDependencies().Open(project, run.RunID)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.Drive(); err != nil {
					t.Fatal("rebound run cannot continue", err)
				}
				return
			}
			if err == nil {
				t.Fatal("unconfirmed or mismatched installation accepted")
			}
			for path, want := range before {
				got, err := os.ReadFile(path)
				if err != nil || !bytes.Equal(got, want) {
					t.Fatal("rejected upgrade changed", path, err)
				}
			}
		})
	}
}

func TestInstallWithoutRunsNeedsNoDecision(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	options := InstallOptions{Source: copyPackageFixture(t), Host: "claude", Scope: "global", RegistryPath: filepath.Join(home, "registry.json"), BinaryTarget: filepath.Join(home, "bin", NativeBinaryName()), Force: true, SkipHooks: true}
	options.ConfirmUpgrade = func(InstallUpgradeCandidate) error {
		t.Fatal("ordinary installation requested a decision")
		return nil
	}
	if _, err := Install(options); err != nil {
		t.Fatal(err)
	}
	options.UpgradeRuns = true
	if _, err := Install(options); err != nil {
		t.Fatal(err)
	}
}
