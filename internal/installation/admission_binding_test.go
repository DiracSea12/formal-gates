//go:build qastructure

package installation

// These tests cover install admission, committed bootstrap receipts, registry
// identities, worker material write fencing and passive Codex hook capture.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/prompts"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func admissionWrite(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func admissionRead(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func admissionRun(t *testing.T, dir, name string, args ...string) {
	t.Helper()
	command := exec.Command(name, args...)
	command.Dir = dir
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, output)
	}
}

func admissionGitProject(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	testkit.ConfigureNativePaths(t, root, "claude")
	admissionWrite(t, filepath.Join(root, "requirements.md"), testRequirementDocument("Sample requirement."), 0o600)
	admissionRun(t, root, "git", "init")
	// Host configuration and managed instructions are project-owned inputs.
	// This fixture explicitly excludes them while retaining installed inventory checks.
	admissionWrite(t, filepath.Join(root, ".git", "info", "exclude"), "/.claude/settings.json\n/CLAUDE.md\n", 0o600)
	admissionRun(t, root, "git", "config", "user.email", "admission@example.invalid")
	admissionRun(t, root, "git", "config", "user.name", "Admission Binding Test")
	admissionRun(t, root, "git", "add", "requirements.md")
	admissionRun(t, root, "git", "commit", "-m", "baseline")
	return root
}

// admissionManifest registers every installable host target so install only
// rejects a host when a scenario explicitly mutates the registration.
const admissionManifest = `{"name":"formal-gates","package_parts":["SKILL.md","README.md","README_EN.md","formal-gates.manifest.json","bin/","agents/","prompts/","gates/","references/","internal/harness/native_dsh.mjs","internal/harness/zcode_credential.mjs","internal/harness/native_workbuddy.mjs","internal/validate/claude_worker.js","internal/validate/codex_worker.js","internal/validate/dsh_plugin.mjs"],"hosts":[
  {"name": "Claude Code", "support": "host-target"},
  {"name": "Codex", "support": "host-target"},
  {"name": "Cursor", "support": "host-target"},
  {"name": "DeepSeek Harness", "support": "host-target"}
]}
`

