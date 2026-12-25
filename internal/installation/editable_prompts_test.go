package installation

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/prompts"
)

func TestInstalledPromptEditsPreserveProgramAdmission(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	source := copyPackageFixture(t)
	options := InstallOptions{Source: source, Host: "claude", Scope: "project", Project: t.TempDir(), RegistryPath: filepath.Join(t.TempDir(), "registry.json"), BinaryTarget: filepath.Join(t.TempDir(), "bin", NativeBinaryName()), Force: true, SkipHooks: true}
	report, err := Install(options)
	if err != nil {
		t.Fatal(err)
	}
	target := report.Targets[0].TargetPath
	restore := fixtureRegisteredInvocation(options.RegistryPath, target, "")
	defer restore()
	doc, err := LoadRegistry(options.RegistryPath)
	if err != nil || len(doc.Records) != 1 || doc.Records[0].RuntimeDigest == "" {
		t.Fatalf("program identity was not recorded: %+v %v", doc, err)
	}
	before := doc.Records[0]
	// verify resolves the installation as a run in progress does and then reads
	// the package as a new run does.
	verify := func() error {
		t.Helper()
		admission, err := ResolveEngineAdmission(options.Project, target, options.RegistryPath)
		if err != nil {
			t.Fatalf("package contents changed the registered installation: %v", err)
		}
		return admission.VerifyPackage()
	}
	for _, rel := range []string{"prompts/actions/qa-design-whitebox.md", "prompts/reviewer-base.md", "gates/complexity-gate.md"} {
		path := filepath.Join(target, filepath.FromSlash(rel))
		original, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		changed := append(append([]byte{}, original...), []byte("\n用户编辑的职责正文。\n")...)
		if err := os.WriteFile(path, changed, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := verify(); err != nil {
			t.Fatalf("editing %s rejected runtime admission: %v", rel, err)
		}
	}
	catalog, err := prompts.LoadPromptCatalog(target)
	if err != nil {
		t.Fatal(err)
	}
	action, ok := catalog.Action("qa-design-whitebox")
	if !ok || strings.Count(action.Content, "用户编辑的职责正文。") != 1 {
		t.Fatalf("effective action did not read the edited MD: %+v", action)
	}
	gate := filepath.Join(target, "gates", "user-gate.md")
	if err := os.WriteFile(gate, []byte("# 用户门\n检查正常行为。\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := verify(); err != nil {
		t.Fatalf("adding a valid gate rejected admission: %v", err)
	}
	if err := os.Remove(gate); err != nil {
		t.Fatal(err)
	}
	for _, data := range [][]byte{nil, {0xff}} {
		path := filepath.Join(target, "prompts", "actions", "qa-design-whitebox.md")
		original, _ := os.ReadFile(path)
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := verify(); err != nil {
			t.Fatalf("invalid editable MD blocked program identity admission: %v", err)
		}
		if _, err := prompts.LoadPromptCatalog(target); err == nil || !strings.Contains(err.Error(), "qa-design-whitebox.md") {
			t.Fatalf("new role catalog accepted an invalid edited MD or omitted its path: %v", err)
		}
		if err := os.WriteFile(path, original, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(target, "internal", "harness", "native_workbuddy.mjs")
	original, _ := os.ReadFile(path)
	if err := os.WriteFile(path, append(original, []byte("\n// changed program\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := verify(); err == nil || !strings.Contains(err.Error(), "stale") {
		t.Fatalf("program mutation was admitted: %v", err)
	}
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatal(err)
	}
	extra := filepath.Join(target, "gates", "helper.js")
	if err := os.WriteFile(extra, []byte("console.log('extra runtime');\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := verify(); err == nil || !strings.Contains(err.Error(), "stale") {
		t.Fatalf("new non-MD runtime file was admitted: %v", err)
	}
	if err := os.Remove(extra); err != nil {
		t.Fatal(err)
	}
	after, err := LoadRegistry(options.RegistryPath)
	if err != nil || after.Records[0].InstalledDigest != before.InstalledDigest || after.Records[0].RuntimeDigest != before.RuntimeDigest || after.Epoch != doc.Epoch {
		t.Fatalf("editing changed registered installation identity: %+v %v", after, err)
	}
}

func TestPromptUpgradePreservesLocalContentAndRejectsConflicts(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	source := copyPackageFixture(t)
	options := InstallOptions{Source: source, Host: "claude", Scope: "project", Project: t.TempDir(), RegistryPath: filepath.Join(t.TempDir(), "registry.json"), BinaryTarget: filepath.Join(t.TempDir(), "bin", NativeBinaryName()), Force: true, SkipHooks: true}
	report, err := Install(options)
	if err != nil {
		t.Fatal(err)
	}
	target := report.Targets[0].TargetPath
	rel := filepath.Join("prompts", "actions", "qa-design-whitebox.md")
	original, _ := os.ReadFile(filepath.Join(target, rel))
	local := append(append([]byte{}, original...), []byte("\n本地保留的职责说明。\n")...)
	if err := os.WriteFile(filepath.Join(target, rel), local, 0o600); err != nil {
		t.Fatal(err)
	}
	gatePath := filepath.Join("gates", "user-gate.md")
	gateBody := []byte("# 用户新增门\n检查本地项目约束。\n")
	if err := os.WriteFile(filepath.Join(target, gatePath), gateBody, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "README.md"), []byte("published documentation update\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	restore := fixtureRegisteredInvocation(options.RegistryPath, target, "")
	defer restore()
	for repeat := 0; repeat < 2; repeat++ {
		upgraded, err := Install(options)
		if err != nil {
			t.Fatalf("unilateral local prompt edit blocked upgrade: %v", err)
		}
		got, err := os.ReadFile(filepath.Join(target, gatePath))
		if err != nil || !bytes.Equal(got, gateBody) {
			t.Fatalf("upgrade changed the locally added gate: %q (%v)", got, err)
		}
		catalog, err := prompts.LoadPromptCatalog(target)
		if err != nil {
			t.Fatal(err)
		}
		gate, found := catalog.Gate("user-gate")
		if !found || gate.Content != strings.TrimSpace(string(gateBody)) {
			t.Fatal("upgraded catalog did not discover the preserved local gate")
		}
		actual, err := PackageReceipt(target)
		if err != nil || upgraded.Targets[0].InstalledDigest != actual.Digest {
			t.Fatalf("installation receipt no longer describes actual installed bytes: %v", err)
		}
		if _, err := ResolveEngineAdmission(options.Project, target, options.RegistryPath); err != nil {
			t.Fatal(err)
		}
	}
	got, _ := os.ReadFile(filepath.Join(target, rel))
	if !bytes.Equal(got, local) {
		t.Fatal("upgrade replaced the local prompt")
	}
	docBytes, _ := os.ReadFile(filepath.Join(target, "README.md"))
	if string(docBytes) != "published documentation update\n" {
		t.Fatal("upgrade did not install the new program package documentation")
	}
	if err := os.WriteFile(filepath.Join(source, gatePath), []byte("# 发布新增同名门\n不同约束。\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	beforeCollision, _ := PackageReceipt(target)
	registryBeforeCollision, _ := os.ReadFile(options.RegistryPath)
	if _, err := Install(options); err == nil || !strings.Contains(err.Error(), "PROMPT_CONFLICT") || !strings.Contains(err.Error(), filepath.Join(target, gatePath)) {
		t.Fatalf("different local and published additions did not report the gate conflict: %v", err)
	}
	afterCollision, _ := PackageReceipt(target)
	registryAfterCollision, _ := os.ReadFile(options.RegistryPath)
	if beforeCollision.Digest != afterCollision.Digest || !bytes.Equal(registryBeforeCollision, registryAfterCollision) {
		t.Fatal("gate addition conflict changed installed files or registry")
	}
	if err := os.Remove(filepath.Join(source, gatePath)); err != nil {
		t.Fatal(err)
	}
	bootstrap := options
	bootstrap.Bootstrap = true
	local = append(local, []byte("\n安装后继续修改。\n")...)
	if err := os.WriteFile(filepath.Join(target, rel), local, 0o600); err != nil {
		t.Fatal(err)
	}
	identityBefore, _ := LoadRegistry(options.RegistryPath)
	if _, err := Install(bootstrap); err != nil {
		t.Fatalf("bootstrap rejected an edited admitted prompt: %v", err)
	}
	identityAfter, _ := LoadRegistry(options.RegistryPath)
	if identityBefore.Epoch != identityAfter.Epoch || !sameRegistryIdentity(identityBefore.Records[0], identityAfter.Records[0]) {
		t.Fatal("bootstrap replaced the original installation identity after an MD edit")
	}
	before, _ := PackageReceipt(target)
	registryBefore, _ := os.ReadFile(options.RegistryPath)
	if err := os.WriteFile(filepath.Join(source, rel), append(original, []byte("\n发布版也更改了职责。\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Install(options); err == nil || !strings.Contains(err.Error(), "PROMPT_CONFLICT") || !strings.Contains(err.Error(), filepath.Join(target, rel)) {
		t.Fatalf("two-sided prompt change did not report the exact conflict: %v", err)
	}
	after, _ := PackageReceipt(target)
	registryAfter, _ := os.ReadFile(options.RegistryPath)
	if before.Digest != after.Digest || !bytes.Equal(registryBefore, registryAfter) {
		t.Fatal("conflict changed installed files or registry")
	}
	if err := os.WriteFile(filepath.Join(source, rel), original, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FORMAL_GATES_INSTALL_FAULT", "switched")
	if _, err := Install(options); err == nil || !strings.Contains(err.Error(), "deterministic install fault") {
		t.Fatalf("replacement was not interrupted: %v", err)
	}
	after, _ = PackageReceipt(target)
	registryAfter, _ = os.ReadFile(options.RegistryPath)
	if before.Digest != after.Digest || !bytes.Equal(registryBefore, registryAfter) {
		t.Fatal("rollback did not restore the edited prompts and registered identity")
	}
	t.Setenv("FORMAL_GATES_INSTALL_FAULT", "")
	if err := os.Remove(filepath.Join(source, rel)); err != nil {
		t.Fatal(err)
	}
	if _, err := Install(options); err == nil || !strings.Contains(err.Error(), "PROMPT_CONFLICT") || !strings.Contains(err.Error(), "removed or renamed") {
		t.Fatalf("removed locally modified action did not block replacement: %v", err)
	}
	if err := os.WriteFile(filepath.Join(source, rel), original, 0o600); err != nil {
		t.Fatal(err)
	}
	other := options
	other.Host = "codex"
	if _, err := Install(other); err != nil {
		t.Fatalf("another host installation failed: %v", err)
	}
	if _, err := ResolveEngineAdmission(options.Project, target, options.RegistryPath); err != nil {
		t.Fatalf("another host's latest install receipt broke runtime admission: %v", err)
	}
	// Another host's installation keeps this target's published baseline.
	if _, err := Install(options); err != nil {
		t.Fatalf("another host's installation dropped this target's prompt baseline: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(target, rel)); !bytes.Equal(got, local) {
		t.Fatal("reinstall after another host replaced the local prompt")
	}
	if err := os.Remove(options.RegistryPath + ".install.json"); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveEngineAdmission(options.Project, target, options.RegistryPath); err != nil {
		t.Fatalf("runtime admission depended on the latest installation report: %v", err)
	}
	if _, err := Install(options); err == nil || !strings.Contains(err.Error(), "baseline is unavailable") {
		t.Fatalf("unknown prompt baseline did not identify the conflict: %v", err)
	}
}

func TestGateUpgradeAppliesPublishedChanges(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	source := copyPackageFixture(t)
	options := InstallOptions{Source: source, Host: "claude", Scope: "project", Project: t.TempDir(), RegistryPath: filepath.Join(t.TempDir(), "registry.json"), BinaryTarget: filepath.Join(t.TempDir(), "bin", NativeBinaryName()), Force: true, SkipHooks: true}
	report, err := Install(options)
	if err != nil {
		t.Fatal(err)
	}
	target := report.Targets[0].TargetPath
	restore := fixtureRegisteredInvocation(options.RegistryPath, target, "")
	defer restore()
	updated := filepath.Join("gates", "complexity-gate.md")
	added := filepath.Join("gates", "published-check.md")
	for path, content := range map[string]string{updated: "# Updated published gate\n", added: "# New published gate\n"} {
		if err := os.WriteFile(filepath.Join(source, path), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Install(options); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{updated: "# Updated published gate\n", added: "# New published gate\n"} {
		got, err := os.ReadFile(filepath.Join(target, path))
		if err != nil || string(got) != want {
			t.Errorf("installed %s = %q (%v), want %q", path, got, err, want)
		}
	}
}

func TestGateUpgradeRejectsConcurrentChanges(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	source := copyPackageFixture(t)
	options := InstallOptions{Source: source, Host: "claude", Scope: "project", Project: t.TempDir(), RegistryPath: filepath.Join(t.TempDir(), "registry.json"), BinaryTarget: filepath.Join(t.TempDir(), "bin", NativeBinaryName()), Force: true, SkipHooks: true}
	report, err := Install(options)
	if err != nil {
		t.Fatal(err)
	}
	target := report.Targets[0].TargetPath
	restore := fixtureRegisteredInvocation(options.RegistryPath, target, "")
	defer restore()
	for _, deleted := range []bool{false, true} {
		t.Run(fmt.Sprintf("deleted=%t", deleted), func(t *testing.T) {
			rel := filepath.Join("gates", "complexity-gate.md")
			local, published := filepath.Join(target, rel), filepath.Join(source, rel)
			original, err := os.ReadFile(published)
			if err != nil {
				t.Fatal(err)
			}
			if deleted {
				err = os.Remove(local)
			} else {
				err = os.WriteFile(local, []byte("# Local gate\n"), 0o600)
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(published, []byte("# Published gate\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			before, _ := PackageReceipt(target)
			registryBefore, _ := os.ReadFile(options.RegistryPath)
			if _, err := Install(options); err == nil || !strings.Contains(err.Error(), "PROMPT_CONFLICT") || !strings.Contains(err.Error(), local) {
				t.Fatalf("two-sided change did not report %s: %v", local, err)
			}
			after, _ := PackageReceipt(target)
			registryAfter, _ := os.ReadFile(options.RegistryPath)
			if before.Digest != after.Digest || !bytes.Equal(registryBefore, registryAfter) {
				t.Fatal("conflict changed installed files or registry")
			}
			if err := os.WriteFile(local, original, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(published, original, 0o600); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestLegacyInstallReceivesPublishedGates(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, withManifest := range []bool{false, true} {
		t.Run(fmt.Sprintf("manifest=%t", withManifest), func(t *testing.T) {
			source := copyPackageFixture(t)
			options := InstallOptions{Source: source, Host: "claude", Scope: "project", Project: t.TempDir(), RegistryPath: filepath.Join(t.TempDir(), "registry.json"), BinaryTarget: filepath.Join(t.TempDir(), "bin", NativeBinaryName()), Force: true, SkipHooks: true}
			targets, err := resolveInstallTarget(options.Host, options.Scope, options.Project)
			if err != nil || targets.host == "" {
				t.Fatalf("resolve legacy target: %v", err)
			}
			target := targets.targetPath
			mustWriteValidateTest(t, filepath.Join(target, "SKILL.md"), "legacy installation\n")
			if withManifest {
				mustWriteValidateTest(t, filepath.Join(target, "formal-gates.manifest.json"), `{"name":"formal-gates","package_parts":["SKILL.md","prompts/"]}`)
			}
			if _, err := Install(options); err != nil {
				t.Fatalf("upgrade legacy installation: %v", err)
			}
			relative := filepath.Join("gates", "complexity-gate.md")
			published, err := os.ReadFile(filepath.Join(source, relative))
			if err != nil {
				t.Fatal(err)
			}
			actual, err := os.ReadFile(filepath.Join(target, relative))
			if err != nil || !bytes.Equal(actual, published) {
				t.Fatalf("legacy upgrade did not publish the gate: %v", err)
			}
		})
	}
}

func TestGateUpgradePreservesDeletedDirectoryWithBaseline(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	source := copyPackageFixture(t)
	options := InstallOptions{Source: source, Host: "claude", Scope: "project", Project: t.TempDir(), RegistryPath: filepath.Join(t.TempDir(), "registry.json"), BinaryTarget: filepath.Join(t.TempDir(), "bin", NativeBinaryName()), Force: true, SkipHooks: true}
	report, err := Install(options)
	if err != nil {
		t.Fatal(err)
	}
	target := report.Targets[0].TargetPath
	restore := fixtureRegisteredInvocation(options.RegistryPath, target, "")
	defer restore()
	gateDir := filepath.Join(target, "gates")
	if err := os.RemoveAll(gateDir); err != nil {
		t.Fatal(err)
	}
	if _, err := Install(options); err != nil {
		t.Fatalf("unchanged published gates did not preserve their deletion: %v", err)
	}
	gate := filepath.Join(gateDir, "complexity-gate.md")
	if _, err := os.Stat(gate); !os.IsNotExist(err) {
		t.Fatalf("upgrade restored a locally deleted gate: %v", err)
	}
	published := filepath.Join(source, "gates", "complexity-gate.md")
	publishedBody, err := os.ReadFile(published)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(published, append(publishedBody, []byte("\n发布规则更新。\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := PackageReceipt(target)
	if err != nil {
		t.Fatal(err)
	}
	registryBefore, err := os.ReadFile(options.RegistryPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Install(options); err == nil || !strings.Contains(err.Error(), "PROMPT_CONFLICT") || !strings.Contains(err.Error(), gate) {
		t.Fatalf("published change did not conflict with the local deletion: %v", err)
	}
	after, err := PackageReceipt(target)
	if err != nil {
		t.Fatal(err)
	}
	registryAfter, err := os.ReadFile(options.RegistryPath)
	if err != nil {
		t.Fatal(err)
	}
	if before.Digest != after.Digest || !bytes.Equal(registryBefore, registryAfter) {
		t.Fatal("deletion conflict changed the installed package or registry")
	}
}

func TestGateUpgradeRejectsUnknownDeletionBaseline(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	source := copyPackageFixture(t)
	options := InstallOptions{Source: source, Host: "claude", Scope: "project", Project: t.TempDir(), RegistryPath: filepath.Join(t.TempDir(), "registry.json"), BinaryTarget: filepath.Join(t.TempDir(), "bin", NativeBinaryName()), Force: true, SkipHooks: true}
	report, err := Install(options)
	if err != nil {
		t.Fatal(err)
	}
	target := report.Targets[0].TargetPath
	restore := fixtureRegisteredInvocation(options.RegistryPath, target, "")
	defer restore()
	path := filepath.Join(target, "gates", "complexity-gate.md")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(options.RegistryPath + ".install.json"); err != nil {
		t.Fatal(err)
	}
	before, _ := PackageReceipt(target)
	if _, err := Install(options); err == nil || !strings.Contains(err.Error(), "baseline is unavailable") || !strings.Contains(err.Error(), path) {
		t.Fatalf("unknown deletion baseline did not report the affected gate: %v", err)
	}
	after, _ := PackageReceipt(target)
	if before.Digest != after.Digest {
		t.Fatal("unknown deletion baseline changed installed files")
	}
}

func TestGateUpgradeRejectsUnknownDeletedDirectory(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	source := copyPackageFixture(t)
	options := InstallOptions{Source: source, Host: "claude", Scope: "project", Project: t.TempDir(), RegistryPath: filepath.Join(t.TempDir(), "registry.json"), BinaryTarget: filepath.Join(t.TempDir(), "bin", NativeBinaryName()), Force: true, SkipHooks: true}
	report, err := Install(options)
	if err != nil {
		t.Fatal(err)
	}
	target := report.Targets[0].TargetPath
	restore := fixtureRegisteredInvocation(options.RegistryPath, target, "")
	defer restore()
	if err := os.RemoveAll(filepath.Join(target, "gates")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(options.RegistryPath + ".install.json"); err != nil {
		t.Fatal(err)
	}
	before, err := PackageReceipt(target)
	if err != nil {
		t.Fatal(err)
	}
	gate := filepath.Join(target, "gates", "complexity-gate.md")
	if _, err := Install(options); err == nil || !strings.Contains(err.Error(), "baseline is unavailable") || !strings.Contains(err.Error(), gate) {
		t.Fatalf("missing directory and baseline did not report the affected gate: %v", err)
	}
	after, err := PackageReceipt(target)
	if err != nil {
		t.Fatal(err)
	}
	if before.Digest != after.Digest {
		t.Fatal("unknown directory deletion changed installed files")
	}
}

func TestGateLayerPersistsEditsAdditionsAndDeletionsAcrossUpgrade(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	source := copyPackageFixture(t)
	options := InstallOptions{Source: source, Host: "claude", Scope: "project", Project: t.TempDir(), RegistryPath: filepath.Join(t.TempDir(), "registry.json"), BinaryTarget: filepath.Join(t.TempDir(), "bin", NativeBinaryName()), Force: true, SkipHooks: true}
	report, err := Install(options)
	if err != nil {
		t.Fatal(err)
	}
	target := report.Targets[0].TargetPath
	restore := fixtureRegisteredInvocation(options.RegistryPath, target, "")
	defer restore()
	edited := filepath.Join(target, "gates", "merge-gate.md")
	deleted := filepath.Join(target, "gates", "complexity-gate.md")
	added := filepath.Join(target, "gates", "custom-gate.md")
	data := []byte("# Edited gate\n\nRun the local checks.\n")
	if err := os.WriteFile(edited, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(deleted); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(added, []byte("# Custom gate\n\nInspect the change.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveEngineAdmission(options.Project, target, options.RegistryPath); err != nil {
		t.Fatalf("gate changes rejected admission: %v", err)
	}
	for range 2 {
		if _, err := Install(options); err != nil {
			t.Fatalf("gate changes blocked upgrade: %v", err)
		}
		if got, err := os.ReadFile(edited); err != nil || !bytes.Equal(got, data) {
			t.Fatalf("edited gate changed during upgrade: %q (%v)", got, err)
		}
		if _, err := os.Stat(deleted); !os.IsNotExist(err) {
			t.Fatalf("deleted gate was restored: %v", err)
		}
		if got, err := os.ReadFile(added); err != nil || string(got) != "# Custom gate\n\nInspect the change.\n" {
			t.Fatalf("custom gate was lost: %q (%v)", got, err)
		}
		if _, err := ResolveEngineAdmission(options.Project, target, options.RegistryPath); err != nil {
			t.Fatalf("upgraded gate layer rejected admission: %v", err)
		}
	}
}

// An unedited target adopts the published prompt even after another host was
// installed into the same registry.
func TestPromptUpgradeAfterAnotherHostAdoptsPublishedPrompt(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	source := copyPackageFixture(t)
	options := InstallOptions{Source: source, Host: "claude", Scope: "project", Project: t.TempDir(), RegistryPath: filepath.Join(t.TempDir(), "registry.json"), BinaryTarget: filepath.Join(t.TempDir(), "bin", NativeBinaryName()), Force: true, SkipHooks: true}
	report, err := Install(options)
	if err != nil {
		t.Fatal(err)
	}
	target := report.Targets[0].TargetPath
	restore := fixtureRegisteredInvocation(options.RegistryPath, target, "")
	defer restore()
	other := options
	other.Host = "codex"
	if _, err := Install(other); err != nil {
		t.Fatal(err)
	}
	rel := filepath.Join("prompts", "actions", "qa-design-whitebox.md")
	published, err := os.ReadFile(filepath.Join(source, rel))
	if err != nil {
		t.Fatal(err)
	}
	published = append(published, []byte("\n发布版更新。\n")...)
	if err := os.WriteFile(filepath.Join(source, rel), published, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Install(options); err != nil {
		t.Fatalf("unedited target upgrade was blocked: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(target, rel)); !bytes.Equal(got, published) {
		t.Fatal("unedited target did not adopt the published prompt")
	}
}
