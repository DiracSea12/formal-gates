//go:build qastructure

package installation

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

func installWriteFile(t *testing.T, path string, data []byte, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, mode); err != nil {
		t.Fatal(err)
	}
}

func installReadFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func installRun(t *testing.T, dir, name string, args ...string) string {
	t.Helper()
	command := exec.Command(name, args...)
	command.Dir = dir
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, output)
	}
	return strings.TrimSpace(string(output))
}

func installRepoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok || !filepath.IsAbs(file) {
		t.Fatal("could not locate the whitebox test source as an absolute path")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
}

func installRawRecordByID(t *testing.T, data []byte, id string) []byte {
	t.Helper()
	var envelope struct {
		Records []json.RawMessage `json:"records"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		t.Fatal(err)
	}
	for _, raw := range envelope.Records {
		var record RegistryRecord
		if err := json.Unmarshal(raw, &record); err != nil {
			t.Fatal(err)
		}
		if record.ID == id {
			return append([]byte(nil), raw...)
		}
	}
	t.Fatalf("registry record %q was not found in raw document", id)
	return nil
}

func installGitProject(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	return installGitProjectAt(t, root)
}

func installGitProjectAt(t *testing.T, root string) string {
	t.Helper()
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	installWriteFile(t, filepath.Join(root, "requirements.md"), []byte(testRequirementDocument("The workflow uses the registered installation bound to its project.")), 0o600)
	installRun(t, root, "git", "init")
	installRun(t, root, "git", "config", "user.email", "install-fixture@example.invalid")
	installRun(t, root, "git", "config", "user.name", "Install Boundaries Test")
	installRun(t, root, "git", "add", "requirements.md")
	installRun(t, root, "git", "commit", "-m", "baseline")
	return root
}

func installFixtureSource(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	skill := "---\nname: formal-gates\n---\n" + hostInstructionsStartMarker + "\ninstall fixture rule\n" + hostInstructionsEndMarker + "\n"
	installWriteFile(t, filepath.Join(root, "SKILL.md"), []byte(skill), 0o600)
	installWriteFile(t, filepath.Join(root, "README.md"), []byte("install fixture runtime\n"), 0o600)
	installWriteFile(t, filepath.Join(root, "README_EN.md"), []byte("install fixture runtime\n"), 0o600)
	installWriteFile(t, filepath.Join(root, "formal-gates.manifest.json"), []byte(hostTargetTestManifest), 0o600)
	installWriteFile(t, filepath.Join(root, "bin", NativeBinaryName()), stubBinaryPayload(t), 0o700)
	for _, relative := range []string{"agents/agent.md", "prompts/action.md", "gates/gate.md", "references/reference.md"} {
		installWriteFile(t, filepath.Join(root, filepath.FromSlash(relative)), []byte(relative+"\n"), 0o600)
	}
	for _, name := range []string{"native_dsh.mjs", "zcode_credential.mjs", "native_workbuddy.mjs"} {
		copyValidateTestFile(t, repoRootValidateTest(t), root, "internal/harness/"+name)
	}
	copyHostDriverSources(t, root)
	return root
}

func installRecord(id, target, launcher, scope, host, projectRoot, status string) RegistryRecord {
	target = vcs.CanonicalPath(target)
	launcher = vcs.CanonicalPath(launcher)
	projectRoot = vcs.CanonicalPath(projectRoot)
	stateRoot := vcs.CanonicalPath(filepath.Join(projectRoot, ".gates"))
	resourceRoot := vcs.CanonicalPath(filepath.Join(projectRoot, ".formal-gates-resources"))
	runtimeSibling := vcs.CanonicalPath(filepath.Dir(target))
	return RegistryRecord{
		ID: id, Target: target, LauncherPath: launcher, Scope: scope, Host: host,
		ProjectRoot: projectRoot, StateRoot: stateRoot, ResourceRoot: resourceRoot,
		RuntimeSibling: runtimeSibling, Status: status,
		VCSIdentity: "fixture-native", PackageDigest: "sha256:fixture-source", InstalledDigest: "sha256:fixture-target",
		Generation: 1, Lease: "lease-" + id, Token: "token-" + id,
		CanonicalPaths: map[string]string{
			"target": target, "launcher": launcher, "projectRoot": projectRoot,
			"stateRoot": stateRoot, "resourceRoot": resourceRoot, "runtimeSibling": runtimeSibling,
		},
	}
}

func installWriteRegistry(t *testing.T, path string, epoch uint64, records ...RegistryRecord) []byte {
	t.Helper()
	document, err := json.MarshalIndent(RegistryDocument{SchemaVersion: RegistrySchemaVersion, Epoch: epoch, Records: records}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	data := append(document, '\n')
	installWriteFile(t, path, data, 0o600)
	return data
}

func installRecordByID(t *testing.T, document RegistryDocument, id string) RegistryRecord {
	t.Helper()
	for _, record := range document.Records {
		if record.ID == id {
			return record
		}
	}
	t.Fatalf("registry record %q was not found", id)
	return RegistryRecord{}
}

func installPathWithin(parent, path string) bool {
	parent = vcs.CanonicalPath(parent)
	path = vcs.CanonicalPath(path)
	relative, err := filepath.Rel(parent, path)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) && !filepath.IsAbs(relative)
}

// installAssertNoTransactionArtifacts 验证事务结束（提交或回滚）后没有
// 残留。普通事务释放锁描述符，最终卸载同时退役未使用的锁路径。
func installAssertNoTransactionArtifacts(t *testing.T, registry, target string) {
	t.Helper()
	for _, pattern := range []string{
		filepath.Join(filepath.Dir(registry), ".formal-gates-transaction-*"),
		filepath.Join(filepath.Dir(target), ".formal-gates-stage-*"),
	} {
		matches, err := filepath.Glob(pattern)
		if err != nil {
			t.Fatal(err)
		}
		if len(matches) != 0 {
			t.Fatalf("transaction residue matched %s: %v", pattern, matches)
		}
	}
	if _, err := os.Stat(installOuterJournalPath(registry)); !os.IsNotExist(err) {
		t.Fatalf("transaction journal remains: %v", err)
	}
	if info, err := os.Lstat(installLockPath(registry)); err == nil && !info.Mode().IsRegular() {
		t.Fatalf("install lock artifact is not a regular file: %s", installLockPath(registry))
	}
	if release, err := acquireInstallLock(registry); err != nil {
		t.Fatalf("finished transaction did not release the install lock: %v", err)
	} else {
		release()
	}
}

func TestPackageReceiptBindsStableAndInstalledIdentities(t *testing.T) {
	t.Parallel()
	source := installFixtureSource(t)
	installed := installFixtureSource(t)
	installWriteFile(t, filepath.Join(installed, "README.md"), []byte("installed runtime only\n"), 0o600)
	installRun(t, source, "git", "init")
	installRun(t, source, "git", "config", "user.email", "install-package@example.invalid")
	installRun(t, source, "git", "config", "user.name", "Install Boundaries Test")
	installRun(t, source, "git", "add", ".")
	installRun(t, source, "git", "commit", "-m", "package identity")
	vcsIdentity := installRun(t, source, "git", "rev-parse", "HEAD")
	hostConfig := filepath.Join(t.TempDir(), "host", "config.json")
	installWriteFile(t, hostConfig, []byte("{}\n"), 0o600)
	unauthorized := filepath.Join(t.TempDir(), "outside", "sentinel")
	installWriteFile(t, unauthorized, []byte("must remain\n"), 0o600)

	first, err := PackageReceipt(source, installed)
	if err != nil {
		t.Fatal(err)
	}
	second, err := PackageReceipt(source, installed)
	if err != nil {
		t.Fatal(err)
	}
	if first.Digest == "" || !reflect.DeepEqual(first, second) {
		t.Fatalf("package receipt was not deterministic: first=%+v second=%+v", first, second)
	}
	installedReceipt, err := PackageReceipt(installed, source)
	if err != nil {
		t.Fatal(err)
	}
	if installedReceipt.Digest == first.Digest || reflect.DeepEqual(installedReceipt.Entries, first.Entries) {
		t.Fatalf("source and installed fixtures did not establish distinct package identity: source=%+v installed=%+v", first, installedReceipt)
	}
	for _, entry := range first.Entries {
		expected := filepath.Join(source, filepath.FromSlash(entry.Path))
		if !installPathWithin(source, entry.RealPath) || entry.RealPath != vcs.CanonicalPath(expected) {
			t.Fatalf("package entry did not resolve within source identity: entry=%+v expected=%s", entry, vcs.CanonicalPath(expected))
		}
	}
	for _, entry := range installedReceipt.Entries {
		expected := filepath.Join(installed, filepath.FromSlash(entry.Path))
		if !installPathWithin(installed, entry.RealPath) || entry.RealPath != vcs.CanonicalPath(expected) {
			t.Fatalf("installed package entry did not resolve within installed identity: entry=%+v expected=%s", entry, vcs.CanonicalPath(expected))
		}
	}
	baseline, err := BuildBaselineReceipt("git:"+vcsIdentity, source, installed, map[string]string{"hostConfig": hostConfig})
	if err != nil {
		t.Fatal(err)
	}
	if baseline.VCSIdentity != "git:"+vcsIdentity || baseline.SourceRoot != vcs.CanonicalPath(source) || baseline.InstalledTarget != vcs.CanonicalPath(installed) || baseline.PackageDigest != first.Digest || baseline.InstalledTargetDigest != installedReceipt.Digest {
		t.Fatalf("baseline did not bind package identities: %+v", baseline)
	}
	if baseline.CanonicalPaths["hostConfig"] != vcs.CanonicalPath(hostConfig) || len(baseline.PackageManifest) != len(first.Entries) {
		t.Fatalf("baseline lost canonical or manifest identity: %+v", baseline)
	}
	if got := installReadFile(t, unauthorized); string(got) != "must remain\n" {
		t.Fatalf("package receipt touched an unauthorized namespace: %q", got)
	}
	if _, err := os.Stat(filepath.Join(source, ".gates")); !os.IsNotExist(err) {
		t.Fatalf("package receipt created a workflow namespace: %v", err)
	}
}

func TestBaselineReceiptValidatesManifestPathsAndIdentityBoundaries(t *testing.T) {
	t.Parallel()
	source := installFixtureSource(t)
	installed := installFixtureSource(t)
	stateRoot := t.TempDir()
	resourceRoot := t.TempDir()
	registry := filepath.Join(t.TempDir(), "registry.json")
	installWriteFile(t, registry, []byte("registry\n"), 0o600)
	hostConfig := filepath.Join(t.TempDir(), "host.json")
	installWriteFile(t, hostConfig, []byte("{}\n"), 0o600)

	receipt, err := BuildBaselineReceipt("git:install", source, installed, map[string]string{
		"hostConfig": hostConfig, "stateRoot": stateRoot, "resourceRoot": resourceRoot, "registry": registry,
	})
	if err != nil {
		t.Fatal(err)
	}
	if receipt.InstalledTarget != vcs.CanonicalPath(installed) || receipt.InstalledTargetDigest == "" || receipt.PackageDigest == "" {
		t.Fatalf("installed identity is incomplete: %+v", receipt)
	}
	for _, entry := range receipt.PackageManifest {
		if !filepath.IsAbs(entry.RealPath) || !installPathWithin(source, entry.RealPath) || entry.Size < 0 || entry.SHA256 == "" {
			t.Fatalf("manifest entry lacks realpath/Lstat-like identity: %+v", entry)
		}
		path := filepath.Join(source, filepath.FromSlash(entry.Path))
		info, statErr := os.Lstat(path)
		if statErr != nil {
			t.Fatal(statErr)
		}
		actualDigest, digestErr := fileDigest(path)
		if digestErr != nil {
			t.Fatal(digestErr)
		}
		if entry.Size != info.Size() || entry.SHA256 != actualDigest || entry.RealPath != vcs.CanonicalPath(path) || filepath.Clean(entry.RealPath) != vcs.CanonicalPath(path) {
			t.Fatalf("manifest entry is not faithful to its source file: entry=%+v size=%d digest=%s realpath=%s", entry, info.Size(), actualDigest, vcs.CanonicalPath(path))
		}
	}
	for name, want := range map[string]string{"sourceRoot": source, "installedTarget": installed, "hostConfig": hostConfig, "stateRoot": stateRoot, "resourceRoot": resourceRoot, "registry": registry} {
		if got := receipt.CanonicalPaths[name]; got != vcs.CanonicalPath(want) {
			t.Fatalf("canonical path %s is not equal to its realpath: got=%q want=%q", name, got, vcs.CanonicalPath(want))
		}
	}
	if len(receipt.Disjoint) != 1 || receipt.Disjoint[vcs.CanonicalPath(source)] != vcs.CanonicalPath(source) {
		t.Fatalf("installed identity did not retain the complete source disjoint proof: %+v", receipt.Disjoint)
	}
	for name, path := range receipt.CanonicalPaths {
		if !filepath.IsAbs(path) || strings.TrimSpace(name) == "" {
			t.Fatalf("canonical path is incomplete: %q=%q", name, path)
		}
	}
	overlapCases := []struct {
		name string
		root string
		path string
	}{
		{"installed equals source", source, source},
		{"canonical path overlaps source", source, source},
		{"canonical path overlaps installed", installed, installed},
	}
	for _, test := range overlapCases {
		t.Run(test.name, func(t *testing.T) {
			if _, err := BuildBaselineReceipt("git:install", test.root, test.path, nil); err == nil || !strings.Contains(err.Error(), "overlaps") {
				t.Fatalf("overlapping identity was accepted: %v", err)
			}
		})
	}
	for name, invalid := range map[string]BaselineReceipt{
		"missing VCS":     func() BaselineReceipt { value := receipt; value.VCSIdentity = ""; return value }(),
		"missing package": func() BaselineReceipt { value := receipt; value.PackageDigest = ""; return value }(),
	} {
		t.Run(name, func(t *testing.T) {
			target := filepath.Join(t.TempDir(), "nested", "invalid.json")
			if err := WriteBaselineReceipt(target, invalid); err == nil {
				t.Fatal("incomplete identity was persisted")
			}
			if _, statErr := os.Stat(target); !os.IsNotExist(statErr) {
				t.Fatalf("incomplete identity created a receipt before rejection: %v", statErr)
			}
		})
	}
	for name, path := range map[string]string{"auxiliary root mixed with installed target": installed, "auxiliary root mixed with source root": source} {
		t.Run(name, func(t *testing.T) {
			if _, err := BuildBaselineReceipt("git:install", source, installed, map[string]string{"stateRoot": path}); err == nil || !strings.Contains(err.Error(), "overlaps") {
				t.Fatalf("mixed source/installed identity was accepted: %v", err)
			}
		})
	}
}

func TestRegistryOwnerPreservesRecordsAcrossInstallAndUninstall(t *testing.T) {
	t.Parallel()
	source := installFixtureSource(t)
	project := t.TempDir()
	registry := filepath.Join(t.TempDir(), "registry.json")
	launcher := filepath.Join(t.TempDir(), "stable", NativeBinaryName())
	if _, err := Install(InstallOptions{Source: source, Host: "claude", Scope: "project", Project: project, RegistryPath: registry, BinaryTarget: launcher, Force: true}); err != nil {
		t.Fatal(err)
	}
	firstDocument, err := LoadRegistry(registry)
	if err != nil {
		t.Fatal(err)
	}
	claudeBefore := installRecordByID(t, firstDocument, firstDocument.Records[0].ID)
	claudeTarget, err := resolveInstallTarget("claude", "project", project)
	if err != nil {
		t.Fatal(err)
	}
	claudeReceipt, err := PackageReceipt(claudeTarget.targetPath)
	if err != nil {
		t.Fatal(err)
	}
	claudeHook := installReadFile(t, claudeTarget.hookConfig)
	claudeRule := installReadFile(t, claudeTarget.managedRulePath)
	claudeRawBeforeSecond := installRawRecordByID(t, installReadFile(t, registry), claudeBefore.ID)

	if _, err := Install(InstallOptions{Source: source, Host: "codex", Scope: "project", Project: project, RegistryPath: registry, BinaryTarget: launcher, Force: true}); err != nil {
		t.Fatal(err)
	}
	secondDocument, err := LoadRegistry(registry)
	if err != nil {
		t.Fatal(err)
	}
	if len(secondDocument.Records) != 2 {
		t.Fatalf("second host install changed the registry to an unexpected record set: %+v", secondDocument.Records)
	}
	claudeAfter := installRecordByID(t, secondDocument, claudeBefore.ID)
	if !reflect.DeepEqual(claudeBefore, claudeAfter) {
		t.Fatalf("install of a second host changed the existing record: before=%+v after=%+v", claudeBefore, claudeAfter)
	}
	if secondDocument.Epoch <= firstDocument.Epoch {
		t.Fatalf("registry epoch did not advance monotonically: before=%d after=%d", firstDocument.Epoch, secondDocument.Epoch)
	}
	if got, err := PackageReceipt(claudeTarget.targetPath); err != nil || got.Digest != claudeReceipt.Digest {
		t.Fatalf("second install changed the existing runtime: before=%s after=%s err=%v", claudeReceipt.Digest, got.Digest, err)
	}
	if got := installRawRecordByID(t, installReadFile(t, registry), claudeBefore.ID); !bytes.Equal(got, claudeRawBeforeSecond) {
		t.Fatalf("second host install changed the original record bytes: before=%q after=%q", claudeRawBeforeSecond, got)
	}
	if !bytes.Equal(installReadFile(t, claudeTarget.hookConfig), claudeHook) || !bytes.Equal(installReadFile(t, claudeTarget.managedRulePath), claudeRule) {
		t.Fatal("second host transaction changed the first host configuration")
	}

	codexID := ""
	for _, record := range secondDocument.Records {
		if record.Host == "codex" {
			codexID = record.ID
			if record.Generation == 0 || record.Lease == "" || record.Token == "" {
				t.Fatalf("new record lacks monotonic transaction identity: %+v", record)
			}
		}
	}
	if codexID == "" {
		t.Fatal("second host record was not written by the install owner")
	}
	if _, err := Uninstall(UninstallOptions{Host: "codex", Scope: "project", Project: project, RegistryPath: registry}); err != nil {
		t.Fatal(err)
	}
	thirdDocument, err := LoadRegistry(registry)
	if err != nil {
		t.Fatal(err)
	}
	if len(thirdDocument.Records) != 1 {
		t.Fatalf("uninstall did not remove only its own record: got=%d records=%+v", len(thirdDocument.Records), thirdDocument.Records)
	}
	if thirdDocument.Epoch <= secondDocument.Epoch {
		t.Fatalf("uninstall registry epoch regressed: before=%d after=%d", secondDocument.Epoch, thirdDocument.Epoch)
	}
	if got := installRawRecordByID(t, installReadFile(t, registry), claudeBefore.ID); !bytes.Equal(got, claudeRawBeforeSecond) {
		t.Fatalf("uninstall changed the unrelated record bytes: before=%q after=%q", claudeRawBeforeSecond, got)
	}
	if got := installRecordByID(t, thirdDocument, claudeBefore.ID); !reflect.DeepEqual(got, claudeBefore) {
		t.Fatalf("uninstall changed the unrelated record: before=%+v after=%+v", claudeBefore, got)
	}
	for _, record := range thirdDocument.Records {
		if record.ID == codexID {
			t.Fatal("uninstall retained its registry record")
		}
	}
}

func TestBootstrapReceiptBindsExactRegistryIdentity(t *testing.T) {
	t.Parallel()
	source := installFixtureSource(t)
	project := t.TempDir()
	registry := filepath.Join(t.TempDir(), "registry.json")
	launcher := filepath.Join(t.TempDir(), "stable", NativeBinaryName())
	targets, err := resolveInstallTarget("claude", "project", project)
	if err != nil {
		t.Fatal(err)
	}
	prepareInstalledRuntimeFixture(t, source, targets, launcher)
	installWriteFile(t, launcher, installReadFile(t, filepath.Join(source, "bin", NativeBinaryName())), 0o700)
	report, err := Install(InstallOptions{Source: source, Host: "claude", Scope: "project", Project: project, RegistryPath: registry, BinaryTarget: launcher, Bootstrap: true})
	if err != nil {
		t.Fatal(err)
	}
	document, err := LoadRegistry(registry)
	if err != nil || len(document.Records) != 1 {
		t.Fatalf("bootstrap registry is incomplete: doc=%+v err=%v", document, err)
	}
	var receipt struct {
		Operation     string           `json:"operation"`
		PackageDigest string           `json:"packageDigest"`
		VCSIdentity   string           `json:"vcsIdentity"`
		Records       []RegistryRecord `json:"records"`
		StateCreated  bool             `json:"stateCreated"`
	}
	if err := json.Unmarshal(installReadFile(t, report.BootstrapReceiptPath), &receipt); err != nil {
		t.Fatal(err)
	}
	if receipt.Operation != "bootstrap" || receipt.StateCreated || receipt.PackageDigest == "" || receipt.VCSIdentity == "" || len(receipt.Records) != 1 {
		t.Fatalf("bootstrap receipt omitted boundary identity: %+v", receipt)
	}
	if !reflect.DeepEqual(receipt.Records[0], document.Records[0]) {
		t.Fatalf("bootstrap receipt and registry record differ: receipt=%+v registry=%+v", receipt.Records[0], document.Records[0])
	}
	for key, value := range document.Records[0].CanonicalPaths {
		if value == "" || !filepath.IsAbs(value) || filepath.Clean(value) != vcs.CanonicalPath(value) {
			t.Fatalf("registry canonical identity is incomplete: %q=%q", key, value)
		}
	}
	if _, err := os.Stat(filepath.Join(project, ".gates")); !os.IsNotExist(err) {
		t.Fatalf("bootstrap created workflow state before start: %v", err)
	}
}

func TestAdmissionRejectsInvalidRecordsBeforeNamespaceWrites(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	packageRoot := installRepoRoot(t)
	cases := []struct {
		name   string
		record func(root string) RegistryRecord
		id     string
	}{
		{"incomplete", func(root string) RegistryRecord { return RegistryRecord{ID: "incomplete", Status: "active"} }, "incomplete"},
		{"conflicting canonical target", func(root string) RegistryRecord {
			record := installRecord("conflict", packageRoot, filepath.Join(root, "launcher", NativeBinaryName()), "project", "codex", root, "active")
			record.CanonicalPaths["target"] = vcs.CanonicalPath(filepath.Join(root, "other-package"))
			return record
		}, "conflict"},
		{"missing", func(root string) RegistryRecord {
			return installRecord("present", packageRoot, filepath.Join(root, "launcher", NativeBinaryName()), "project", "codex", root, "active")
		}, "missing"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			root := installGitProject(t)
			registry := filepath.Join(t.TempDir(), "registry.json")
			record := test.record(root)
			before := installWriteRegistry(t, registry, 7, record)
			if test.name == "missing" {
				test.id = "absent"
			}
			runID := "install-" + test.id
			_, err := admissionStartCurrent(root, packageRoot, registry, test.id, runID)
			if err == nil || !strings.Contains(err.Error(), "UNREGISTERED_INSTALL") {
				t.Fatalf("invalid admission was accepted: %v", err)
			}
			if got := installReadFile(t, registry); !bytes.Equal(got, before) {
				t.Fatalf("authoritative registry bytes changed on rejected admission: before=%q after=%q", before, got)
			}
			if _, err := os.Stat(admissionEngineDirectory(root, runID)); !os.IsNotExist(err) {
				t.Fatalf("rejected admission created a run directory: %v", err)
			}
			// 判据是“无业务命名空间残留”，不是“.gates 不存在”：Start 在
			// 准入校验前就持有内核 run 锁，.gates/run-locks/<run>.lock 是
			// 运行期工件（普通释放保留锁文件），不是命名空间状态。逐项枚
			// 举 .gates 下的残留，除该锁工件外的任何条目都说明被拒准入
			// 写入了业务命名空间。
			residue := installWorkflowNamespaceResidue(t, root)
			for _, entry := range residue {
				if entry != ".gates/run-locks" && entry != ".gates/run-locks/"+runID+".lock" {
					t.Fatalf("rejected admission created a workflow namespace entry %q (residue: %v)", entry, residue)
				}
			}
		})
	}
}

// installWorkflowNamespaceResidue 枚举 root/.gates 下的全部条目（相对
// root 的 slash 路径，含目录与文件，不含 .gates 自身）；.gates 不存在时
// 返回空。
func installWorkflowNamespaceResidue(t *testing.T, root string) []string {
	t.Helper()
	var residue []string
	namespaceRoot := filepath.Join(root, ".gates")
	err := filepath.WalkDir(namespaceRoot, func(path string, dirEntry fs.DirEntry, walkErr error) error {
		if os.IsNotExist(walkErr) {
			return nil
		}
		if walkErr != nil {
			return walkErr
		}
		if path == namespaceRoot {
			return nil
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		residue = append(residue, filepath.ToSlash(relative))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return residue
}

func TestWorkflowStateUsesNestedProjectBinding(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	source := copyPackageFixture(t)
	parent := t.TempDir()
	nested := filepath.Join(parent, "nested")
	installGitProjectAt(t, nested)
	testkit.ConfigureNativePaths(t, nested, "codex")
	registry := filepath.Join(t.TempDir(), "registry.json")
	launcher := filepath.Join(t.TempDir(), "launcher", NativeBinaryName())
	parentOptions := InstallOptions{Source: source, Host: "codex", Scope: "project", Project: parent, RegistryPath: registry, BinaryTarget: launcher, Force: true, SkipHooks: true}
	parentInstall, err := Install(parentOptions)
	if err != nil {
		t.Fatal(err)
	}
	parentOptions.Bootstrap = true
	if _, err = Install(parentOptions); err != nil {
		t.Fatal(err)
	}
	nestedOptions := InstallOptions{Source: source, Host: "codex", Scope: "project", Project: nested, RegistryPath: registry, BinaryTarget: launcher, Force: true, SkipHooks: true}
	nestedInstall, err := Install(nestedOptions)
	if err != nil {
		t.Fatal(err)
	}
	nestedOptions.Bootstrap = true
	if _, err = Install(nestedOptions); err != nil {
		t.Fatal(err)
	}
	document, err := LoadRegistry(registry)
	if err != nil {
		t.Fatal(err)
	}
	parentRecord := installRecordByID(t, document, parentInstall.Targets[0].RegistryRecordID)
	nestedRecord := installRecordByID(t, document, nestedInstall.Targets[0].RegistryRecordID)
	packageRoot := nestedRecord.Target
	if _, err := admissionStartCurrent(nested, parentRecord.Target, registry, parentRecord.ID, "install-parent"); err == nil || !strings.Contains(err.Error(), "UNREGISTERED_INSTALL") {
		t.Fatalf("less-specific project binding accepted: %v", err)
	}
	run, err := admissionStartCurrent(nested, packageRoot, registry, nestedRecord.ID, "install-nested")
	if err != nil {
		t.Fatal(err)
	}
	loaded := admissionCurrentRequest(t, nested, run.RunID)
	if loaded.InstalledTargetIdentity != nestedRecord.ID || loaded.AdmissionRoot != nested || loaded.AdmissionTarget != packageRoot || loaded.AdmissionGeneration != nestedRecord.Generation || loaded.AdmissionLease != nestedRecord.Lease || loaded.AdmissionToken != nestedRecord.Token {
		t.Fatalf("reloaded nested binding lost identity: %+v", loaded)
	}
}

func TestGlobalAdmissionUsesExistingProjectLocalRoots(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	source := copyPackageFixture(t)
	hostRoot := t.TempDir()
	t.Setenv("HOME", hostRoot)
	t.Setenv("USERPROFILE", hostRoot)
	project := installGitProject(t)
	testkit.ConfigureNativePaths(t, project, "codex")
	otherProject := t.TempDir()
	registry := filepath.Join(hostRoot, ".formal-gates", "registry.json")
	launcher := filepath.Join(hostRoot, ".local", "bin", NativeBinaryName())
	options := InstallOptions{Source: source, Host: "codex", Scope: "global", RegistryPath: registry, BinaryTarget: launcher, Force: true, SkipHooks: true}
	report, err := Install(options)
	if err != nil {
		t.Fatal(err)
	}
	options.Bootstrap = true
	if _, err = Install(options); err != nil {
		t.Fatal(err)
	}
	document, err := LoadRegistry(registry)
	if err != nil {
		t.Fatal(err)
	}
	global := installRecordByID(t, document, report.Targets[0].RegistryRecordID)
	packageRoot := global.Target
	resourceRoot := filepath.Join(hostRoot, ".formal-gates-resources")
	resourcesBefore, err := os.ReadDir(resourceRoot)
	if err != nil {
		t.Fatal(err)
	}
	run, err := admissionStartCurrent(project, packageRoot, registry, global.ID, "install-global")
	if err != nil {
		t.Fatal(err)
	}
	loaded := admissionCurrentRequest(t, project, run.RunID)
	if loaded.InstalledTargetIdentity != global.ID || loaded.AdmissionRoot != project || loaded.AdmissionTarget != packageRoot || loaded.AdmissionGeneration != global.Generation || loaded.AdmissionLease != global.Lease || loaded.AdmissionToken != global.Token {
		t.Fatalf("global admission lost project binding: %+v", loaded)
	}

	if _, err := os.Stat(filepath.Join(hostRoot, ".gates")); !os.IsNotExist(err) {
		t.Fatalf("global host namespace received project state: %v", err)
	}
	resourcesAfter, err := os.ReadDir(resourceRoot)
	if err != nil || fmt.Sprint(resourcesAfter) != fmt.Sprint(resourcesBefore) {
		t.Fatalf("run changed host installation resources: before=%v after=%v err=%v", resourcesBefore, resourcesAfter, err)
	}
	if _, err := os.Stat(filepath.Join(otherProject, ".gates")); !os.IsNotExist(err) {
		t.Fatalf("unrelated project namespace was modified: %v", err)
	}
}

func TestUnsupportedRunHasNoCurrentWriterFallback(t *testing.T) {
	t.Parallel()
	root := installGitProject(t)
	runID := "unsupported-run"
	statePath := filepath.Join(root, ".gates", "tmp", runID, "state.json")
	raw := []byte(`{"runId":"unsupported-run","status":"ACTIVE"}`)
	installWriteFile(t, statePath, raw, 0600)
	if _, err := validateDependencies().Open(root, runID); err == nil {
		t.Fatal("unsupported raw run opened a current writer")
	}
	if got := installReadFile(t, statePath); !bytes.Equal(got, raw) {
		t.Fatal("unsupported state changed")
	}
	if _, err := os.Stat(admissionEngineDirectory(root, runID)); !os.IsNotExist(err) {
		t.Fatalf("fallback created current authority: %v", err)
	}
}

func TestInstallAndUninstallUseTheSameLockOwner(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	source := installFixtureSource(t)
	project := t.TempDir()
	registry := filepath.Join(t.TempDir(), "registry.json")
	launcher := filepath.Join(t.TempDir(), "launcher", NativeBinaryName())
	lockPath := installLockPath(registry)
	unlock, err := acquireInstallLock(registry)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Install(InstallOptions{Source: source, Host: "claude", Scope: "project", Project: project, RegistryPath: registry, BinaryTarget: launcher, Force: true}); err == nil || !strings.Contains(err.Error(), "lock is held") {
		t.Fatalf("install did not use the shared lock: %v", err)
	}
	if _, err := Uninstall(UninstallOptions{Host: "claude", Scope: "project", Project: project, RegistryPath: registry}); err == nil || !strings.Contains(err.Error(), "lock is held") {
		t.Fatalf("uninstall did not use the shared lock: %v", err)
	}
	unlock()
	// 普通释放保留文件，并允许再次获取内核锁。
	if info, statErr := os.Lstat(lockPath); statErr == nil && !info.Mode().IsRegular() {
		t.Fatalf("install lock artifact is not a regular file: %s", lockPath)
	}
	if relock, relockErr := acquireInstallLock(registry); relockErr != nil {
		t.Fatalf("released install lock is still held: %v", relockErr)
	} else {
		relock()
	}
	if _, err := Install(InstallOptions{Source: source, Host: "claude", Scope: "project", Project: project, RegistryPath: registry, BinaryTarget: launcher, Force: true}); err != nil {
		t.Fatal(err)
	}
	targets, err := resolveInstallTarget("claude", "project", project)
	if err != nil {
		t.Fatal(err)
	}
	beforeReceipt, err := PackageReceipt(targets.targetPath)
	if err != nil {
		t.Fatal(err)
	}
	registryBefore := installReadFile(t, registry)
	unlock, err = acquireInstallLock(registry)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Uninstall(UninstallOptions{Host: "claude", Scope: "project", Project: project, RegistryPath: registry}); err == nil || !strings.Contains(err.Error(), "lock is held") {
		t.Fatalf("installed uninstall did not honor the shared lock: %v", err)
	}
	unlock()
	if got, err := PackageReceipt(targets.targetPath); err != nil || got.Digest != beforeReceipt.Digest || !bytes.Equal(installReadFile(t, registry), registryBefore) {
		t.Fatalf("busy uninstall changed transaction identity: digest=%s err=%v", got.Digest, err)
	}
	if _, err := Uninstall(UninstallOptions{Host: "claude", Scope: "project", Project: project, RegistryPath: registry}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{lockPath, registryLockPath(registry)} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("completed final uninstall retained its lock path: %s (%v)", path, err)
		}
	}
	// A new maintenance request can establish a fresh canonical lock path.
	if relock, relockErr := acquireInstallLock(registry); relockErr != nil {
		t.Fatalf("completed uninstall left the shared lock held: %v", relockErr)
	} else {
		relock()
	}
}

func TestInstallFaultsRestoreRegistryIdentityAndCleanup(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	faults := []struct {
		name  string
		phase string
	}{
		{"journal-boundary", "intent"},
		{"intent", "intent"},
		{"registry", "intent"},
		{"prepared", "prepared"},
		{"switched", "switched"},
		{"post-switch-smoke", "switched"},
		{"pointer", "smoke-passed"},
		{"hook", "smoke-passed"},
		{"managed-rule", "smoke-passed"},
		{"registry-commit", "smoke-passed"},
		{"copy-component:prompts", "intent"},
		{"verify-stage:installed-target", "switched"},
	}
	for _, fault := range faults {
		t.Run(fault.name, func(t *testing.T) {
			source := installFixtureSource(t)
			project := t.TempDir()
			registry := filepath.Join(t.TempDir(), "registry.json")
			launcher := filepath.Join(t.TempDir(), "launcher", NativeBinaryName())
			registryBefore := installWriteRegistry(t, registry, 4)
			targets, err := resolveInstallTarget("claude", "project", project)
			if err != nil {
				t.Fatal(err)
			}
			installWriteFile(t, filepath.Join(targets.targetPath, "old.txt"), []byte("old runtime\n"), 0o600)
			installWriteFile(t, targets.hookConfig, []byte(`{"hooks":{"External":[{"command":"keep"}]}}`+"\n"), 0o600)
			installWriteFile(t, targets.managedRulePath, []byte("external rule\n"), 0o600)
			installWriteFile(t, launcher, []byte("old launcher\n"), 0o700)
			t.Setenv("FORMAL_GATES_INSTALL_FAULT", fault.name)
			_, err = Install(InstallOptions{Source: source, Host: "claude", Scope: "project", Project: project, RegistryPath: registry, BinaryTarget: launcher, Force: true})
			if err == nil || !strings.Contains(err.Error(), "deterministic install fault") {
				t.Fatalf("fault %q did not stop installation: %v", fault.name, err)
			}
			if got := installReadFile(t, filepath.Join(targets.targetPath, "old.txt")); string(got) != "old runtime\n" || string(installReadFile(t, targets.hookConfig)) != `{"hooks":{"External":[{"command":"keep"}]}}`+"\n" || string(installReadFile(t, targets.managedRulePath)) != "external rule\n" || string(installReadFile(t, launcher)) != "old launcher\n" {
				t.Fatal("install fault did not restore old runtime/configuration identity")
			}
			if got := installReadFile(t, registry); !bytes.Equal(got, registryBefore) {
				t.Fatalf("install fault changed authoritative registry: before=%q after=%q", registryBefore, got)
			}
			var receipt installRecoveryReceipt
			if err := json.Unmarshal(installReadFile(t, installOuterJournalPath(registry)+".failure.json"), &receipt); err != nil {
				t.Fatal(err)
			}
			if receipt.Operation != "install" || receipt.Target != registry || receipt.Phase != fault.phase {
				t.Fatalf("recovery receipt does not identify the interrupted operation: fault=%s receipt=%+v", fault.name, receipt)
			}
			expectedFact := "deterministic install fault injected at " + fault.name
			if receipt.ObservedFact != expectedFact || receipt.Reconcile != "restore all target, release, binary, hook, hook-state, managed-rule and registry snapshots" {
				t.Fatalf("recovery receipt does not bind observation and reconciliation: fault=%s receipt=%+v", fault.name, receipt)
			}
			if observedAt, err := time.Parse(time.RFC3339Nano, receipt.ObservedAt); err != nil || observedAt.IsZero() {
				t.Fatalf("recovery receipt has invalid observation timestamp %q: %v", receipt.ObservedAt, err)
			}
			if !receipt.Recovered || receipt.Outcome != "ROLLED_BACK" || receipt.VCSIdentity == "" || receipt.PackageDigest == "" || receipt.InstalledTarget == "" || receipt.Generation == 0 || receipt.Lease == "" || receipt.Token == "" || receipt.RecoveryReceipt == "" || receipt.StableDigest == "" {
				t.Fatalf("recovery identity is incomplete: %+v", receipt)
			}
			installAssertNoTransactionArtifacts(t, registry, targets.targetPath)
		})
	}
}

func TestMalformedHookRestoresRegistryAndRecoveryEvidence(t *testing.T) {
	t.Parallel()
	source := installFixtureSource(t)
	project := t.TempDir()
	registry := filepath.Join(t.TempDir(), "registry.json")
	launcher := filepath.Join(t.TempDir(), "launcher", NativeBinaryName())
	registryBefore := installWriteRegistry(t, registry, 5)
	targets, err := resolveInstallTarget("claude", "project", project)
	if err != nil {
		t.Fatal(err)
	}
	hookBefore := []byte("{malformed hook\n")
	ruleBefore := []byte("external rule\n")
	installWriteFile(t, filepath.Join(targets.targetPath, "old.txt"), []byte("old runtime\n"), 0o600)
	installWriteFile(t, targets.hookConfig, hookBefore, 0o600)
	installWriteFile(t, targets.managedRulePath, ruleBefore, 0o600)
	installWriteFile(t, launcher, []byte("old launcher\n"), 0o700)
	if _, err := Install(InstallOptions{Source: source, Host: "claude", Scope: "project", Project: project, RegistryPath: registry, BinaryTarget: launcher, Force: true}); err == nil || !strings.Contains(strings.ToLower(err.Error()), "json") {
		t.Fatalf("malformed hook did not stop install: %v", err)
	}
	if string(installReadFile(t, filepath.Join(targets.targetPath, "old.txt"))) != "old runtime\n" || !bytes.Equal(installReadFile(t, targets.hookConfig), hookBefore) || !bytes.Equal(installReadFile(t, targets.managedRulePath), ruleBefore) || !bytes.Equal(installReadFile(t, registry), registryBefore) || string(installReadFile(t, launcher)) != "old launcher\n" {
		t.Fatal("malformed hook rollback did not preserve all authoritative bytes")
	}
	var receipt installRecoveryReceipt
	if err := json.Unmarshal(installReadFile(t, installOuterJournalPath(registry)+".failure.json"), &receipt); err != nil {
		t.Fatal(err)
	}
	if receipt.Phase != "prepared" || !receipt.Recovered || receipt.Outcome != "ROLLED_BACK" || receipt.VCSIdentity == "" || receipt.PackageDigest == "" || receipt.Generation == 0 || receipt.Lease == "" || receipt.Token == "" || receipt.StableDigest == "" || receipt.RecoveryReceipt == "" {
		t.Fatalf("malformed-hook recovery evidence is incomplete: %+v", receipt)
	}
	installAssertNoTransactionArtifacts(t, registry, targets.targetPath)
}

func TestUninstallFaultsReconcileAndPreserveExternalContent(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Run("install post-switch smoke recovery", func(t *testing.T) {
		source := installFixtureSource(t)
		project := t.TempDir()
		registry := filepath.Join(t.TempDir(), "registry.json")
		launcher := filepath.Join(t.TempDir(), "launcher", NativeBinaryName())
		registryBefore := installWriteRegistry(t, registry, 2)
		targets, err := resolveInstallTarget("claude", "project", project)
		if err != nil {
			t.Fatal(err)
		}
		installWriteFile(t, filepath.Join(targets.targetPath, "stable.txt"), []byte("stable\n"), 0o600)
		installWriteFile(t, launcher, []byte("stable launcher\n"), 0o700)
		t.Setenv("FORMAL_GATES_INSTALL_FAULT", "post-switch-smoke")
		if _, err := Install(InstallOptions{Source: source, Host: "claude", Scope: "project", Project: project, RegistryPath: registry, BinaryTarget: launcher, Force: true}); err == nil {
			t.Fatal("post-switch smoke fault unexpectedly succeeded")
		}
		if string(installReadFile(t, filepath.Join(targets.targetPath, "stable.txt"))) != "stable\n" || string(installReadFile(t, launcher)) != "stable launcher\n" || !bytes.Equal(installReadFile(t, registry), registryBefore) {
			t.Fatal("post-switch smoke recovery did not preserve the stable identity")
		}
		var receipt installRecoveryReceipt
		if err := json.Unmarshal(installReadFile(t, installOuterJournalPath(registry)+".failure.json"), &receipt); err != nil {
			t.Fatal(err)
		}
		if receipt.Operation != "install" || receipt.Phase != "switched" || !receipt.Recovered || receipt.Outcome != "ROLLED_BACK" || receipt.RecoveryReceipt == "" || receipt.StableDigest == "" {
			t.Fatalf("post-switch install recovery evidence is incomplete: %+v", receipt)
		}
		installAssertNoTransactionArtifacts(t, registry, targets.targetPath)
	})

	for _, fault := range []string{"intent", "switched", "post-switch-smoke", "managed-rule", "hook"} {
		t.Run("uninstall "+fault, func(t *testing.T) {
			source := installFixtureSource(t)
			project := t.TempDir()
			registry := filepath.Join(t.TempDir(), "registry.json")
			launcher := filepath.Join(t.TempDir(), "launcher", NativeBinaryName())
			targets, err := resolveInstallTarget("claude", "project", project)
			if err != nil {
				t.Fatal(err)
			}
			externalHook := []byte(`{"hooks":{"External":[{"command":"keep"}]}}` + "\n")
			externalRule := []byte("external rule\n")
			installWriteFile(t, targets.hookConfig, externalHook, 0o600)
			installWriteFile(t, targets.managedRulePath, externalRule, 0o600)
			if _, err := Install(InstallOptions{Source: source, Host: "claude", Scope: "project", Project: project, RegistryPath: registry, BinaryTarget: launcher, Force: true}); err != nil {
				t.Fatal(err)
			}
			registryBefore := installReadFile(t, registry)
			hookBefore := installReadFile(t, targets.hookConfig)
			ruleBefore := installReadFile(t, targets.managedRulePath)
			t.Setenv("FORMAL_GATES_INSTALL_FAULT", fault)
			if _, err := Uninstall(UninstallOptions{Host: "claude", Scope: "project", Project: project, RegistryPath: registry}); err == nil || !strings.Contains(err.Error(), "deterministic install fault") {
				t.Fatalf("uninstall fault %q did not stop the transaction: %v", fault, err)
			}
			if _, err := os.Stat(filepath.Join(targets.targetPath, "README.md")); err != nil {
				t.Fatalf("uninstall rollback did not restore runtime: %v", err)
			}
			if !bytes.Equal(installReadFile(t, targets.hookConfig), hookBefore) || !bytes.Equal(installReadFile(t, targets.managedRulePath), ruleBefore) || !bytes.Equal(installReadFile(t, registry), registryBefore) {
				t.Fatal("uninstall rollback did not preserve external/configuration bytes")
			}
			var receipt installRecoveryReceipt
			if err := json.Unmarshal(installReadFile(t, installOuterJournalPath(registry)+".failure.json"), &receipt); err != nil {
				t.Fatal(err)
			}
			if receipt.Operation != "uninstall" || !receipt.Recovered || receipt.Outcome != "ROLLED_BACK" || receipt.Generation == 0 || receipt.Lease == "" || receipt.Token == "" || receipt.RecoveryReceipt == "" || receipt.StableDigest == "" {
				t.Fatalf("uninstall recovery evidence is incomplete: %+v", receipt)
			}
			installAssertNoTransactionArtifacts(t, registry, targets.targetPath)
		})
	}
}

func TestSupportedRestartReconcilesCrashJournalAutomatically(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	source := installFixtureSource(t)
	project := t.TempDir()
	root := t.TempDir()
	target := filepath.Join(project, ".claude", "skills", "formal-gates")
	registry := filepath.Join(root, "registry.json")
	launcher := filepath.Join(root, "launcher", NativeBinaryName())
	registryBefore := installWriteRegistry(t, registry, 3)
	installWriteFile(t, filepath.Join(target, "stable.txt"), []byte("stable\n"), 0o600)
	installWriteFile(t, registry, registryBefore, 0o600)
	transactionRoot := filepath.Join(root, "crashed-transaction")
	tree, err := snapshotInstallTree(target, filepath.Join(transactionRoot, "target.before"))
	if err != nil {
		t.Fatal(err)
	}
	registrySnapshot, err := snapshotOuterFile(registry, filepath.Join(transactionRoot, "registry.before"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(target); err != nil {
		t.Fatal(err)
	}
	installWriteFile(t, filepath.Join(target, "candidate.txt"), []byte("candidate\n"), 0o600)
	staged := filepath.Join(project, ".formal-gates-stage-crashed")
	installWriteFile(t, staged, []byte("staged\n"), 0o600)
	installWriteFile(t, registry, []byte(`{"schemaVersion":1,"epoch":4,"records":[]}`+"\n"), 0o600)
	journalPath := installOuterJournalPath(registry)
	journal := outerInstallJournal{
		Operation: "install", RegistryPath: registry, TransactionRoot: transactionRoot, Phase: "switched",
		CreatedAt: time.Now().UTC().Format(time.RFC3339Nano), Registry: registrySnapshot,
		Targets: []outerTargetSnapshot{{TargetPath: target, Tree: outerTreeFromBackup(tree)}},
		Staged:  []string{staged}, Generation: 9, Lease: "lease-crashed", Token: "token-crashed",
	}
	if err := writeJSONAtomically(journalPath, journal); err != nil {
		t.Fatal(err)
	}
	installWriteFile(t, installLockPath(registry), []byte("pid=999999999\n"), 0o600)
	t.Setenv("FORMAL_GATES_INSTALL_FAULT", "intent")
	if _, err := Install(InstallOptions{Source: source, Host: "claude", Scope: "project", Project: project, RegistryPath: registry, BinaryTarget: launcher, Force: true}); err == nil || !strings.Contains(err.Error(), "deterministic install fault") {
		t.Fatalf("supported restart did not reach the new transaction after reconcile: %v", err)
	}
	if string(installReadFile(t, filepath.Join(target, "stable.txt"))) != "stable\n" || !bytes.Equal(installReadFile(t, registry), registryBefore) {
		t.Fatal("automatic restart reconcile did not restore stable bytes")
	}
	var recovered installRecoveryReceipt
	if err := json.Unmarshal(installReadFile(t, journalPath+".receipt.json"), &recovered); err != nil {
		t.Fatal(err)
	}
	if !recovered.Recovered || recovered.Outcome != "RECOVERED" || recovered.Phase != "switched" || recovered.Generation != journal.Generation || recovered.Lease != journal.Lease || recovered.Token != journal.Token || recovered.StableDigest == "" {
		t.Fatalf("automatic reconcile receipt is incomplete: %+v", recovered)
	}
	if _, err := os.Stat(staged); !os.IsNotExist(err) {
		t.Fatalf("crashed staged path remains after supported restart: %v", err)
	}
	installAssertNoTransactionArtifacts(t, registry, target)
}

func TestReleaseRollbackRestoresAllOuterIdentity(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	source := installFixtureSource(t)
	root := t.TempDir()
	project := filepath.Join(root, "project")
	release := filepath.Join(root, "release")
	launcher := filepath.Join(root, "stable", NativeBinaryName())
	registry := filepath.Join(root, "registry", "registry.json")
	targets, err := resolveInstallTarget("claude", "project", project)
	if err != nil {
		t.Fatal(err)
	}
	registryBefore := installWriteRegistry(t, registry, 6)
	installWriteFile(t, filepath.Join(release, "old-release.txt"), []byte("old release\n"), 0o600)
	installWriteFile(t, launcher, []byte("old launcher\n"), 0o700)
	installWriteFile(t, filepath.Join(targets.targetPath, "old.txt"), []byte("old runtime\n"), 0o600)
	hookBefore := []byte(`{"hooks":{"External":[{"command":"keep"}]}}` + "\n")
	ruleBefore := []byte("external rule\n")
	installWriteFile(t, targets.hookConfig, hookBefore, 0o600)
	installWriteFile(t, targets.managedRulePath, ruleBefore, 0o600)
	t.Setenv("FORMAL_GATES_INSTALL_FAULT", "registry-commit")
	if _, err := Install(InstallOptions{Source: source, Host: "claude", Scope: "project", Project: project, ReleaseRoot: release, BinaryTarget: launcher, RegistryPath: registry, Force: true}); err == nil || !strings.Contains(err.Error(), "deterministic install fault") {
		t.Fatalf("release transaction did not fail at registry commit: %v", err)
	}
	if string(installReadFile(t, filepath.Join(release, "old-release.txt"))) != "old release\n" || string(installReadFile(t, launcher)) != "old launcher\n" || string(installReadFile(t, filepath.Join(targets.targetPath, "old.txt"))) != "old runtime\n" || !bytes.Equal(installReadFile(t, targets.hookConfig), hookBefore) || !bytes.Equal(installReadFile(t, targets.managedRulePath), ruleBefore) || !bytes.Equal(installReadFile(t, registry), registryBefore) {
		t.Fatal("release rollback did not restore the complete outer identity")
	}
	if _, err := os.Stat(filepath.Join(release, "old-release.txt")); err != nil {
		t.Fatalf("pre-existing release was not restored: %v", err)
	}
	for _, candidatePath := range []string{"SKILL.md", "README.md", "README_EN.md", "formal-gates.manifest.json", "bin", "agents", "prompts", "gates", "references", "definitions"} {
		if _, err := os.Stat(filepath.Join(release, candidatePath)); !os.IsNotExist(err) {
			t.Fatalf("candidate release content remained at %s: %v", candidatePath, err)
		}
	}
	var receipt installRecoveryReceipt
	if err := json.Unmarshal(installReadFile(t, installOuterJournalPath(registry)+".failure.json"), &receipt); err != nil {
		t.Fatal(err)
	}
	if receipt.Phase != "smoke-passed" || !receipt.Recovered || receipt.Outcome != "ROLLED_BACK" || receipt.VCSIdentity == "" || receipt.PackageDigest == "" || receipt.Generation == 0 || receipt.Lease == "" || receipt.Token == "" || receipt.StableDigest == "" || receipt.RecoveryReceipt == "" {
		t.Fatalf("release rollback receipt is incomplete: %+v", receipt)
	}
	installAssertNoTransactionArtifacts(t, registry, targets.targetPath)
}

func TestManifestRejectsBeforeAnyTargetOrReceiptWrite(t *testing.T) {
	t.Parallel()
	source := installFixtureSource(t)
	installWriteFile(t, filepath.Join(source, "formal-gates.manifest.json"), []byte("{invalid manifest\n"), 0o600)
	project := t.TempDir()
	registry := filepath.Join(t.TempDir(), "registry.json")
	launcher := filepath.Join(t.TempDir(), "launcher", NativeBinaryName())
	registryBefore := installWriteRegistry(t, registry, 8)
	targets, err := resolveInstallTarget("claude", "project", project)
	if err != nil {
		t.Fatal(err)
	}
	installWriteFile(t, filepath.Join(targets.targetPath, "old.txt"), []byte("old\n"), 0o600)
	installWriteFile(t, launcher, []byte("old launcher\n"), 0o700)
	hookBefore := []byte(`{"hooks":{"External":[{"command":"keep"}]}}` + "\n")
	ruleBefore := []byte("external rule\n")
	installWriteFile(t, targets.hookConfig, hookBefore, 0o600)
	installWriteFile(t, targets.managedRulePath, ruleBefore, 0o600)
	receiptPath := registry + ".install.json"
	receiptBefore := []byte("old receipt\n")
	installWriteFile(t, receiptPath, receiptBefore, 0o600)
	if _, err := Install(InstallOptions{Source: source, Host: "claude", Scope: "project", Project: project, RegistryPath: registry, BinaryTarget: launcher, Force: true}); err == nil || !strings.Contains(strings.ToLower(err.Error()), "manifest") {
		t.Fatalf("invalid manifest was accepted: %v", err)
	}
	if string(installReadFile(t, filepath.Join(targets.targetPath, "old.txt"))) != "old\n" || string(installReadFile(t, launcher)) != "old launcher\n" || !bytes.Equal(installReadFile(t, targets.hookConfig), hookBefore) || !bytes.Equal(installReadFile(t, targets.managedRulePath), ruleBefore) || !bytes.Equal(installReadFile(t, registry), registryBefore) || !bytes.Equal(installReadFile(t, receiptPath), receiptBefore) {
		t.Fatal("manifest rejection changed an existing install namespace")
	}
	installAssertNoTransactionArtifacts(t, registry, targets.targetPath)
}

func TestRelativeReleaseOverlapRejectsWithoutNamespaceWrites(t *testing.T) {
	source := installFixtureSource(t)
	releaseInsideSource := filepath.Join(source, "nested-release")
	workingDirectory := t.TempDir()
	useTestWorkingDirectory(t, workingDirectory)
	relativeRelease, err := filepath.Rel(workingDirectory, releaseInsideSource)
	if err != nil {
		t.Fatal(err)
	}
	project := t.TempDir()
	registry := filepath.Join(t.TempDir(), "registry.json")
	launcher := filepath.Join(t.TempDir(), "launcher", NativeBinaryName())
	registryBefore := installWriteRegistry(t, registry, 9)
	targets, err := resolveInstallTarget("claude", "project", project)
	if err != nil {
		t.Fatal(err)
	}
	installWriteFile(t, filepath.Join(targets.targetPath, "old.txt"), []byte("old\n"), 0o600)
	installWriteFile(t, launcher, []byte("old launcher\n"), 0o700)
	if _, err := Install(InstallOptions{Source: source, Host: "claude", Scope: "project", Project: project, ReleaseRoot: relativeRelease, BinaryTarget: launcher, RegistryPath: registry, Force: true}); err == nil || !strings.Contains(err.Error(), "overlaps release root") {
		t.Fatalf("relative source/release overlap was accepted: %v", err)
	}
	if _, err := os.Stat(releaseInsideSource); !os.IsNotExist(err) {
		t.Fatalf("overlap rejection wrote inside source: %v", err)
	}
	if string(installReadFile(t, filepath.Join(targets.targetPath, "old.txt"))) != "old\n" || string(installReadFile(t, launcher)) != "old launcher\n" || !bytes.Equal(installReadFile(t, registry), registryBefore) {
		t.Fatal("overlap rejection changed target or registry namespace")
	}
	installAssertNoTransactionArtifacts(t, registry, targets.targetPath)
}

func installCreateSourceArchive(t *testing.T, path string) {
	t.Helper()
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	archive := zip.NewWriter(file)
	entries := map[string]string{
		"formal-gates-install/SKILL.md":                   "skill\n",
		"formal-gates-install/README.md":                  "readme\n",
		"formal-gates-install/README_EN.md":               "readme\n",
		"formal-gates-install/formal-gates.manifest.json": hostTargetTestManifest,
		"formal-gates-install/agents/agent.md":            "agent\n",
		"formal-gates-install/prompts/action.md":          "prompt\n",
		"formal-gates-install/gates/gate.md":              "gate\n",
		"formal-gates-install/references/reference.md":    "reference\n",
	}
	for name, content := range entries {
		writer, err := archive.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestBootstrapWrappersUseVerifiedReleaseOwner(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("wrapper fixture is for supported Unix release platforms")
	}
	arch := runtime.GOARCH
	osName := runtime.GOOS
	if osName == "darwin" {
		osName = "macos"
	}
	suffix := osName + "-" + arch
	if suffix != "macos-arm64" && suffix != "macos-amd64" && suffix != "linux-amd64" {
		t.Skip("unsupported release platform")
	}
	root := installRepoRoot(t)
	script := filepath.Join(root, "install.command")
	help := installRun(t, root, "bash", script, "--help")
	for _, flag := range []string{"--version", "--host", "--scope", "--project", "--force", "--skip-hooks"} {
		if !strings.Contains(help, flag) {
			t.Fatalf("wrapper help omits %s: %s", flag, help)
		}
	}
	fixture := t.TempDir()
	sourceZip := filepath.Join(fixture, "source.zip")
	installCreateSourceArchive(t, sourceZip)
	binaryAsset := filepath.Join(fixture, "formal-gates-"+suffix)
	logPath := filepath.Join(fixture, "owner.log")
	installWriteFile(t, binaryAsset, []byte(`#!/bin/sh
set -eu
if [ "$1" = install ] && [ "${2:-}" = --print-launcher ]; then
  [ "$3" = --host ] && [ "$4" = codex ] && [ "$5" = --scope ] &&
    [ "$6" = project ] && [ "$7" = --project ] && [ -d "$8" ] || exit 1
  printf '%s\n' "$INSTALL_TEST_LAUNCHER"
  exit 0
fi
printf '%s %s\n' "$0" "$*" >> "$INSTALL_OWNER_LOG"
if [ "${INSTALL_OWNER_PENDING:-}" = true ]; then
  case " $* " in *" --upgrade-runs "*) ;; *) exit 1;; esac
  printf '{\n  "boundary": "USER_CONTROL_REQUIRED",\n  "installationCandidate": 1\n}\n'
  exit 0
