package installation

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"formal-gates/internal/engine/testkit"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
)

func TestReleaseRootBootstrapPreservesExecutableModeAndIdentity(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	source := copyPackageFixture(t)
	binary := filepath.Join(source, "bin", NativeBinaryName())
	if err := os.Chmod(binary, 0o700); err != nil {
		t.Fatal(err)
	}
	project := repairGitProject(t)
	registry := filepath.Join(t.TempDir(), "registry.json")
	launcher := filepath.Join(t.TempDir(), "bin", NativeBinaryName())
	releaseRoot := filepath.Join(t.TempDir(), "releases", "v-test")

	first, err := Install(InstallOptions{
		Source: source, Host: "claude", Scope: "project", Project: project,
		ReleaseRoot: releaseRoot, RegistryPath: registry, BinaryTarget: launcher, Force: true,
	})
	if err != nil {
		t.Fatalf("documented release-root install failed: %v", err)
	}
	document, err := LoadRegistry(registry)
	if err != nil || len(document.Records) != 1 {
		t.Fatalf("initial registry=%+v err=%v", document, err)
	}
	before := document.Records[0]

	sourceInfo, err := os.Stat(binary)
	if err != nil {
		t.Fatal(err)
	}
	releaseInfo, err := os.Stat(filepath.Join(releaseRoot, "bin", NativeBinaryName()))
	if err != nil {
		t.Fatal(err)
	}
	if releaseInfo.Mode().Perm() != sourceInfo.Mode().Perm() {
		t.Fatalf("release changed source executable mode: source=%v release=%v", sourceInfo.Mode().Perm(), releaseInfo.Mode().Perm())
	}
	if _, err := Install(InstallOptions{
		Source: releaseRoot, Host: "claude", Scope: "project", Project: project,
		ReleaseRoot: releaseRoot, RegistryPath: registry, BinaryTarget: launcher,
		Bootstrap: true, Force: true,
	}); err != nil {
		t.Fatalf("release-root bootstrap rejected the registered release: %v", err)
	}

	document, err = LoadRegistry(registry)
	if err != nil || len(document.Records) != 1 {
		t.Fatalf("bootstrapped registry=%+v err=%v", document, err)
	}
	after := document.Records[0]
	if after.ID != before.ID || after.VCSIdentity != before.VCSIdentity ||
		after.PackageDigest != before.PackageDigest || after.InstalledDigest != before.InstalledDigest {
		t.Fatalf("bootstrap rotated registered identity: before=%+v after=%+v", before, after)
	}
	restore := fixtureRegisteredInvocation(registry, first.Targets[0].TargetPath, "")
	defer restore()
	admission, err := ResolveEngineAdmission(project, first.Targets[0].TargetPath, registry)
	if err != nil {
		t.Fatalf("admission after release-root bootstrap failed: %v", err)
	}
	if admission.RecordID != before.ID || admission.PackageDigest != before.PackageDigest {
		t.Fatalf("bootstrap admission lost installed identity: %+v", admission)
	}
}

