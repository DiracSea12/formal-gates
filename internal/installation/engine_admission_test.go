package installation

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/host"
	"formal-gates/internal/lifecycle"
)

func TestResolveEngineAdmissionUsesCanonicalGlobalBinding(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	target, packageDigest := installedAdmissionTarget(t)
	installed, err := PackageReceipt(target)
	if err != nil {
		t.Fatal(err)
	}
	launcher := filepath.Join(home, ".local", "bin", "formal-gates")
	fixtureLauncherInvocation(t, launcher)
	global := admissionRepairRecord(target, launcher, home)
	projectOne := t.TempDir()
	projectTwo := t.TempDir()
	global.PackageDigest = packageDigest
	global.InstalledDigest = installed.Digest
	path := filepath.Join(home, ".formal-gates", "registry.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	doc := RegistryDocument{SchemaVersion: RegistrySchemaVersion, Epoch: 1, Records: []RegistryRecord{global}}
	data, _ := json.Marshal(doc)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	receipt := BootstrapReceipt{Accepted: true, PackageDigest: global.PackageDigest, Records: []RegistryRecord{global}}
	receiptData, _ := json.Marshal(receipt)
	if err := os.WriteFile(path+".bootstrap.json", receiptData, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, project := range []string{projectOne, projectTwo} {
		admission, err := ResolveEngineAdmission(project, target)
		if err != nil {
			t.Fatalf("resolve %s: %v", project, err)
		}
		if admission.RecordID != global.ID || admission.Provider != host.Claude {
			t.Fatalf("resolve %s lost the project or host binding: %+v", project, admission)
		}
	}
	admission, err := ResolveEngineAdmission(t.TempDir(), target)
	if err != nil {
		t.Fatalf("resolve first invocation: %v", err)
	}
	if admission.RecordID != global.ID || admission.Provider != host.Claude {
		t.Fatalf("first invocation selected sibling: %+v", admission)
	}
	byRecord, err := ResolveEngineAdmissionByRecord(global.ID)
	if err != nil || byRecord.RecordID != global.ID || byRecord.Provider != host.Claude {
		t.Fatalf("record-specific resolution = %+v, err=%v", byRecord, err)
	}
}

func TestHostedAdmissionUsesTheCallingHostOnTheSharedLauncher(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home, root := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CODEX_HOME", "")
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	launcher := filepath.Join(home, "bin", NativeBinaryName())
	fixtureLauncherInvocation(t, launcher)
	options := InstallOptions{Source: copyPackageFixture(t), Host: "claude", Scope: "global", BinaryTarget: launcher, SkipHooks: true, Force: true}
	install := func() InstallTargetReport {
		t.Helper()
		report, err := Install(options)
		if err != nil {
			t.Fatal(err)
		}
		return report.Targets[0]
	}
	claude := install()
	options.Host = "codex"
	global := install()
	options.Scope, options.Project = "project", root
	project := install()
	options.Host, options.Scope, options.Project = "cursor", "global", ""
	options.BinaryTarget = filepath.Join(home, "cursor-bin", NativeBinaryName())
	install()
	for _, test := range []struct {
		name, root, packageRoot, provider, recordID string
	}{
		{"sibling package", root, claude.TargetPath, host.Codex, project.RegistryRecordID},
		{"caller without a package", root, "", host.Codex, project.RegistryRecordID},
		{"correct explicit global scope", root, global.TargetPath, host.Codex, global.RegistryRecordID},
		{"different project", t.TempDir(), claude.TargetPath, host.Codex, global.RegistryRecordID},
		{"no caller", root, claude.TargetPath, "", claude.RegistryRecordID},
		{"caller on a different launcher", root, claude.TargetPath, host.Cursor, claude.RegistryRecordID},
	} {
		t.Run(test.name, func(t *testing.T) {
			admission, err := ResolveHostedEngineAdmission(test.root, test.packageRoot, test.provider)
			if err != nil || admission.RecordID != test.recordID {
				t.Fatalf("registered target %q, want %q: %v", admission.RecordID, test.recordID, err)
			}
		})
	}
	if _, err := ResolveHostedEngineAdmission(root, t.TempDir(), host.Codex); err == nil {
		t.Fatal("a caller's host replaced an unregistered explicit package")
	}
	if _, err := ResolveHostedEngineAdmission(root, "", host.Cursor); err == nil {
		t.Fatal("automatic admission selected a host on a different launcher")
	}
	claudeHost, err := host.Lookup(host.Claude)
	if err != nil || len(claudeHost.EnvironmentKeys) == 0 {
		t.Fatal("the fixture needs Claude's declared environment identity", err)
	}
	t.Setenv(claudeHost.EnvironmentKeys[0], "1")
	for _, test := range []struct{ provider, want string }{{host.Codex, project.RegistryRecordID}, {"", claude.RegistryRecordID}} {
		admission, err := ResolveHostedEngineAdmission(root, "", test.provider)
		if err != nil || admission.RecordID != test.want {
			t.Fatalf("admission for caller %q with a Claude environment = %q, want %q: %v", test.provider, admission.RecordID, test.want, err)
		}
		t.Logf("caller %q with a Claude environment uses %s", test.provider, admission.Provider)
	}
	admission, err := ResolveEngineAdmissionForRun(root, claude.RegistryRecordID, homeRegistryPath(home))
	if err != nil || admission.RecordID != claude.RegistryRecordID {
		t.Fatal("the original run's precise record changed", admission.RecordID, err)
	}
}

func TestRunRuntimeInventoryIncludesVerifiedProjectInstallation(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home, root := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CODEX_HOME", "")
	launcher := filepath.Join(home, "bin", NativeBinaryName())
	fixtureLauncherInvocation(t, launcher)
	options := InstallOptions{Source: copyPackageFixture(t), Host: "codex", Scope: "global", BinaryTarget: launcher, SkipHooks: true, Force: true}
	global, err := Install(options)
	if err != nil {
		t.Fatal(err)
	}
	started, err := ResolveEngineAdmission(root, global.Targets[0].TargetPath)
	if err != nil {
		t.Fatal(err)
	}
	original := app.Admission{Root: root, RegistryPath: started.RegistryPath, Target: started.Target, LauncherPath: started.LauncherPath,
		InstalledTargetIdentity: started.RecordID, PackageDigest: started.PackageDigest, Provider: started.Provider, Generation: started.Generation, Lease: started.Lease, Token: started.Token}
	options.Scope, options.Project, options.SkipHooks = "project", root, false
	installed, err := Install(options)
	if err != nil {
		t.Fatal(err)
	}
	target := installed.Targets[0]
	leaf := filepath.Join(target.TargetPath, "SKILL.md")
	note := filepath.Join(root, ".codex", "notes.md")
	if err := os.WriteFile(note, []byte("User notes\n"), 0600); err != nil {
		t.Fatal(err)
	}
	resumed, files, err := ResolveRunInstallation(original)
	if err != nil || !reflect.DeepEqual(resumed, original) {
		t.Fatalf("the original run was rebound: %+v %v", resumed, err)
	}
	for _, path := range []string{leaf, target.HookConfig, target.ControlConfig, target.ManagedRulePath, filepath.Join(started.Target, "SKILL.md")} {
		if path == "" || !files.ContainsFile(path) {
			t.Fatalf("verified installation file missing: %s", path)
		}
	}
	if files.ContainsFile(note) {
		t.Fatal("adjacent user notes were treated as part of the installation")
	}
	fresh, err := PrecheckRuntimeFiles(root, started.Target)
	if err != nil || !reflect.DeepEqual(fresh, files) {
		t.Fatalf("precheck selected a different installation inventory: %v", err)
	}
	for _, path := range []string{target.HookConfig, target.ControlConfig, target.ManagedRulePath} {
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		switch path {
		case target.HookConfig:
			var config map[string]any
			if err := json.Unmarshal(body, &config); err != nil {
				t.Fatal(err)
			}
			config["userSetting"] = true
			body, err = json.Marshal(config)
			if err != nil {
				t.Fatal(err)
			}
		case target.ControlConfig:
			body = append([]byte("approval_policy = 'on-request'\n"), body...)
		case target.ManagedRulePath:
			body = append([]byte("# User instructions\n"), body...)
		}
		if err := os.WriteFile(path, body, 0600); err != nil {
			t.Fatal(err)
		}
	}
	_, combined, err := ResolveRunInstallation(original)
	if err != nil || !combined.ContainsFile(leaf) {
		t.Fatalf("editing shared host files removed the verified package: %v", err)
	}
	for _, path := range []string{target.HookConfig, target.ControlConfig, target.ManagedRulePath, note} {
		if combined.ContainsFile(path) {
			t.Fatalf("user content was excluded from delivery: %s", path)
		}
	}
}

// ZCode keeps a project's hooks and its tool service in one file.
func TestProjectRuntimeFilesIncludeTheSharedZCodeConfiguration(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home, root := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	launcher := filepath.Join(home, "bin", NativeBinaryName())
	fixtureLauncherInvocation(t, launcher)
	report, err := Install(InstallOptions{Source: copyPackageFixture(t), Host: "zcode", Scope: "project", Project: root, BinaryTarget: launcher, Force: true})
	if err != nil {
		t.Fatal(err)
	}
	target := report.Targets[0]
	files, err := ProjectRuntimeFiles(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(root, ".zcode", "config.json"), zcodeHookStatePath(target.HookConfig), target.ManagedRulePath} {
		if _, err := os.Stat(path); err != nil || !files.ContainsFile(path) {
			t.Fatal("an installed file counts as an uncommitted project change", path, err)
		}
	}
	body, err := os.ReadFile(target.HookConfig)
	if err != nil {
		t.Fatal(err)
	}
	mustWriteValidateTest(t, target.HookConfig, strings.Replace(string(body), "{", "{\"theme\":\"dark\",", 1))
	if files, err = ProjectRuntimeFiles(root); err != nil || files.ContainsFile(target.HookConfig) {
		t.Fatal("the user's own setting was hidden from the project's changes", err)
	}
}

// Resolving an installation evaluates only the records that match its caller,
// so each registered project costs no more than reading its registry entry.
func TestResolutionEvaluatesOnlyMatchingRegistrations(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home, root := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CODEX_HOME", "")
	launcher := filepath.Join(home, "bin", NativeBinaryName())
	fixtureLauncherInvocation(t, launcher)
	installed, err := Install(InstallOptions{Source: copyPackageFixture(t), Host: "codex", Scope: "project", Project: root, BinaryTarget: launcher, SkipHooks: true, Force: true})
	if err != nil {
		t.Fatal(err)
	}
	registry, target := homeRegistryPath(home), installed.Targets[0]
	document, err := LoadRegistry(registry)
	if err != nil {
		t.Fatal(err)
	}
	register := func(others int) {
		t.Helper()
		records := document.Records[:1:1]
		for i := range others {
			project := filepath.Join(home, "projects", fmt.Sprint(i))
			other := admissionRepairRecord(filepath.Join(project, ".codex", "skills", "formal-gates"), launcher, project)
			other.ID, other.Host, other.Scope = fmt.Sprintf("other-%d", i), "codex", "project"
			other.PackageDigest, other.InstalledDigest = document.Records[0].PackageDigest, document.Records[0].InstalledDigest
			if !validAdmissionRegistryRecord(other) {
				t.Fatalf("fixture registration is invalid: %+v", other)
			}
			records = append(records, other)
		}
		data, err := json.Marshal(RegistryDocument{SchemaVersion: RegistrySchemaVersion, Epoch: document.Epoch, Records: records})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(registry, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	resolutions := map[string]func() error{
		"registry": func() error { _, err := LoadRegistry(registry); return err },
		"run": func() error {
			_, err := ResolveEngineAdmissionForRun(root, target.RegistryRecordID, registry)
			return err
		},
		"host":    func() error { _, err := ResolveHostedEngineAdmission(root, "", host.Codex); return err },
		"package": func() error { _, err := ResolveEngineAdmission(root, target.TargetPath); return err },
		"project": func() error { _, err := ProjectRuntimeFiles(root); return err },
	}
	measure := func(others int) map[string]float64 {
		t.Helper()
		register(others)
		allocations := map[string]float64{}
		for name, resolve := range resolutions {
			allocations[name] = testing.AllocsPerRun(3, func() {
				if err := resolve(); err != nil {
					t.Errorf("%s with %d other registrations: %v", name, others, err)
				}
			})
		}
		return allocations
	}
	const added = 40
	few, many := measure(5), measure(5+added)
	reading := (many["registry"] - few["registry"]) / added
	for name := range resolutions {
		if each := (many[name] - few[name]) / added; each > reading+1 {
			t.Errorf("%s allocates %.0f times for each unrelated registration; reading its entry takes %.0f", name, each, reading)
		}
	}
}

func TestEngineAdmissionNormalizesRegisteredHostAliases(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	target, packageDigest := installedAdmissionTarget(t)
	installed, err := PackageReceipt(target)
	if err != nil {
		t.Fatal(err)
	}
	record := admissionRepairRecord(target, filepath.Join(home, "bin", "formal-gates"), home)
	fixtureLauncherInvocation(t, record.LauncherPath)
	record.PackageDigest, record.InstalledDigest = packageDigest, installed.Digest
	path := filepath.Join(home, ".formal-gates", "registry.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, descriptor := range host.All() {
		if !descriptor.Installable {
			continue
		}
		for _, alias := range descriptor.Aliases {
			t.Run(descriptor.ID+"/"+alias, func(t *testing.T) {
				record.Host = " " + strings.ToUpper(alias) + " "
				for filename, value := range map[string]any{
					path:                     RegistryDocument{SchemaVersion: RegistrySchemaVersion, Epoch: 1, Records: []RegistryRecord{record}},
					path + ".bootstrap.json": BootstrapReceipt{Accepted: true, PackageDigest: record.PackageDigest, Records: []RegistryRecord{record}},
				} {
					data, err := json.Marshal(value)
					if err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filename, data, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				admission, err := ResolveEngineAdmission(t.TempDir(), target)
				if err != nil || admission.Provider != descriptor.ID || admission.RecordID != record.ID {
					t.Fatalf("host %q: admission=%+v err=%v", record.Host, admission, err)
				}
				byRecord, err := ResolveEngineAdmissionByRecord(record.ID)
				if err != nil || !reflect.DeepEqual(byRecord, admission) {
					t.Fatalf("exact record changed admission: %+v != %+v, err=%v", byRecord, admission, err)
				}
			})
		}
	}
}

func admissionRepairRecord(target, launcher, project string) RegistryRecord {
	stateRoot := filepath.Join(project, ".gates")
	resourceRoot := filepath.Join(project, ".formal-gates-resources")
	return RegistryRecord{
		ID: "claude-global-target", Target: target, LauncherPath: launcher, Scope: "global", Host: "claude",
		ProjectRoot: project, StateRoot: stateRoot, ResourceRoot: resourceRoot, RuntimeSibling: filepath.Dir(target), Status: "active",
		VCSIdentity: "git:test", Generation: 1, Lease: "lease", Token: "token",
		CanonicalPaths: map[string]string{"target": vcs.CanonicalPath(target), "launcher": vcs.CanonicalPath(launcher), "projectRoot": vcs.CanonicalPath(project), "stateRoot": vcs.CanonicalPath(stateRoot), "resourceRoot": vcs.CanonicalPath(resourceRoot), "runtimeSibling": vcs.CanonicalPath(filepath.Dir(target))},
	}
}

func installedAdmissionTarget(t *testing.T) (string, string) {
	t.Helper()
	report, err := Install(InstallOptions{
		Source: copyPackageFixture(t), Host: "claude", Scope: "project", Project: t.TempDir(),
		RegistryPath: filepath.Join(t.TempDir(), "registry.json"),
		BinaryTarget: filepath.Join(t.TempDir(), NativeBinaryName()), SkipHooks: true, Force: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Targets) != 1 || report.PackageDigest == "" {
		t.Fatalf("installed target receipt: %+v", report)
	}
	return report.Targets[0].TargetPath, report.PackageDigest
}

func TestProjectRuntimeFilesCollectsInstalledHosts(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CODEX_HOME", "")
	launcher := filepath.Join(home, ".local", "bin", NativeBinaryName())
	fixtureLauncherInvocation(t, launcher)
	source := copyPackageFixture(t)
	var targets []string
	for _, name := range []string{"claude", "codex"} {
		report, err := Install(InstallOptions{Source: source, Host: name, Scope: "global", BinaryTarget: launcher, Force: true, SkipHooks: true})
		if err != nil {
			t.Fatal(name, err)
		}
		targets = append(targets, report.Targets[0].TargetPath)
	}
	note := filepath.Join(home, ".codex", "user-notes.md")
	const content = "Original user material\n"
	if err := os.WriteFile(note, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	for count := 0; count < 2; count++ {
		files, err := ProjectRuntimeFiles(home)
		if err != nil {
			t.Fatal(err)
		}
		for _, target := range targets {
			installed, err := PackageReceipt(target)
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range installed.Entries {
				if !files.ContainsFile(entry.RealPath) {
					t.Fatal("registered leaf was omitted", entry.RealPath)
				}
			}
		}
		if !files.ContainsFile(launcher) || files.ContainsFile(note) {
			t.Fatal("inventory lost launcher or hid adjacent user material", files)
		}
	}
	if data, err := os.ReadFile(note); err != nil || string(data) != content {
		t.Fatal("discovery changed original user material", string(data), err)
	}
	if _, err := ResolveEngineAdmission(home, ""); err == nil || !strings.Contains(err.Error(), "conflicting active registry records") {
		t.Fatal("read-only inventory weakened formal admission conflict", err)
	}
	for name, identity := range map[string]struct{ key, value, provider string }{
		"claude": {"CLAUDE_CODE_ENTRYPOINT", "cli", host.Claude},
		"codex":  {"CODEX_THREAD_ID", "01900000-0000-7000-8000-000000000001", host.Codex},
	} {
		for _, other := range []string{"CLAUDE_CODE_ENTRYPOINT", "CODEX_THREAD_ID"} {
			t.Setenv(other, "")
		}
		t.Setenv(identity.key, identity.value)
		admission, err := ResolveEngineAdmission(home, "")
		if err != nil || admission.Provider != identity.provider || !strings.Contains(filepath.ToSlash(admission.Target), "/."+name+"/") {
			t.Fatalf("calling host %s did not select its own installed record: %+v %v", name, admission, err)
		}
		for _, selected := range []string{"", admission.Target} {
			files, err := PrecheckRuntimeFiles(home, selected)
			if err != nil || !reflect.DeepEqual(files, admission.RuntimeFiles) {
				t.Fatalf("precheck selected a different runtime from start for host %s: %+v, %v", name, files, err)
			}
		}
	}
	// Two hosts identifying themselves are still ambiguous.
	t.Setenv("CLAUDE_CODE_ENTRYPOINT", "cli")
	t.Setenv("CODEX_THREAD_ID", "01900000-0000-7000-8000-000000000001")
	if _, err := ResolveEngineAdmission(home, ""); err == nil || !strings.Contains(err.Error(), "conflicting active registry records") {
		t.Fatal("two identifying hosts selected an installed record", err)
	}
	if _, err := PrecheckRuntimeFiles(home, ""); err == nil || !strings.Contains(err.Error(), "conflicting active registry records") {
		t.Fatal("precheck hid conflicting installed runtimes", err)
	}
	t.Setenv("CLAUDE_CODE_ENTRYPOINT", "")
	t.Setenv("CODEX_THREAD_ID", "")
	t.Setenv("DSH_SESSION_ID", "original-dsh-session")
	for attempt := 0; attempt < 2; attempt++ {
		if _, err := ResolveEngineAdmission(home, ""); err == nil || !strings.Contains(err.Error(), "no active registry record matches calling host "+host.DeepSeek) {
			t.Fatal("uninstalled calling host selected another host's record", err)
		}
	}
	admission, err := ResolveEngineAdmission(home, targets[0])
	if err != nil || admission.Provider != host.Claude {
		t.Fatalf("explicit installed target lost its identity: %+v %v", admission, err)
	}
	byRecord, err := ResolveEngineAdmissionForRun(home, admission.RecordID, admission.RegistryPath)
	if err != nil || !reflect.DeepEqual(byRecord, admission) {
		t.Fatalf("run binding selected the ambient host: %+v != %+v, err=%v", byRecord, admission, err)
	}
	registry := filepath.Join(home, ".formal-gates", "registry.json")
	document, err := LoadRegistry(registry)
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range document.Records {
		if record.ID == admission.RecordID {
			document.Records = []RegistryRecord{record}
			break
		}
	}
	data, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(registry, data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveEngineAdmission(home, ""); err == nil || !strings.Contains(err.Error(), "no active registry record matches calling host "+host.DeepSeek) {
		t.Fatal("single installed identity bypassed the calling host", err)
	}
	t.Setenv("DSH_SESSION_ID", "")
	t.Setenv("CLAUDE_CODE_ENTRYPOINT", "cli")
	if err := os.Remove(filepath.Join(targets[0], "README.md")); err != nil {
		t.Fatal(err)
	}
	files, err := PrecheckRuntimeFiles(home, "")
	if err != nil || !files.ContainsFile(filepath.Join(targets[0], "SKILL.md")) {
		t.Fatal("precheck treated a damaged installed runtime as an offline project", err)
	}
	damaged, err := ResolveEngineAdmission(home, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := damaged.VerifyPackage(); err == nil || !strings.Contains(err.Error(), "target identity cannot be verified") {
		t.Fatal("a new run accepted a damaged installed runtime", err)
	}
}

func TestPrecheckRuntimeFilesPreservesOfflineDiscoveryAndAdmissionErrors(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	root := t.TempDir()
	files, err := PrecheckRuntimeFiles(root, "")
	if err != nil || len(files.Files) != 0 {
		t.Fatalf("offline preview: %+v, %v", files, err)
	}
	if _, err := PrecheckRuntimeFiles(root, t.TempDir()); err == nil {
		t.Fatal("explicit package bypassed missing registration")
	}
	registry := installRegistryPath(InstallOptions{})
	if err := os.MkdirAll(filepath.Dir(registry), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(registry, []byte("invalid registry"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := PrecheckRuntimeFiles(root, ""); err == nil {
		t.Fatal("precheck hid an invalid installation registry")
	}
}

func TestRuntimeInventoryClaimsCommittedInstallCleanupInsideProject(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home, root := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CODEX_HOME", "")
	launcher := filepath.Join(home, "bin", NativeBinaryName())
	fixtureLauncherInvocation(t, launcher)
	report, err := Install(InstallOptions{Source: copyPackageFixture(t), Host: "codex", Scope: "project", Project: root, BinaryTarget: launcher, SkipHooks: true, Force: true})
	if err != nil {
		t.Fatal(err)
	}
	target := report.Targets[0].TargetPath
	started, err := ResolveEngineAdmission(root, target)
	if err != nil {
		t.Fatal(err)
	}
	original := app.Admission{Root: root, RegistryPath: started.RegistryPath, Target: started.Target, LauncherPath: started.LauncherPath,
		InstalledTargetIdentity: started.RecordID, PackageDigest: started.PackageDigest, Provider: started.Provider, Generation: started.Generation, Lease: started.Lease, Token: started.Token}
	if err := os.WriteFile(filepath.Join(root, "README.md"), []byte("Original\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		t.Helper()
		if output, err := exec.Command("git", append([]string{"-C", root}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, output)
		}
	}
	for _, args := range [][]string{{"init"}, {"config", "user.email", "fixture@example.invalid"}, {"config", "user.name", "Fixture"}, {"add", "-A"}, {"commit", "-m", "baseline"}} {
		git(args...)
	}

	const token = "upgrade"
	retiredLauncher := filepath.Join(root, ".codex", "formal-gates", "bin", ".formal-gates-launcher-"+token+".retired")
	retiredTree := retiredInstallTreePath(target, token)
	retiredLeaf := filepath.Join(retiredTree, "bin", NativeBinaryName())
	outside := filepath.Join(home, ".formal-gates-binary-1.retired")
	for _, path := range []string{retiredLauncher, retiredLeaf, outside} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("retired"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	journalPath := installOuterJournalPath(started.RegistryPath)
	journal := outerInstallJournal{Operation: "install", RegistryPath: started.RegistryPath, TransactionRoot: filepath.Join(home, ".formal-gates-transaction-"+token), Phase: "committed", Token: token,
		Binary: outerFileSnapshot{Path: launcher}, Staged: []string{retiredLauncher, retiredTree, outside, filepath.Join(root, "removed.retired")}}
	if err := persistOuterJournal(journalPath, journal); err != nil {
		t.Fatal(err)
	}
	delivery := filepath.Join(root, "delivery.md")
	if err := os.WriteFile(delivery, []byte("Delivered\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "README.md"), []byte("Changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	inventories := func() map[string]vcs.RuntimeFiles {
		t.Helper()
		_, run, err := ResolveRunInstallation(original)
		if err != nil {
			t.Fatal(err)
		}
		precheck, err := PrecheckRuntimeFiles(root, target)
		if err != nil {
			t.Fatal(err)
		}
		project, err := ProjectRuntimeFiles(root)
		if err != nil {
			t.Fatal(err)
		}
		return map[string]vcs.RuntimeFiles{"run": run, "precheck": precheck, "project": project}
	}
	verifyReady := func(files vcs.RuntimeFiles) error {
		return vcs.NewNative(root, "git", nil).WithRuntimeFiles(lifecycle.VCSRuntimeFiles(files)).VerifyReady()
	}
	for name, files := range inventories() {
		for _, path := range []string{retiredLauncher, retiredLeaf} {
			if !files.ContainsFile(path) {
				t.Fatalf("%s inventory omitted pending installation cleanup %s", name, path)
			}
		}
		if files.ContainsFile(outside) || files.ContainsFile(delivery) {
			t.Fatalf("%s inventory claimed a path outside the project's pending cleanup", name)
		}
		err := verifyReady(files)
		if err == nil || !strings.Contains(err.Error(), "delivery.md") || !strings.Contains(err.Error(), "README.md") || strings.Contains(err.Error(), ".retired") {
			t.Fatalf("%s readiness did not report exactly the delivery changes: %v", name, err)
		}
	}
	if err := os.Remove(delivery); err != nil {
		t.Fatal(err)
	}
	git("checkout", "--", "README.md")
	for name, files := range inventories() {
		if err := verifyReady(files); err != nil {
			t.Fatalf("%s readiness rejected pending installation cleanup: %v", name, err)
		}
	}
	if err := os.Remove(journalPath); err != nil {
		t.Fatal(err)
	}
	for name, files := range inventories() {
		if files.ContainsFile(retiredLauncher) {
			t.Fatalf("%s inventory claimed residue without a committed installation journal", name)
		}
		if err := verifyReady(files); err == nil || !strings.Contains(err.Error(), ".formal-gates-launcher-"+token+".retired") {
			t.Fatalf("%s readiness hid residue without a committed installation journal: %v", name, err)
		}
	}
}
