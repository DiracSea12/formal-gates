package validate

import (
	"bytes"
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
	options := InstallOptions{Source: source, Host: "claude", Scope: "project", Project: t.TempDir(), RegistryPath: filepath.Join(t.TempDir(), "registry.json"), BinaryTarget: filepath.Join(t.TempDir(), "bin", nativeBinaryName()), Force: true, SkipHooks: true}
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
		if _, err := ResolveEngineAdmission(options.Project, target, options.RegistryPath); err != nil {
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
	if _, err := ResolveEngineAdmission(options.Project, target, options.RegistryPath); err != nil {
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
		if _, err := ResolveEngineAdmission(options.Project, target, options.RegistryPath); err != nil {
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
	if _, err := ResolveEngineAdmission(options.Project, target, options.RegistryPath); err == nil || !strings.Contains(err.Error(), "stale") {
		t.Fatalf("program mutation was admitted: %v", err)
	}
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatal(err)
	}
	extra := filepath.Join(target, "gates", "helper.js")
	if err := os.WriteFile(extra, []byte("console.log('extra runtime');\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveEngineAdmission(options.Project, target, options.RegistryPath); err == nil || !strings.Contains(err.Error(), "stale") {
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
	options := InstallOptions{Source: source, Host: "claude", Scope: "project", Project: t.TempDir(), RegistryPath: filepath.Join(t.TempDir(), "registry.json"), BinaryTarget: filepath.Join(t.TempDir(), "bin", nativeBinaryName()), Force: true, SkipHooks: true}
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
	if _, err := Install(options); err == nil || !strings.Contains(err.Error(), "PROMPT_CONFLICT") || !strings.Contains(err.Error(), filepath.Join(target, gatePath)) {
		t.Fatalf("conflicting local and published additions did not identify their path: %v", err)
	}
	afterCollision, _ := PackageReceipt(target)
	if beforeCollision.Digest != afterCollision.Digest {
		t.Fatal("conflicting additions changed the installed files")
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
	if _, err := Install(options); err == nil || !strings.Contains(err.Error(), "baseline is unavailable") {
		t.Fatalf("overwritten prompt baseline did not report its conflict: %v", err)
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