func TestInstallRetiresAnUnreferencedRelease(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, sharing := range []string{"unreferenced", "other-installation", "candidate-source"} {
		t.Run(sharing, func(t *testing.T) {
			root := t.TempDir()
			options := InstallOptions{Source: copyPackageFixture(t), Host: "claude", Scope: "project", Project: t.TempDir(),
				RegistryPath: filepath.Join(root, "registry.json"), BinaryTarget: filepath.Join(root, "bin", NativeBinaryName()),
				ReleaseRoot: filepath.Join(root, "releases", "original"), Force: true, SkipHooks: true}
			previous := options.ReleaseRoot
			unknown := filepath.Join(filepath.Dir(previous), "user-data.txt")
			put := func(options InstallOptions) InstallReport {
				t.Helper()
				report, err := Install(options)
				if err != nil {
					t.Fatal(err)
				}
				return report
			}
			read := func(path string) []byte {
				t.Helper()
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				return data
			}
			gone := func(path string) {
				t.Helper()
				if _, err := os.Lstat(path); !os.IsNotExist(err) {
					t.Fatalf("expected %s to be removed: %v", path, err)
				}
			}
			first := put(options)
			put(options) // Reinstalling into the same release location keeps it registered.
			mustWriteValidateTest(t, unknown, "unregistered user data\n")
			other := options
			if sharing == "other-installation" {
				other.Host, other.Project = "codex", t.TempDir()
				put(other)
			}
			if sharing == "candidate-source" {
				options.Source = previous
			}
			options.ReleaseRoot = filepath.Join(root, "releases", "replacement")
			oldReadme := filepath.Join(previous, "README.md")
			oldBytes, registryBytes := read(oldReadme), read(options.RegistryPath)
			if sharing == "unreferenced" {
				t.Setenv("FORMAL_GATES_INSTALL_FAULT", "post-switch-smoke")
				if _, err := Install(options); err == nil || !strings.Contains(err.Error(), "post-switch-smoke") {
					t.Fatalf("expected install to roll back before commit: %v", err)
				}
				if !bytes.Equal(read(options.RegistryPath), registryBytes) || !bytes.Equal(read(oldReadme), oldBytes) {
					t.Fatal("failed upgrade changed the original registration or release")
				}
				gone(options.ReleaseRoot)
				t.Setenv("FORMAL_GATES_INSTALL_FAULT", "")
			}
			updated := put(options)
			document, err := LoadRegistry(options.RegistryPath)
			if err != nil || !slices.ContainsFunc(document.Records, func(record RegistryRecord) bool {
				return record.ID == first.Targets[0].RegistryRecordID && record.ReleaseRoot == updated.Targets[0].ReleaseRoot && record.Generation == updated.RegistryEpoch
			}) {
				t.Fatalf("replacement release is not registered for the original target: %v", err)
			}
			if sharing == "unreferenced" {
				gone(previous)
			} else if !bytes.Equal(read(oldReadme), oldBytes) {
				t.Fatal("upgrade changed a referenced release")
			}
			remove := func(options InstallOptions) {
				t.Helper()
				if _, err := Uninstall(UninstallOptions{Host: options.Host, Scope: options.Scope, Project: options.Project, RegistryPath: options.RegistryPath}); err != nil {
					t.Fatal(err)
				}
			}
			remove(options)
			gone(options.ReleaseRoot)
			if sharing == "other-installation" {
				if !bytes.Equal(read(oldReadme), oldBytes) {
					t.Fatal("removing one installation changed the shared release")
				}
				remove(other)
				gone(previous)
			}
			if string(read(unknown)) != "unregistered user data\n" {
				t.Fatal("release maintenance modified unregistered data")
			}
		})
	}
}

