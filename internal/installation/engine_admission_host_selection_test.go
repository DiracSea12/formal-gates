package installation

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/host"
)

func TestEngineAdmissionSelectsCallingHostBeforeProjectScope(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home, project := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for _, descriptor := range host.All() {
		for _, keys := range [][]string{descriptor.EnvironmentKeys, descriptor.ConfigurationKeys} {
			for _, key := range keys {
				t.Setenv(key, "")
			}
		}
	}
	launcher := filepath.Join(home, "bin", NativeBinaryName())
	fixtureLauncherInvocation(t, launcher)
	source := copyPackageFixture(t)
	registry := homeRegistryPath(home)
	records := map[string]RegistryRecord{}
	for _, installation := range []struct{ host, scope string }{
		{host.Codex, "global"}, {host.Claude, "global"},
		{host.DeepSeek, "project"}, {host.Codex, "project"},
	} {
		report, err := Install(InstallOptions{Source: source, Host: installation.host, Scope: installation.scope,
			Project: project, RegistryPath: registry, BinaryTarget: launcher, Force: true, SkipHooks: true})
		if err != nil {
			t.Fatalf("install %s/%s: %v", installation.host, installation.scope, err)
		}
		document, err := LoadRegistry(registry)
		if err != nil {
			t.Fatal(err)
		}
		for _, record := range document.Records {
			if record.ID == report.Targets[0].RegistryRecordID {
				if !validAdmissionRegistryRecord(record) {
					t.Fatalf("installer produced an incomplete record: %s", record.ID)
				}
				records[installation.host+"/"+installation.scope] = record
			}
		}
	}
	if len(records) != 4 {
		t.Fatalf("installer records: %v", records)
	}
	codexGlobal, claudeGlobal := records[host.Codex+"/global"], records[host.Claude+"/global"]
	dshProject, codexProject := records[host.DeepSeek+"/project"], records[host.Codex+"/project"]
	bootstrap, err := os.ReadFile(registry + ".bootstrap.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, current, selection string
		candidates               []RegistryRecord
		want                     RegistryRecord
		wantError                string
	}{
		{name: "codex global with another host project", current: host.Codex,
			candidates: []RegistryRecord{codexGlobal, claudeGlobal, dshProject}, want: codexGlobal},
		{name: "claude global with another host project", current: host.Claude,
			candidates: []RegistryRecord{codexGlobal, claudeGlobal, dshProject}, want: claudeGlobal},
		{name: "calling host project", current: host.DeepSeek,
			candidates: []RegistryRecord{codexGlobal, claudeGlobal, dshProject}, want: dshProject},
		{name: "calling host project takes precedence", current: host.Codex,
			candidates: []RegistryRecord{codexGlobal, claudeGlobal, dshProject, codexProject}, want: codexProject},
		{name: "explicit package preserves host", current: host.Codex, selection: "package",
			candidates: []RegistryRecord{codexGlobal, dshProject}, want: dshProject},
		{name: "explicit global package preserves target", current: host.Codex, selection: "package",
			candidates: []RegistryRecord{codexGlobal, dshProject, codexProject}, want: codexGlobal},
		{name: "explicit record preserves global binding", current: host.DeepSeek, selection: "record",
			candidates: []RegistryRecord{codexGlobal, dshProject, codexProject}, want: codexGlobal},
		{name: "run preserves global binding", current: host.DeepSeek, selection: "run",
			candidates: []RegistryRecord{codexGlobal, dshProject, codexProject}, want: codexGlobal},
		{name: "unknown host single installation", candidates: []RegistryRecord{claudeGlobal}, want: claudeGlobal},
		{name: "unknown host global ambiguity", candidates: []RegistryRecord{codexGlobal, claudeGlobal},
			wantError: "conflicting active registry records"},
		{name: "unknown host project ambiguity", candidates: []RegistryRecord{dshProject, codexProject},
			wantError: "conflicting active registry records"},
		{name: "calling host is not installed", current: host.Cursor,
			candidates: []RegistryRecord{codexGlobal, claudeGlobal, dshProject},
			wantError:  "no active registry record matches calling host " + host.Cursor},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, descriptor := range host.All() {
				for _, key := range descriptor.EnvironmentKeys {
					t.Setenv(key, "")
				}
				if descriptor.ID == test.current {
					t.Setenv(descriptor.EnvironmentKeys[0], "host-selection-session")
				}
			}
			document := RegistryDocument{SchemaVersion: RegistrySchemaVersion, Epoch: 1, Records: test.candidates}
			data, err := json.Marshal(document)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(registry, data, 0600); err != nil {
				t.Fatal(err)
			}
			defer func() {
				for path, expected := range map[string][]byte{registry: data, registry + ".bootstrap.json": bootstrap} {
					observed, err := os.ReadFile(path)
					if err != nil || !bytes.Equal(observed, expected) {
						t.Errorf("admission changed %s: %v", path, err)
					}
				}
			}()
			resolve := func() (EngineAdmission, error) {
				switch test.selection {
				case "package":
					return ResolveEngineAdmission(project, test.want.Target)
				case "record":
					return ResolveEngineAdmissionByRecord(test.want.ID)
				case "run":
					return ResolveEngineAdmissionForRun(project, test.want.ID, registry)
				default:
					return ResolveEngineAdmission(project, "")
				}
			}
			admission, err := resolve()
			if test.wantError != "" {
				if err == nil || !errors.Is(err, ErrUnregisteredInstall) || !strings.Contains(err.Error(), test.wantError) {
					t.Fatalf("admission=%+v error=%v; want %q", admission, err, test.wantError)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			descriptor, err := host.Lookup(test.want.Host)
			if err != nil {
				t.Fatal(err)
			}
			if admission.RecordID != test.want.ID || admission.Target != filepath.Clean(test.want.Target) || admission.Provider != descriptor.ID {
				t.Fatalf("selected id=%s target=%s provider=%s; want id=%s target=%s provider=%s",
					admission.RecordID, admission.Target, admission.Provider, test.want.ID, test.want.Target, descriptor.ID)
			}
			t.Logf("selected id=%s target=%s provider=%s", admission.RecordID, admission.Target, admission.Provider)
			if test.selection == "" {
				files, err := PrecheckRuntimeFiles(project, "")
				if err != nil || !reflect.DeepEqual(files, admission.RuntimeFiles) {
					t.Fatalf("precheck runtime differs from admission: %+v, %v", files, err)
				}
			}
			var workers sync.WaitGroup
			for repeat := 0; repeat < 2; repeat++ {
				workers.Add(1)
				go func() {
					defer workers.Done()
					if repeated, err := resolve(); err != nil || !reflect.DeepEqual(repeated, admission) {
						t.Errorf("repeated admission changed identity: %+v, %v", repeated, err)
					}
				}()
			}
			workers.Wait()
			expected := admission
			if test.selection == "record" {
				// A record alone has no project. This fixture's only global
				// installation shares its launcher with both project packages.
				own, err := registeredRuntimeFiles(test.want)
				if err != nil || !reflect.DeepEqual(admission.RuntimeFiles, own) {
					t.Fatalf("record inventory differs from its own installation: %v", err)
				}
				expected.RuntimeFiles, err = ProjectRuntimeFiles(project)
				if err != nil {
					t.Fatal(err)
				}
				for _, record := range test.candidates {
					path := filepath.Join(record.Target, "README.md")
					if admission.RuntimeFiles.ContainsFile(path) != (record.ID == test.want.ID) || !expected.RuntimeFiles.ContainsFile(path) {
						t.Fatalf("record and project inventories misclassified %s", path)
					}
				}
				if scoped, err := ResolveEngineAdmissionForRun(project, admission.RecordID, registry); err != nil || !reflect.DeepEqual(scoped, expected) {
					t.Fatalf("project binding changed the record or omitted project runtime files: %v", err)
				}
			}
			bound := app.Admission{Root: project, RegistryPath: registry, InstalledTargetIdentity: admission.RecordID}
			recovered, files, err := ResolveRunInstallation(bound)
			if err != nil || recovered.InstalledTargetIdentity != admission.RecordID || recovered.Target != admission.Target || recovered.Provider != admission.Provider || !reflect.DeepEqual(files, expected.RuntimeFiles) {
				t.Fatalf("recovery changed the selected installation: %+v, %v", recovered, err)
			}
		})
	}
	t.Run("project binding rejects another project", func(t *testing.T) {
		if _, err := ResolveEngineAdmission(t.TempDir(), dshProject.Target); err == nil || !errors.Is(err, ErrUnregisteredInstall) {
			t.Fatalf("project target admitted for another project: %v", err)
		}
	})
	t.Run("launcher binding remains required", func(t *testing.T) {
		fixtureLauncherInvocation(t, filepath.Join(home, "another-launcher"))
		if _, err := ResolveEngineAdmission(project, codexGlobal.Target); err == nil || !strings.Contains(err.Error(), "stable launcher") {
			t.Fatalf("another launcher admitted the installed target: %v", err)
		}
	})
	t.Run("bootstrap receipt remains required", func(t *testing.T) {
		if err := os.Remove(registry + ".bootstrap.json"); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := os.WriteFile(registry+".bootstrap.json", bootstrap, 0600); err != nil {
				t.Error(err)
			}
		}()
		if _, err := ResolveEngineAdmission(project, codexGlobal.Target); err == nil || !strings.Contains(err.Error(), "bootstrap receipt is unavailable") {
			t.Fatalf("target admitted without bootstrap receipt: %v", err)
		}
	})
	t.Run("a new run verifies the installed identity", func(t *testing.T) {
		if err := os.Remove(filepath.Join(codexGlobal.Target, "README.md")); err != nil {
			t.Fatal(err)
		}
		admission, err := ResolveEngineAdmission(project, codexGlobal.Target)
		if err != nil {
			t.Fatalf("package contents changed the registered installation: %v", err)
		}
		if err := admission.VerifyPackage(); err == nil || !strings.Contains(err.Error(), "target identity cannot be verified") {
			t.Fatalf("damaged target was admitted: %v", err)
		}
	})
}