fi
if [ "$1" = install ] && [ "${2:-}" != --bootstrap ]; then
  previous=""
  target=""
  for argument in "$@"; do
    if [ "$previous" = --binary-target ]; then target="$argument"; fi
    previous="$argument"
  done
  [ "$target" = "$INSTALL_TEST_LAUNCHER" ] || exit 1
  mkdir -p "$(dirname "$target")"
  if [ "$0" != "$target" ]; then
    cp "$0" "$target"
    chmod +x "$target"
  fi
fi
`), 0o700)
	canary := filepath.Join(fixture, "portable-canary-"+suffix+".json")
	checksums := filepath.Join(fixture, "SHA256SUMS-"+suffix+".txt")
	installWriteFile(t, canary, []byte("{}\n"), 0o600)
	installWriteFile(t, checksums, []byte("fixture\n"), 0o600)
	binDir := filepath.Join(fixture, "bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	curl := filepath.Join(binDir, "curl")
	sha256sum := filepath.Join(binDir, "sha256sum")
	installWriteFile(t, curl, []byte(`#!/bin/sh
set -eu
output=""
url=""
while [ "$#" -gt 0 ]; do
  if [ "$1" = "-o" ]; then output="$2"; shift 2; else url="$1"; shift; fi
done
case "$url" in
  *zipball*) cp "$INSTALL_SOURCE_ZIP" "$output" ;;
  *portable-canary*) cp "$INSTALL_CANARY" "$output" ;;
  *SHA256SUMS*) cp "$INSTALL_CHECKSUMS" "$output" ;;
  *formal-gates-*) cp "$INSTALL_BINARY" "$output" ;;
  *) exit 1 ;;