func TestAdmissionRejectsStaleInstalledDigest(t *testing.T) {
	t.Parallel()
	source := copyPackageFixture(t)
	project := t.TempDir()
	registry := filepath.Join(t.TempDir(), "registry.json")
	launcher := filepath.Join(t.TempDir(), "bin", NativeBinaryName())
	report, err := Install(InstallOptions{
		Source: source, Host: "claude", Scope: "project", Project: project,
		RegistryPath: registry, BinaryTarget: launcher, Force: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	document, err := LoadRegistry(registry)
	if err != nil {
		t.Fatal(err)
	}
	record := document.Records[0]
	// Records without a separate program identity bind all owned package bytes.
	record.RuntimeDigest = ""
	record.InstalledDigest = strings.Repeat("0", 64)
	repairCommitRegistry(t, registry, record)
	receipt, err := AdmitRegistry(registry, report.Targets[0].RegistryRecordID)
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Accepted || receipt.Code != "UNREGISTERED_INSTALL" || !strings.Contains(receipt.Reason, "stale") {
		t.Fatalf("stale installed digest was admitted: %+v", receipt)
	}
}

func repairGitProject(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	testkit.ConfigureNativePaths(t, root, "claude")
	if err := os.WriteFile(filepath.Join(root, "requirements.md"), []byte(testRequirementDocument("Sample requirement.")), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte("/.claude/\n/CLAUDE.md\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"init"},
		{"config", "user.email", "formal-gates-repair@example.invalid"},
		{"config", "user.name", "Formal Gates Repair"},
		{"add", "requirements.md", ".gitignore"},
		{"commit", "-m", "baseline"},
	} {
		command := exec.Command("git", args...)
		command.Dir = root
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, output)
		}
	}
	return root
}

func repairCommitRegistry(t *testing.T, path string, record RegistryRecord) {
	t.Helper()
	unlock, err := acquireRegistryLock(path)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	document, err := loadRegistryForCommit(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := commitRegistryRecordsUnlocked(path, document, []RegistryRecord{record}); err != nil {
		t.Fatal(err)
	}
}

// payload manifest 未把请求的 host 登记为可安装 host-target
// （缺失或降级为 explanation-level）时，install 必须在创建任何 target/state
// 之前非零拒绝，而不是以 exit 0 接受一个未登记 target。
func TestInstallRejectsManifestUnregisteredHostTargetBeforeTargetCreation(t *testing.T) {
	t.Parallel()
	source := copyPackageFixture(t)
	manifestPath := filepath.Join(source, "formal-gates.manifest.json")
	manifest, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	// 把 Claude Code 从 host-target 降级为 explanation-level：payload 不再登记
	// 该安装目标。
	updated := strings.Replace(string(manifest), "\"name\": \"Claude Code\",\n      \"support\": \"host-target\"", "\"name\": \"Claude Code\",\n      \"support\": \"explanation-level\"", 1)
	if updated == string(manifest) {
		t.Fatal("manifest fixture did not contain the Claude Code host-target entry")
	}
	if err := os.WriteFile(manifestPath, []byte(updated), 0o600); err != nil {
		t.Fatal(err)
	}
	project := t.TempDir()
	registry := filepath.Join(t.TempDir(), "registry.json")
	launcher := filepath.Join(t.TempDir(), "bin", NativeBinaryName())
	_, err = Install(InstallOptions{
		Source: source, Host: "claude", Scope: "project", Project: project,
		RegistryPath: registry, BinaryTarget: launcher, Force: true,
	})
	if err == nil || !strings.Contains(err.Error(), "does not register") {
		t.Fatalf("install accepted a manifest-unregistered host target: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(project, ".claude", "skills", "formal-gates")); !os.IsNotExist(statErr) {
		t.Fatalf("rejected install left a target behind: %v", statErr)
	}
	if _, statErr := os.Stat(launcher); !os.IsNotExist(statErr) {
		t.Fatalf("rejected install left a stable launcher behind: %v", statErr)
	}
}

// Start requires the committed bootstrap receipt before creating engine
// state. The install transaction commits that receipt when it commits the
// registry records, so start accepts a freshly installed registry directly
// and still rejects a missing receipt.
func TestWorkflowStartRequiresCommittedBootstrapReceipt(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	source := copyPackageFixture(t)
	project := repairGitProject(t)
	registry := filepath.Join(t.TempDir(), "registry.json")
	launcher := filepath.Join(t.TempDir(), "bin", NativeBinaryName())
	options := InstallOptions{Source: source, Host: "claude", Scope: "project", Project: project, RegistryPath: registry, BinaryTarget: launcher, Force: true}
	report, err := Install(options)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := repairStartEngine(project, report.Targets[0].TargetPath, registry, "bootstrap-receipt"); err != nil {
		t.Fatalf("install-committed bootstrap receipt did not admit start: %v", err)
	}
	if err := os.Remove(registry + ".bootstrap.json"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := repairStartEngine(project, report.Targets[0].TargetPath, registry, "bootstrap-receipt-missing"); err == nil || !strings.Contains(err.Error(), "bootstrap receipt") {
		t.Fatalf("start accepted missing bootstrap receipt: %v", err)
	}
	if _, err := os.Stat(filepath.Join(project, app.EngineNamespace, "bootstrap-receipt-missing")); !os.IsNotExist(err) {
		t.Fatalf("rejected start created authority: %v", err)
	}
	options.Bootstrap = true
	if _, err = Install(options); err != nil {
		t.Fatal(err)
	}
	if _, _, err = repairStartEngine(project, report.Targets[0].TargetPath, registry, "bootstrap-receipt-committed"); err != nil {
		t.Fatalf("start refused committed bootstrap: %v", err)
	}
}

// Drive checks current installation admission before writing worker materials.
func TestEngineDriveRejectsDisabledAdmissionBeforeArtifactWrite(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	source := copyPackageFixture(t)
	project := repairGitProject(t)
	registry := filepath.Join(t.TempDir(), "registry.json")
	launcher := filepath.Join(t.TempDir(), "bin", NativeBinaryName())
	options := InstallOptions{Source: source, Host: "claude", Scope: "project", Project: project, RegistryPath: registry, BinaryTarget: launcher, Force: true}
	report, err := Install(options)
	if err != nil {
		t.Fatal(err)
	}
	options.Bootstrap = true
	if _, err = Install(options); err != nil {
		t.Fatal(err)
	}
	f, run, err := repairStartEngine(project, report.Targets[0].TargetPath, registry, "hard-reject-before-write")
	if err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(project, app.EngineNamespace, run.RunID, "state.json")
	before, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	document, err := LoadRegistry(registry)
	if err != nil {
		t.Fatal(err)
	}
	record := document.Records[0]
	record.Status = "disabled"
	repairCommitRegistry(t, registry, record)
	if _, err = f.Drive(); err == nil || !strings.HasPrefix(err.Error(), "STALE_FENCING_TOKEN:") {
		t.Fatalf("drive did not reject disabled admission: %v", err)
	}
	if _, err = os.Stat(filepath.Join(project, app.EngineNamespace, run.RunID, "materials")); !os.IsNotExist(err) {
		t.Fatalf("rejected drive wrote worker artifacts: %v", err)
	}
	after, err := os.ReadFile(statePath)
	if err != nil || string(before) != string(after) {
		t.Fatalf("rejected drive changed authority: %v", err)
	}
	record.Status = "active"
	repairCommitRegistry(t, registry, record)
	restored, err := f.Drive()
	if err != nil {
		t.Fatalf("restored admission refused current drive: %v", err)
	}
	if len(restored.WorkerMaterials) != 1 {
		t.Fatalf("restored drive did not issue material: %+v", restored.WorkerMaterials)
	}
	for _, ref := range restored.WorkerMaterials {
		body, err := os.ReadFile(ref.Path)
		if err != nil || !strings.Contains(string(body), "Sample requirement.") {
			t.Fatalf("restored material lost actual requirement: %s %v", body, err)
		}
	}
}

func repairStartEngine(project, target, registry, runID string, records ...string) (*app.Application, app.Run, error) {
	var recordID string
	if len(records) > 0 {
		recordID = records[0]
	}
	restore := fixtureRegisteredInvocation(registry, target, recordID)
	defer restore()
	admission, err := resolveEngineAdmissionBinding(project, target, recordID, true, "", registry)
	if err != nil {
		return nil, app.Run{}, err
	}
	raw, err := os.ReadFile(filepath.Join(project, "requirements.md"))
	if err != nil {
		return nil, app.Run{}, err
	}
	revision := fmt.Sprintf("%x", sha256.Sum256(raw))
	receipt := workflow.IntakeConfirmationReceipt{Source: app.DefaultIntakeSource, Authority: app.DefaultIntakeAuthority, Transport: app.DefaultIntakeTransport, RequirementSource: "requirements.md", RequirementRevision: revision, Artifacts: []workflow.IntakeArtifact{{Path: "requirements.md", Revision: revision}}, SolutionRevision: revision, SolutionDigest: "sha256:" + revision}
	base, err := vcs.New(project, nil).WithRuntimeFiles(admission.RuntimeFiles).Resolve()
	if err != nil {
		return nil, app.Run{}, err
	}
	if err := chooseValidationIntake(project, &receipt, "", ""); err != nil {
		return nil, app.Run{}, err
	}
	return validateDependencies().Start(app.StartOptions{Root: project, Capacity: 1, ArtifactRoot: project, Request: app.StartRequest{RunID: runID, VCS: "git", BaseSnapshot: base, Provider: admission.Provider, IntakeConfirmationReceipt: receipt}, Admission: &app.Admission{LauncherPath: admission.LauncherPath, RegistryPath: admission.RegistryPath, Target: admission.Target, Provider: admission.Provider, PackageDigest: admission.PackageDigest, InstalledTargetIdentity: admission.RecordID, Generation: admission.Generation, Lease: admission.Lease, Token: admission.Token}})
}

func TestManifestRejectsUnknownPackageTargetBeforeInstall(t *testing.T) {
	t.Parallel()
	source := copyPackageFixture(t)
	manifestPath := filepath.Join(source, "formal-gates.manifest.json")
	manifest, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	updated := strings.Replace(string(manifest), `"definitions/"`, `"definitions/", "unknown-target"`, 1)
	if updated == string(manifest) {
		t.Fatal("manifest fixture did not contain the definitions package target")
	}
	if err := os.WriteFile(manifestPath, []byte(updated), 0o600); err != nil {
		t.Fatal(err)
	}
	if result := Package(source); result.OK() || !resultHasPath(result, "formal-gates.manifest.json") {
		t.Fatalf("unknown manifest target was accepted by package validation: %#v", result.Failures)
	}
	project := t.TempDir()
	registry := filepath.Join(t.TempDir(), "registry.json")
	launcher := filepath.Join(t.TempDir(), "bin", NativeBinaryName())
	if _, err := Install(InstallOptions{
		Source: source, Host: "claude", Scope: "project", Project: project,
		RegistryPath: registry, BinaryTarget: launcher, Force: true,
	}); err == nil || (!strings.Contains(err.Error(), "unsupported package target") && !strings.Contains(err.Error(), "unknown-target")) {
		t.Fatalf("install did not reject the unknown manifest target: %v", err)
	}
	if _, err := os.Stat(filepath.Join(project, ".claude", "skills", "formal-gates")); !os.IsNotExist(err) {
		t.Fatalf("manifest rejection left an install target behind: %v", err)
	}
}

func TestFaultMatrixReceiptProvesPreparedRollback(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	source := copyPackageFixture(t)
	fixture := t.TempDir()
	project := filepath.Join(fixture, "project")
	release := filepath.Join(fixture, "release")
	launcher := filepath.Join(fixture, "stable", NativeBinaryName())
	registry := filepath.Join(fixture, "registry.json")
	t.Setenv("FORMAL_GATES_INSTALL_FAULT", "copy-component:runtime")
	if _, err := Install(InstallOptions{
		Source: source, Host: "codex", Scope: "project", Project: project,
		ReleaseRoot: release, BinaryTarget: launcher, RegistryPath: registry, Force: true,
	}); err == nil {
		t.Fatal("partial-copy fault unexpectedly succeeded")
	}
	data, err := os.ReadFile(registry + ".transaction.json.failure.json")
	if err != nil {
		t.Fatal(err)
	}
	var receipt installRecoveryReceipt
	if err := json.Unmarshal(data, &receipt); err != nil {
		t.Fatal(err)
	}
	if !receipt.Prepared || receipt.Outcome != "ROLLED_BACK" {
		t.Fatalf("recovery receipt lacks prepared rollback evidence: %+v", receipt)
	}
}

func TestGlobalInstallRetiresDerivedAdmissionsWithoutChangingRunFiles(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	source := copyPackageFixture(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	registry := filepath.Join(home, ".formal-gates", "registry.json")
	launcher := filepath.Join(home, ".local", "bin", NativeBinaryName())
	fixtureLauncherInvocation(t, launcher)
	options := InstallOptions{Source: source, Host: "codex", Scope: "global", RegistryPath: registry, BinaryTarget: launcher, Force: true, SkipHooks: true}
	installed, err := Install(options)
	if err != nil {
		t.Fatal(err)
	}
	document, err := LoadRegistry(registry)
	if err != nil {
		t.Fatal(err)
	}
	canonical := document.Records[0]
	project := t.TempDir()
	state := filepath.Join(project, ".gates", "engine", "retained", "state.json")
	if err := os.MkdirAll(filepath.Dir(state), 0700); err != nil {
		t.Fatal(err)
	}
	original := []byte("retained user run bytes\n")
	if err := os.WriteFile(state, original, 0600); err != nil {
		t.Fatal(err)
	}
	retired := canonical
	retired.ID += "-project-retained"
	repairCommitRegistry(t, registry, retired)
	if _, err := Install(options); err != nil {
		t.Fatal(err)
	}
	document, err = LoadRegistry(registry)
	if err != nil || len(document.Records) != 1 || document.Records[0].ID != canonical.ID {
		t.Fatal("native install retained derived registry authority", document, err)
	}
	retired.ID += "-another"
	repairCommitRegistry(t, registry, retired)
	options.Bootstrap = true
	if _, err := Install(options); err != nil {
		t.Fatal(err)
	}
	document, err = LoadRegistry(registry)
	if err != nil || len(document.Records) != 1 {
		t.Fatal("native bootstrap retained derived registry authority", err)
	}
	if got, err := os.ReadFile(state); err != nil || string(got) != string(original) {
		t.Fatal("retirement rewrote retained user state", err)
	}
	foreign := canonical
	foreign.ID = "unrelated-global-family"
	repairCommitRegistry(t, registry, foreign)
	before, err := os.ReadFile(registry)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Install(options); err == nil || !strings.Contains(err.Error(), "unaccounted registry identity") {
		t.Fatal("unknown family bypassed normal bootstrap identity", err)
	}
	if after, err := os.ReadFile(registry); err != nil || string(before) != string(after) {
		t.Fatal("unknown family rejection changed registry", err)
	}
	if !isFile(filepath.Join(installed.Targets[0].TargetPath, "bin", NativeBinaryName())) {
		t.Fatal("rejected unknown family removed runtime")
	}
}