// admissionSource builds the actual fixture package: managed instructions,
// admitted runtime inventory, prompt catalog and executable package owner.
func admissionSource(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	skill := "---\nname: formal-gates\n---\n" +
		hostInstructionsStartMarker + "\nsample managed rule\n" + hostInstructionsEndMarker + "\n"
	admissionWrite(t, filepath.Join(root, "SKILL.md"), skill, 0o600)
	admissionWrite(t, filepath.Join(root, "README.md"), "sample runtime\n", 0o600)
	admissionWrite(t, filepath.Join(root, "README_EN.md"), "sample runtime en\n", 0o600)
	admissionWrite(t, filepath.Join(root, "formal-gates.manifest.json"), admissionManifest, 0o600)
	admissionWrite(t, filepath.Join(root, "bin", NativeBinaryName()), string(stubBinaryPayload(t)), 0o755)
	admissionWrite(t, filepath.Join(root, "prompts", "reviewer-base.md"), "sample reviewer base\n", 0o600)
	catalog, err := prompts.LoadPromptCatalog(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	for _, action := range catalog.Actions {
		admissionWrite(t, filepath.Join(root, "prompts", "actions", action.ID+".md"), action.Content, 0o600)
	}
	admissionWrite(t, filepath.Join(root, "gates", "admission-gate.md"), "# sample gate\n", 0o600)
	admissionWrite(t, filepath.Join(root, "agents", "agent.md"), "agent\n", 0o600)
	admissionWrite(t, filepath.Join(root, "references", "reference.md"), "reference\n", 0o600)
	for _, name := range []string{"native_dsh.mjs", "zcode_credential.mjs", "native_workbuddy.mjs"} {
		copyValidateTestFile(t, repoRootValidateTest(t), root, "internal/harness/"+name)
	}
	copyHostDriverSources(t, root)
	return root
}

// admissionInstallProject performs the documented native install for one
// project-scope claude target and returns the admission identity workflow
// start needs. The install commits the bootstrap receipt admission requires.
func admissionInstallProject(t *testing.T, source, project, registry, launcher string) (string, string) {
	t.Helper()
	report, err := Install(InstallOptions{
		Source: source, Host: "claude", Scope: "project", Project: project,
		RegistryPath: registry, BinaryTarget: launcher, Force: true,
	})
	if err != nil {
		t.Fatalf("admission native install failed: %v", err)
	}
	if len(report.Targets) != 1 {
		t.Fatalf("admission install reported %d targets: %+v", len(report.Targets), report)
	}
	if _, statErr := os.Stat(registry + ".bootstrap.json"); statErr != nil {
		t.Fatalf("install did not commit the bootstrap receipt: %v", statErr)
	}
	return report.Targets[0].TargetPath, report.Targets[0].RegistryRecordID
}

// admissionSetRecordStatus flips one record's status through the one semantic
// registry transaction owner while holding the shared registry lock.
func admissionSetRecordStatus(t *testing.T, registry, recordID, status string) {
	t.Helper()
	unlock, err := acquireRegistryLock(registry)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	document, err := loadRegistryForCommit(registry)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for index := range document.Records {
		if document.Records[index].ID == recordID {
			document.Records[index].Status = status
			found = true
		}
	}
	if !found {
		t.Fatalf("registry record %q was not found for status flip", recordID)
	}
	if _, err := commitRegistryRecordsUnlocked(registry, document, document.Records); err != nil {
		t.Fatal(err)
	}
}

func admissionRecordByID(t *testing.T, document RegistryDocument, id string) RegistryRecord {
	t.Helper()
	for _, record := range document.Records {
		if record.ID == id {
			return record
		}
	}
	t.Fatalf("registry record %q was not found", id)
	return RegistryRecord{}
}

// TestInstallCommittedBootstrapReceipt pins the install admission boundary:
// a normal install commits registry records plus a bootstrap receipt that
// mirrors the committed active records, and workflow start accepts that
// receipt directly. A missing, invalid, or unaccepted receipt still
// hard-rejects (UNREGISTERED_INSTALL and no state), and the documented
// install --bootstrap maintenance entry commits the same accepted receipt.
func TestInstallCommittedBootstrapReceipt(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	source := admissionSource(t)
	project := admissionGitProject(t)
	isolated := t.TempDir()
	registry := filepath.Join(isolated, "registry.json")
	launcher := filepath.Join(isolated, "bin", NativeBinaryName())
	report, err := Install(InstallOptions{Source: source, Host: "claude", Scope: "project", Project: project, RegistryPath: registry, BinaryTarget: launcher, Force: true})
	if err != nil {
		t.Fatal(err)
	}
	targetPath, recordID := report.Targets[0].TargetPath, report.Targets[0].RegistryRecordID
	var receipt BootstrapReceipt
	if err = json.Unmarshal(admissionRead(t, registry+".bootstrap.json"), &receipt); err != nil {
		t.Fatal(err)
	}
	if !receipt.Accepted || receipt.Operation != "bootstrap" {
		t.Fatalf("install bootstrap receipt not committed: %+v", receipt)
	}
	runID := "admission-first-start"
	if _, err := admissionStartCurrent(project, targetPath, registry, recordID, runID); err != nil {
		t.Fatalf("install-committed bootstrap receipt did not admit start: %v", err)
	}
	rejectRunID := "admission-reject-start"
	rejectStart := func(reason string) {
		t.Helper()
		if _, err := admissionStartCurrent(project, targetPath, registry, recordID, rejectRunID); err == nil || !strings.Contains(err.Error(), "UNREGISTERED_INSTALL") || !strings.Contains(err.Error(), reason) {
			t.Fatalf("start did not reject %q: %v", reason, err)
		}
		if _, err := os.Stat(admissionEngineDirectory(project, rejectRunID)); !os.IsNotExist(err) {
			t.Fatalf("rejected start created authority: %v", err)
		}
	}
	if err := os.Remove(registry + ".bootstrap.json"); err != nil {
		t.Fatal(err)
	}
	rejectStart("bootstrap receipt")
	admissionWrite(t, registry+".bootstrap.json", "{not a receipt", 0600)
	rejectStart("bootstrap receipt is invalid")
	if err := writeJSONAtomically(registry+".bootstrap.json", BootstrapReceipt{Operation: "bootstrap", Accepted: false, Registry: registry, Epoch: 1, ObservedAt: nowReceiptTime()}); err != nil {
		t.Fatal(err)
	}
	rejectStart("not an accepted pre-state receipt")
	if _, err = Install(InstallOptions{Source: source, Host: "claude", Scope: "project", Project: project, RegistryPath: registry, BinaryTarget: launcher, Bootstrap: true, Force: true}); err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(admissionRead(t, registry+".bootstrap.json"), &receipt); err != nil {
		t.Fatal(err)
	}
	if !receipt.Accepted || receipt.Operation != "bootstrap" {
		t.Fatalf("bootstrap receipt not committed: %+v", receipt)
	}
	bootstrapRunID := "admission-bootstrap-start"
	run, err := admissionStartCurrent(project, targetPath, registry, recordID, bootstrapRunID)
	if err != nil {
		t.Fatal(err)
	}
	request := admissionCurrentRequest(t, project, bootstrapRunID)
	if request.InstalledTargetIdentity != recordID || !isFile(filepath.Join(admissionEngineDirectory(project, bootstrapRunID), "state.json")) {
		t.Fatalf("start lost admission identity: %+v %+v", run, request)
	}
}

// TestReinstallBootstrapReceiptTracksCommittedRecords pins the regression
// where install → uninstall → install, or install → install with a different
// package digest, left a stale or missing bootstrap receipt that rejected
// every admission. Each install now rewrites the receipt to mirror the
// committed active records, so admission resolves after every cycle.
func TestReinstallBootstrapReceiptTracksCommittedRecords(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	source := admissionSource(t)
	variant := admissionSource(t)
	admissionWrite(t, filepath.Join(variant, "README.md"), "reinstalled runtime variant\n", 0o600)
	project := admissionGitProject(t)
	isolated := t.TempDir()
	registry := filepath.Join(isolated, "registry.json")
	launcher := filepath.Join(isolated, "bin", NativeBinaryName())
	// Reinstallation replaces credentials, so each start probe must finish
	// before the next install or uninstall transaction.
	startAndAbort := func(target, recordID, runID string) {
		t.Helper()
		if _, err := admissionStartCurrent(project, target, registry, recordID, runID); err != nil {
			t.Fatal(err)
		}
		f, err := validateDependencies().Open(project, runID)
		if err != nil {
			t.Fatal(err)
		}
		candidate, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlAbort})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := f.SubmitConversationControl(host.Call{}, candidate); err != nil {
			t.Fatal(err)
		}
		run, err := f.Drive()
		if err != nil || run.Status != "ABORTED" {
			t.Fatalf("start probe did not finish before reinstall: %s %v", run.Status, err)
		}
	}

	// install → uninstall → install: a full uninstall removes the registry and
	// receipt together; the reinstall must commit a fresh accepted receipt.
	if _, err := Install(InstallOptions{Source: source, Host: "claude", Scope: "project", Project: project, RegistryPath: registry, BinaryTarget: launcher, Force: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := Uninstall(UninstallOptions{Host: "claude", Scope: "project", Project: project, RegistryPath: registry}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(registry + ".bootstrap.json"); !os.IsNotExist(err) {
		t.Fatalf("uninstall left a stale bootstrap receipt: %v", err)
	}
	reinstalled, err := Install(InstallOptions{Source: source, Host: "claude", Scope: "project", Project: project, RegistryPath: registry, BinaryTarget: launcher, Force: true})
	if err != nil {
		t.Fatal(err)
	}
	recordID := reinstalled.Targets[0].RegistryRecordID
	startAndAbort(reinstalled.Targets[0].TargetPath, recordID, "admission-reinstall-full")

	// install → install with a different package digest: the second install
	// must rewrite the receipt so its records match the newly committed
	// digests.
	upgraded, err := Install(InstallOptions{Source: variant, Host: "claude", Scope: "project", Project: project, RegistryPath: registry, BinaryTarget: launcher, Force: true})
	if err != nil {
		t.Fatal(err)
	}
	if upgraded.PackageDigest == reinstalled.PackageDigest {
		t.Fatalf("variant source produced the same package digest: %s", upgraded.PackageDigest)
	}
	recordID = upgraded.Targets[0].RegistryRecordID
	startAndAbort(upgraded.Targets[0].TargetPath, recordID, "admission-reinstall-variant")

	// install → sibling partial-uninstall → install: a surviving sibling record
	// keeps the registry receipt alive with the removed record's stale digest;
	// the reinstall must rewrite it before admission resolves again.
	if _, err := Install(InstallOptions{Source: source, Host: "codex", Scope: "project", Project: project, RegistryPath: registry, BinaryTarget: launcher, Force: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := Uninstall(UninstallOptions{Host: "claude", Scope: "project", Project: project, RegistryPath: registry}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(registry + ".bootstrap.json"); err != nil {
		t.Fatalf("sibling-preserving uninstall removed the bootstrap receipt: %v", err)
	}
	siblingReinstall, err := Install(InstallOptions{Source: variant, Host: "claude", Scope: "project", Project: project, RegistryPath: registry, BinaryTarget: launcher, Force: true})
	if err != nil {
		t.Fatal(err)
	}
	restore := fixtureRegisteredInvocation(registry, siblingReinstall.Targets[0].TargetPath, siblingReinstall.Targets[0].RegistryRecordID)
	defer restore()
	if _, err := ResolveEngineAdmissionByRecord(siblingReinstall.Targets[0].RegistryRecordID, registry); err != nil {
		t.Fatalf("sibling-preserving reinstall was not admitted: %v", err)
	}
}

func TestEngineAdmissionPrecedesWorkerMaterial(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	source := admissionSource(t)
	project := admissionGitProject(t)
	isolated := t.TempDir()
	registry := filepath.Join(isolated, "registry.json")
	launcher := filepath.Join(isolated, "bin", NativeBinaryName())
	target, recordID := admissionInstallProject(t, source, project, registry, launcher)
	runID := "admission-write-fence"
	_, err := admissionStartCurrent(project, target, registry, recordID, runID)
	if err != nil {
		t.Fatal(err)
	}
	f, err := validateDependencies().Open(project, runID)
	if err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(admissionEngineDirectory(project, runID), "state.json")
	before := admissionRead(t, statePath)
	admissionSetRecordStatus(t, registry, recordID, "disabled")
	if _, err = f.Drive(); err == nil || !strings.HasPrefix(err.Error(), "STALE_FENCING_TOKEN:") {
		t.Fatalf("drive accepted disabled admission: %v", err)
	}
	if after := admissionRead(t, statePath); string(after) != string(before) {
		t.Fatal("rejected drive changed authority")
	}
	if _, err = os.Stat(filepath.Join(admissionEngineDirectory(project, runID), "materials")); !os.IsNotExist(err) {
		t.Fatalf("rejected drive left materials: %v", err)
	}
	admissionSetRecordStatus(t, registry, recordID, "active")
	run, err := f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	if len(run.WorkerMaterials) != 1 || len(run.PendingActions) != 1 {
		t.Fatalf("restored drive lost issued material: %+v", run.WorkerMaterials)
	}
	for id, ref := range run.WorkerMaterials {
		raw := admissionRead(t, ref.Path)
		if ref.ActionID != id || !strings.Contains(string(raw), "Sample requirement.") {
			t.Fatalf("issued material lost context: %s", raw)
		}
		sum := sha256.Sum256(raw)
		if "sha256:"+hex.EncodeToString(sum[:]) != ref.Digest {
			t.Fatalf("issued material digest mismatch: %+v", ref)
		}
	}
}

func TestInstallRejectsManifestUnregisteredHostTarget(t *testing.T) {
	t.Parallel()
	const claudeEntry = `{"name": "Claude Code", "support": "host-target"}`
	scenarios := []struct {
		name     string
		manifest string
		rejects  bool
	}{
		{name: "registered-control", manifest: admissionManifest, rejects: false},
		{
			name: "downgraded-support",
			manifest: strings.Replace(admissionManifest, claudeEntry,
				`{"name": "Claude Code", "support": "explanation-level"}`, 1),
			rejects: true,
		},
		{
			name:     "missing-entry",
			manifest: strings.Replace(admissionManifest, claudeEntry+",\n  ", "", 1),
			rejects:  true,
		},
	}
	for _, scenario := range scenarios {
		t.Run(scenario.name, func(t *testing.T) {
			source := admissionSource(t)
			admissionWrite(t, filepath.Join(source, "formal-gates.manifest.json"), scenario.manifest, 0o600)
			project := t.TempDir()
			registry := filepath.Join(t.TempDir(), "registry.json")
			launcher := filepath.Join(t.TempDir(), "bin", NativeBinaryName())
			report, err := Install(InstallOptions{
				Source: source, Host: "claude", Scope: "project", Project: project,
				RegistryPath: registry, BinaryTarget: launcher, Force: true,
			})
			if scenario.rejects {
				if err == nil || !strings.Contains(err.Error(), "does not register") || !strings.Contains(err.Error(), "Claude Code") {
					t.Fatalf("install accepted a manifest-unregistered host target: %v", err)
				}
				if _, statErr := os.Stat(filepath.Join(project, ".claude", "skills", "formal-gates")); !os.IsNotExist(statErr) {
					t.Fatalf("rejected install left a target behind: %v", statErr)
				}
				if _, statErr := os.Stat(launcher); !os.IsNotExist(statErr) {
					t.Fatalf("rejected install left a stable launcher behind: %v", statErr)
				}
				if _, statErr := os.Stat(registry); !os.IsNotExist(statErr) {
					t.Fatalf("rejected install created a registry: %v", statErr)
				}
				if _, statErr := os.Stat(filepath.Join(project, ".gates")); !os.IsNotExist(statErr) {
					t.Fatalf("rejected install created workflow state roots: %v", statErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("registered manifest install failed: %v", err)
			}
			if len(report.Targets) != 1 || !isFile(registry) {
				t.Fatalf("registered manifest install did not commit its target and registry: %+v", report)
			}
		})
	}
}

func TestWorkflowStartRefusesEditedInstalledTarget(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	source := admissionSource(t)
	project := admissionGitProject(t)
	isolated := t.TempDir()
	registry := filepath.Join(isolated, "registry.json")
	launcher := filepath.Join(isolated, "bin", NativeBinaryName())
	report, err := Install(InstallOptions{
		Source: source, Host: "claude", Scope: "project", Project: project,
		RegistryPath: registry, BinaryTarget: launcher, Force: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	recordID := report.Targets[0].RegistryRecordID
	receipt, err := AdmitRegistry(registry, recordID)
	if err != nil {
		t.Fatal(err)
	}
	if !receipt.Accepted || receipt.Code != "ADMITTED" {
		t.Fatalf("freshly installed record was not admitted: %+v", receipt)
	}

	// 留存原始字节，供“恢复→可启动→再篡改→拒绝”三角验证使用。
	installedReadme := filepath.Join(report.Targets[0].TargetPath, "README.md")
	originalReadme := admissionRead(t, installedReadme)
	admissionWrite(t, installedReadme, "edited installed runtime\n", 0o600)
	receipt, err = AdmitRegistry(registry, recordID)
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Accepted || receipt.Code != "UNREGISTERED_INSTALL" || !strings.Contains(receipt.Reason, "stale") {
		t.Fatalf("edited installed target was still admitted: %+v", receipt)
	}
	var persisted AdmissionReceipt
	if err := json.Unmarshal(admissionRead(t, registry+".admission.json"), &persisted); err != nil {
		t.Fatal(err)
	}
	if persisted.Accepted || persisted.Code != "UNREGISTERED_INSTALL" || persisted.RecordID != recordID {
		t.Fatalf("persisted admission receipt does not bind the stale-digest refusal: %+v", persisted)
	}

	// 篡改状态下，同一 project root 的 start 被拒且不创建 run 目录。
	if _, err := admissionStartCurrent(project, report.Targets[0].TargetPath, registry, recordID, "admission-stale-digest"); err == nil || !strings.Contains(err.Error(), "UNREGISTERED_INSTALL") {
		t.Fatalf("workflow start admitted a stale installed digest: %v", err)
	}
	if _, statErr := os.Stat(admissionEngineDirectory(project, "admission-stale-digest")); !os.IsNotExist(statErr) {
		t.Fatalf("stale-digest start created a run directory: %v", statErr)
	}
	// 恢复原始字节并经文档化 bootstrap 提交 receipt：同一 root 的 start 必须
	// 成功，证明 root 与 receipt 路径本身畅通。
	admissionWrite(t, installedReadme, string(originalReadme), 0o600)
	if _, err := Install(InstallOptions{
		Source: source, Host: "claude", Scope: "project", Project: project,
		RegistryPath: registry, BinaryTarget: launcher, Bootstrap: true, Force: true,
	}); err != nil {
		t.Fatalf("documented bootstrap after restoring the installed tree failed: %v", err)
	}
	if _, err := admissionStartCurrent(project, report.Targets[0].TargetPath, registry, recordID, "admission-stale-digest-ok"); err != nil {
		t.Fatalf("workflow start still refused after restore+bootstrap at the same root: %v", err)
	}
	// 再次篡改：同一 root（且 receipt 已在）的 start 再次被拒，拒绝因此特异
	// 地来自 stale installed digest。
	admissionWrite(t, installedReadme, "edited installed runtime\n", 0o600)
	if _, err := admissionStartCurrent(project, report.Targets[0].TargetPath, registry, recordID, "admission-stale-digest"); err == nil || !strings.Contains(err.Error(), "UNREGISTERED_INSTALL") {
		t.Fatalf("workflow start admitted a re-edited installed digest: %v", err)
	}
	if _, statErr := os.Stat(admissionEngineDirectory(project, "admission-stale-digest")); !os.IsNotExist(statErr) {
		t.Fatalf("re-edited stale-digest start created a run directory: %v", statErr)
	}
}

// Current test setup uses the same admission and typed bootstrap owners as the CLI.
func admissionStartCurrent(project, target, registry, recordID, runID string) (app.Run, error) {
	restore := fixtureRegisteredInvocation(registry, target, recordID)
	defer restore()
	admission, err := ResolveEngineAdmissionByRecord(recordID, registry)
	if err != nil {
		return app.Run{}, err
	}
	bound, err := ResolveEngineAdmission(project, target, registry)
	if err != nil {
		return app.Run{}, err
	}
	if admission.RecordID != bound.RecordID {
		return app.Run{}, fmt.Errorf("UNREGISTERED_INSTALL: record does not match workflow root")
	}
	if err := bound.VerifyPackage(); err != nil {
		return app.Run{}, err
	}
	raw, err := os.ReadFile(filepath.Join(project, "requirements.md"))
	if err != nil {
		return app.Run{}, err
	}
	revision := fmt.Sprintf("%x", sha256.Sum256(raw))
	receipt := workflow.IntakeConfirmationReceipt{Source: app.DefaultIntakeSource, Authority: app.DefaultIntakeAuthority, Transport: app.DefaultIntakeTransport, RequirementSource: "requirements.md", RequirementRevision: revision, Artifacts: []workflow.IntakeArtifact{{Path: "requirements.md", Revision: revision}}, SolutionRevision: revision, SolutionDigest: "sha256:" + revision}
	base, err := vcs.New(project, nil).Resolve()
	if err != nil {
		return app.Run{}, err
	}
	if err := chooseValidationIntake(project, &receipt, "", ""); err != nil {
		return app.Run{}, err
	}
	_, run, err := validateDependencies().Start(app.StartOptions{Root: project, ArtifactRoot: project, Capacity: 1, Request: app.StartRequest{RunID: runID, VCS: "git", BaseSnapshot: base, Provider: admission.Provider, IntakeConfirmationReceipt: receipt}, Admission: &app.Admission{LauncherPath: admission.LauncherPath, RegistryPath: admission.RegistryPath, Target: admission.Target, Provider: admission.Provider, PackageDigest: admission.PackageDigest, InstalledTargetIdentity: admission.RecordID, Generation: admission.Generation, Lease: admission.Lease, Token: admission.Token}})
	return run, err
}
func admissionEngineDirectory(root, runID string) string {
	return filepath.Join(root, app.EngineNamespace, runID)
}
func admissionCurrentRequest(t *testing.T, root, runID string) app.StartRequest {
	t.Helper()
	var request app.StartRequest
	if err := json.Unmarshal(admissionRead(t, filepath.Join(admissionEngineDirectory(root, runID), "request.json")), &request); err != nil {
		t.Fatal(err)
	}
	return request
}