esac
`), 0o700)
	installWriteFile(t, sha256sum, []byte("#!/bin/sh\n[ \"$1\" = \"-c\" ]\n"), 0o700)
	home := filepath.Join(fixture, "home")
	launcher := filepath.Join(home, "resolved-bin", "formal-gates")
	project := filepath.Join(fixture, "project")
	if err := os.MkdirAll(project, 0o700); err != nil {
		t.Fatal(err)
	}
	command := exec.Command("bash", script, "--host", "codex", "--scope", "project", "--project", project, "--force", "--skip-hooks")
	command.Dir = root
	command.Env = append(os.Environ(),
		"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"HOME="+home, "USERPROFILE="+home, "FORMAL_GATES_VERSION=vinstall",
		"INSTALL_SOURCE_ZIP="+sourceZip, "INSTALL_BINARY="+binaryAsset, "INSTALL_CANARY="+canary,
		"INSTALL_CHECKSUMS="+checksums, "INSTALL_OWNER_LOG="+logPath, "INSTALL_TEST_LAUNCHER="+launcher,
	)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("bootstrap wrapper failed: %v\n%s", err, output)
	}
	lines := strings.Split(strings.TrimSpace(string(installReadFile(t, logPath))), "\n")
	if len(lines) != 1 {
		t.Fatalf("wrapper did not call the install owner exactly once: %q", lines)
	}
	release := filepath.Join(home, ".formal-gates", "releases", "install-"+suffix)
	if info, err := os.Lstat(launcher); err != nil || info.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("wrapper did not leave a regular stable launcher: info=%+v err=%v", info, err)
	}
	if !strings.Contains(lines[0], "install --source") || !strings.Contains(lines[0], "--release-root "+release) || !strings.Contains(lines[0], "--binary-target "+launcher) || !strings.Contains(lines[0], "--host codex --scope project --project "+project+" --force --skip-hooks") {
		t.Fatalf("install arguments were not forwarded to the stable owner: %q", lines[0])
	}
	if !strings.HasPrefix(lines[0], launcher+" ") || strings.Contains(lines[0], "--candidate-binary") {
		t.Fatalf("first install was not executed by the stable launcher: %q", lines[0])
	}
	oldStable := []byte("#!/bin/sh\nset -eu\nprintf 'old %s %s\\n' \"$0\" \"$*\" >> \"$INSTALL_OWNER_LOG\"\n")
	installWriteFile(t, launcher, oldStable, 0o700)
	upgrade := exec.Command("bash", script, "--host", "codex", "--scope", "project", "--project", project, "--force", "--skip-hooks")
	upgrade.Dir = root
	upgrade.Env = append(os.Environ(),
		"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"HOME="+home, "USERPROFILE="+home, "FORMAL_GATES_VERSION=vinstall-upgrade",
		"INSTALL_SOURCE_ZIP="+sourceZip, "INSTALL_BINARY="+binaryAsset, "INSTALL_CANARY="+canary,
		"INSTALL_CHECKSUMS="+checksums, "INSTALL_OWNER_LOG="+logPath, "INSTALL_TEST_LAUNCHER="+launcher,
	)
	reject := exec.Command("bash", script, "--host", "codex", "--scope", "project", "--project", project, "--skip-hooks")
	reject.Dir, reject.Env = upgrade.Dir, upgrade.Env
	beforeCalls := installReadFile(t, logPath)
	if output, err := reject.CombinedOutput(); err == nil || !strings.Contains(string(output), "re-run with --force to upgrade") {
		t.Fatalf("different stable release was not rejected before installation: %v\n%s", err, output)
	}
	if !bytes.Equal(installReadFile(t, launcher), oldStable) || !bytes.Equal(installReadFile(t, logPath), beforeCalls) {
		t.Fatal("unforced release upgrade changed stable bytes or invoked a native owner")
	}
	if output, err := upgrade.CombinedOutput(); err != nil {
		t.Fatalf("stable upgrade wrapper failed: %v\n%s", err, output)
	}
	lines = strings.Split(strings.TrimSpace(string(installReadFile(t, logPath))), "\n")
	if len(lines) != 2 || strings.HasPrefix(lines[1], "old ") || strings.HasPrefix(lines[1], launcher+" ") || !strings.HasSuffix(strings.SplitN(lines[1], " install ", 2)[0], "/source/formal-gates-install/bin/formal-gates") {
		t.Fatalf("upgrade did not use only the verified release owner: %q", lines)
	}
	if got := installReadFile(t, launcher); !bytes.Equal(got, installReadFile(t, binaryAsset)) {
		t.Fatalf("native owner did not publish candidate launcher: %q", got)
	}
	newTarget := exec.Command("bash", script, "--host", "codex", "--scope", "project", "--project", t.TempDir(), "--skip-hooks")
	newTarget.Dir, newTarget.Env = upgrade.Dir, upgrade.Env
	if output, err := newTarget.CombinedOutput(); err != nil {
		t.Fatalf("matching stable release could not install a new target without force: %v\n%s", err, output)
	}
	lines = strings.Split(strings.TrimSpace(string(installReadFile(t, logPath))), "\n")
	if len(lines) != 3 || !strings.HasPrefix(lines[2], launcher+" ") {
		t.Fatalf("matching release did not use only the stable install owner: %q", lines)
	}
	pendingDir := t.TempDir()
	pending := exec.Command("bash", script, "--host", "codex", "--scope", "project", "--project", project, "--force", "--upgrade-runs")
	pending.Dir = root
	pending.Env = append(upgrade.Env, "INSTALL_OWNER_PENDING=true", "TMPDIR="+pendingDir)
	output, err := pending.CombinedOutput()
	if err != nil || !strings.Contains(string(output), `"installationCandidate": 1`) || strings.Contains(string(output), "Installed package") {
		t.Fatalf("pending upgrade was not returned as a decision: %v\n%s", err, output)
	}
	lines = strings.Split(strings.TrimSpace(string(installReadFile(t, logPath))), "\n")
	if len(lines) != 4 {
		t.Fatalf("pending upgrade did not stop after the candidate-owner call: %q", lines)
	}
	_, invocation, _ := strings.Cut(lines[3], " install --source ")
	source, _, _ := strings.Cut(invocation, " --release-root ")
	if source == "" || !bytes.Equal(installReadFile(t, filepath.Join(source, "bin", NativeBinaryName())), installReadFile(t, binaryAsset)) {
		t.Fatalf("pending upgrade did not retain its original source: %q", source)
	}
	staging, err := os.ReadDir(filepath.Dir(filepath.Dir(source)))
	if err != nil || len(staging) != 1 || staging[0].Name() != "source" {
		t.Fatalf("pending upgrade retained data outside its original source tree: %v %v", staging, err)
	}
}

func TestPackageInventoryAndCurrentHelp(t *testing.T) {
	t.Parallel()
	root := installRepoRoot(t)
	binary := filepath.Join(t.TempDir(), NativeBinaryName())
	installRun(t, root, "go", "build", "-o", binary, "./cmd/formal-gates")
	receipt, err := PackageReceipt(root)
	if err != nil {
		t.Fatal(err)
	}
	selected, err := selectInstallPackageFiles(receipt, true)
	if err != nil {
		t.Fatal(err)
	}
	entrySet := map[string]bool{}
	for _, entry := range selected {
		entrySet[entry.Path] = true
	}
	for _, required := range []string{"SKILL.md", "README.md", "README_EN.md", "CHANGELOG.md", "LICENSE", "formal-gates.manifest.json", "definitions/workflow.json", "references/requirements-precedence.md", "prompts/actions/qa-design-blackbox.md", "gates/implementation-quality-gate.md", "internal/installation/workflow.go"} {
		if !entrySet[required] {
			t.Fatalf("installed package inventory omits %s", required)
		}
	}
	inventory := string(installReadFile(t, filepath.Join(root, "references", "requirements-precedence.md")))
	if !strings.Contains(inventory, "current-authority") {
		t.Fatal("requirements inventory lacks current authority")
	}
	for _, path := range []string{
		"openspec/changes/orchestration-pipeline-engine/master-requirements.md",
		"refactor-plan/final-implementation-draft.md",
		"refactor-plan/adr-001-typed-authoring-compiled-canonical-definitions.md",
		"refactor-plan/adr-002-development-batching-and-verification-tiers.md",
		"references/formal-flow.md", "references/install-and-hooks.md", "references/qa-operations.md",
	} {
		if !strings.Contains(inventory, path) {
			t.Fatalf("current requirements inventory omits %s", path)
		}
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(path))); err != nil {
			t.Fatalf("current authority path missing: %s: %v", path, err)
		}
		if !entrySet[path] {
			t.Fatalf("installed package inventory omits current authority %s", path)
		}
	}
	var help strings.Builder
	for _, surface := range []struct {
		args   []string
		marker string
	}{
		{[]string{"--help"}, "commands:"},
		{[]string{"package", "--help"}, "package validate"},
		{[]string{"package", "validate", "--help"}, "package validate"},
		{[]string{"package", "route-candidates", "--help"}, "package route-candidates"},
		{[]string{"package", "baseline", "--help"}, "package baseline"},
		{[]string{"workflow", "--help"}, "subcommands:"},
		{[]string{"workflow", "start", "--help"}, "workflow start"},
		{[]string{"workflow", "show", "--help"}, "workflow show"},
		{[]string{"workflow", "diagnose", "--help"}, "workflow diagnose"},
		{[]string{"workflow", "drive", "--help"}, "workflow drive"},
		{[]string{"workflow", "submit", "--help"}, "workflow submit"},
		{[]string{"workflow", "status", "--help"}, "workflow status"},
		{[]string{"workflow", "next", "--help"}, "workflow next"},
		{[]string{"workflow", "guard-preview", "--help"}, "workflow guard-preview"},
		{[]string{"registry", "admit", "--help"}, "registry admit"},
		{[]string{"registry", "show", "--help"}, "registry show"},
		{[]string{"registry", "--help"}, "subcommands:"},
		{[]string{"install", "--help"}, "usage of install"},
		{[]string{"uninstall", "--help"}, "usage of uninstall"},
		{[]string{"gate", "--help"}, "subcommands:"},
		{[]string{"gate", "run", "--help"}, "gate run"},
		{[]string{"gate", "report", "--help"}, "gate report"},
		{[]string{"hook", "--help"}, "hook decide"},
		{[]string{"hook", "decide", "--help"}, "hook decide"},
		{[]string{"lifecycle", "--help"}, "verify"},
		{[]string{"lifecycle", "verify", "--help"}, "lifecycle verify"},
		{[]string{"canary", "--help"}, "subcommands:"},
		{[]string{"canary", "portable", "--help"}, "canary portable"},
		{[]string{"canary", "fault-matrix", "--help"}, "canary fault-matrix"},
		{[]string{"canary", "codex-hook", "--help"}, "canary codex-hook"},
		{[]string{"canary", "codex-hook-probe", "--help"}, "canary codex-hook-probe"},
	} {
		output := installRun(t, root, binary, surface.args...)
		if !strings.Contains(strings.ToLower(output), strings.ToLower(surface.marker)) {
			t.Fatalf("help surface %q omitted %q: %s", strings.Join(surface.args, " "), surface.marker, output)
		}
		help.WriteString(output)
		help.WriteByte('\n')
	}
	helpText := strings.ToLower(help.String())
	for _, forbidden := range []string{"shadow"} {
		if strings.Contains(helpText, forbidden) {
			t.Fatalf("public help leaks future surface %q: %s", forbidden, helpText)
		}
	}
}

var _ = fmt.Sprintf
