package installation

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/installation/registry"
)

func TestPublishedHostConfigReconcilesSharedZCodeSettings(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	target, err := resolveInstallTarget("zcode", "global", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if target.hookConfig == "" || controlConfigPath(target) != target.hookConfig || target.managedRulePath == "" {
		t.Fatal("fixture did not select the real shared ZCode install paths", target)
	}
	target.launcherPath = filepath.Join(home, "bin", NativeBinaryName())
	skill := hostInstructionsStartMarker + "\napproved managed rule\n" + hostInstructionsEndMarker + "\n"
	mustWriteValidateTest(t, filepath.Join(target.targetPath, managedRuleSourceRelativePath), skill)
	old := `{"theme":"light","hooks":{"enabled":false,"timeoutMs":42000}}` + "\n"
	mustWriteValidateTest(t, target.hookConfig, old)
	mustWriteValidateTest(t, target.managedRulePath, "original personal rule\n")
	root := t.TempDir()
	targets, err := snapshotTargetFiles(target, root)
	if err != nil {
		t.Fatal(err)
	}
	journal := outerInstallJournal{
		Phase: registry.SmokePassed, TransactionRoot: root, RegistryPath: filepath.Join(root, "registry.json"),
		Targets: []outerTargetSnapshot{targets}, Binary: outerFileSnapshot{Path: target.launcherPath},
		PreparedInstall: &preparedInstall{
			RecordID: "record", Registry: RegistryDocument{Records: []RegistryRecord{{ID: "record", Host: target.host, Target: target.targetPath}}},
			Manifest: []PackageEntry{{Path: managedRuleSourceRelativePath, Size: int64(len(skill)), SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(skill)))}},
		},
	}
	path := installOuterJournalPath(journal.RegistryPath)
	prepared := filepath.Join(root, "host")
	if err := os.Mkdir(prepared, 0700); err != nil {
		t.Fatal(err)
	}
	if err := journal.PreparedInstall.prepareHostConfig(target, targets, prepared, "approved managed rule"); err != nil {
		t.Fatal(err)
	}
	files := journal.PreparedInstall.HostConfig.Files
	if len(files) != 3 || files[0].Before.Path != targets.HookStatePath || files[1].Before.Path != target.hookConfig || files[2].Before.Path != target.managedRulePath {
		t.Fatal("the shared document or its original state has multiple publication entries", files)
	}
	if err := persistOuterJournal(path, journal); err != nil {
		t.Fatal(err)
	}
	// Stop after native hook and control are published, while the rule is pending.
	for _, file := range files[:2] {
		if err := publishInstallFile(file.Before, file.After); err != nil {
			t.Fatal(err)
		}
	}
	read := func(path string) []byte {
		t.Helper()
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return body
	}
	var user map[string]any
	if err := json.Unmarshal(read(target.hookConfig), &user); err != nil {
		t.Fatal(err)
	}
	user["theme"] = "dark"
	user["other"] = []string{"keep"}
	latest, err := json.Marshal(user)
	if err != nil {
		t.Fatal(err)
	}
	mustWriteValidateTest(t, target.hookConfig, string(latest))
	mustWriteValidateTest(t, target.managedRulePath, "new personal rule\n")
	originalHookState := read(targets.HookStatePath)
	var recovered outerInstallJournal
	if err := json.Unmarshal(read(path), &recovered); err != nil {
		t.Fatal(err)
	}
	if err := recovered.publishPreparedHostFiles(path); err != nil {
		t.Fatal(err)
	}
	settings, rule := read(target.hookConfig), read(target.managedRulePath)
	if !bytes.Equal(read(targets.HookStatePath), originalHookState) || !strings.Contains(string(rule), "new personal rule\n") || !strings.Contains(string(rule), "approved managed rule\n") {
		t.Fatal("recovery lost the original hook state or the edited personal rule")
	}
	var got struct {
		Theme string
		Other []string
		Hooks map[string]any
		MCP   struct{ Servers map[string]any }
	}
	if err := json.Unmarshal(settings, &got); err != nil || got.Theme != "dark" || len(got.Other) != 1 || got.Other[0] != "keep" || got.Hooks["enabled"] != true || got.MCP.Servers[controlServerName] == nil {
		t.Fatal("recovered shared config lost user, hook, or control values", got, err)
	}
	journalBytes := read(path)
	if err := recovered.publishPreparedHostFiles(path); err != nil || !bytes.Equal(read(path), journalBytes) || !bytes.Equal(read(target.hookConfig), settings) || !bytes.Equal(read(target.managedRulePath), rule) {
		t.Fatal("repeated recovery changed the same published operation", err)
	}
}
