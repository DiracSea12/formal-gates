package app

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/coordination"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/lifecycle"
	"formal-gates/internal/settings"
)

func configurationBindingIntake(t *testing.T, root string) IntakeConfirmationReceipt {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, "requirements.md"), []byte(validationDocument), 0600); err != nil {
		t.Fatal(err)
	}
	preview, err := prepareIdentifiedIntake(t, root, "requirements.md", "", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	return preview.IntakeCandidate
}

// Configuration edits occur while startup resolves its native base, before
// the original configuration lock commits the selected binding.
type configurationChangeRunner struct {
	vcs.Runner
	change func() error
}

func (r *configurationChangeRunner) Run(dir, command string, args ...string) (string, error) {
	if change := r.change; change != nil {
		r.change = nil
		if err := change(); err != nil {
			return "", err
		}
	}
	return r.Runner.Run(dir, command, args...)
}

func waitForConfigurationWindow(t *testing.T, path string, finished <-chan error) {
	t.Helper()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	for {
		select {
		case err := <-finished:
			t.Fatalf("operation did not wait in its configuration window: %v", err)
		case <-deadline.C:
			t.Fatal("operation did not acquire its configuration window")
		case <-ticker.C:
			release, err := coordination.AcquirePath(path, "observe configuration window")
			if err == nil {
				release()
				continue
			}
			var held *coordination.LockHeldError
			if !errors.As(err, &held) {
				t.Fatal(err)
			}
			return
		}
	}
}

func TestConfigurationChangesRejectACommittingStart(t *testing.T) {
	for _, operation := range []string{"delete", "rename"} {
		t.Run(operation, func(t *testing.T) {
			root, home := t.TempDir(), t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			admission := testAdmission(t, root, "candidate", "sha256:package", fixtureProvider)
			verifiedStartFixture(t, root)
			effective, err := settings.Load(root, home)
			if err != nil {
				t.Fatal(err)
			}
			name := effective.ConfigurationName
			receipt := configurationBindingIntake(t, root)
			selectOriginalIntake(t, StartOptions{Root: root, Configuration: name, Request: StartRequest{IntakeConfirmationReceipt: receipt}})
			releaseAdmission, err := coordination.AcquirePath(admission.RegistryPath+".lock", "installation write")
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if releaseAdmission != nil {
					releaseAdmission()
				}
			}()
			started := make(chan error, 1)
			go func() {
				_, _, err := testDependencies().Start(StartOptions{Root: testkit.WithVCSRunner(root, testkit.NewFrozenGitRepo()), ArtifactRoot: root, Configuration: name, Admission: admission, Request: StartRequest{
					RunID: "binding-start", BaseSnapshot: testkit.FrozenSnapshot, IntakeConfirmationReceipt: receipt,
				}})
				started <- err
			}()
			userLock := filepath.Join(home, ".config", "formal-gates", "config.json.lock")
			waitForConfigurationWindow(t, userLock, started)
			changed := make(chan error, 1)
			go func() {
				resolveBindings := func() (map[string][]string, error) { return testDependencies().BoundConfigurations(root) }
				var err error
				if operation == "delete" {
					_, err = settings.DeleteConfiguration(root, home, "project", name, resolveBindings, effective.Revisions)
				} else {
					_, err = settings.RenameConfiguration(root, home, "project", name, "新名称", resolveBindings, effective.Revisions)
				}
				changed <- err
			}()
			releaseAdmission()
			releaseAdmission = nil
			select {
			case err := <-started:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("startup deadlocked with configuration edit")
			}
			select {
			case err := <-changed:
				if err == nil || !strings.Contains(err.Error(), "bound to unfinished runs binding-start") {
					t.Fatalf("%s did not reject the committed binding: %v", operation, err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("configuration edit deadlocked with startup")
			}
			reopened, err := testDependencies().Open(root, "binding-start")
			if err != nil {
				t.Fatal(err)
			}
			run, err := reopened.Show()
			if err != nil || run.Status != "ACTIVE" || run.Configuration.Name != name {
				t.Fatalf("bound run changed: status=%s binding=%q error=%v", run.Status, run.Configuration.Name, err)
			}
			bindings, err := testDependencies().BoundConfigurations(root)
			if err != nil || !reflect.DeepEqual(bindings, map[string][]string{name: {"binding-start"}}) {
				t.Fatalf("unexpected unfinished bindings: %v %v", bindings, err)
			}
			for boundName := range bindings {
				if _, err := configurationLibrary(root)(boundName); err != nil {
					t.Fatal("unfinished binding is not in the library", err)
				}
			}
		})
	}
}

func TestConfigurationChangesPrecedeAWaitingStart(t *testing.T) {
	for _, operation := range []string{"delete", "rename"} {
		t.Run(operation, func(t *testing.T) {
			root, home := t.TempDir(), t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			admission := testAdmission(t, root, "candidate", "sha256:package", fixtureProvider)
			if _, err := settings.SaveConfiguration(root, home, "project", "工作", "", nil); err != nil {
				t.Fatal(err)
			}
			if _, err := settings.UseConfiguration(root, home, "project", "工作", nil); err != nil {
				t.Fatal(err)
			}
			verifiedStartFixture(t, root)
			options := StartOptions{Root: testkit.WithVCSRunner(root, testkit.NewFrozenGitRepo()), ArtifactRoot: root, Configuration: "工作", Admission: admission, Request: StartRequest{
				RunID: "configured-start", BaseSnapshot: testkit.FrozenSnapshot, IntakeConfirmationReceipt: configurationBindingIntake(t, root),
			}}
			selectOriginalIntake(t, options)
			revisions, err := settings.Revisions(root, home)
			if err != nil {
				t.Fatal(err)
			}
			projectLock := filepath.Join(root, ".gates", "config.json.lock")
			releaseProject, err := coordination.AcquirePath(projectLock, "configuration edit")
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if releaseProject != nil {
					releaseProject()
				}
			}()
			changed := make(chan error, 1)
			go func() {
				resolveBindings := func() (map[string][]string, error) { return testDependencies().BoundConfigurations(root) }
				var err error
				if operation == "delete" {
					_, err = settings.DeleteConfiguration(root, home, "project", "工作", resolveBindings, revisions)
				} else {
					_, err = settings.RenameConfiguration(root, home, "project", "工作", "新名称", resolveBindings, revisions)
				}
				changed <- err
			}()
			waitForConfigurationWindow(t, filepath.Join(home, ".config", "formal-gates", "config.json.lock"), changed)
			resolved := make(chan struct{})
			testkit.WithVCSRunner(options.Root, &configurationChangeRunner{Runner: testkit.NewFrozenGitRepo(), change: func() error {
				close(resolved)
				return nil
			}})
			started := make(chan error, 1)
			go func() {
				_, _, err := testDependencies().Start(options)
				started <- err
			}()
			select {
			case <-resolved:
			case err := <-started:
				t.Fatalf("startup failed before resolving its native base: %v", err)
			case <-time.After(10 * time.Second):
				t.Fatal("startup did not reach its native base before binding")
			}
			releaseProject()
			releaseProject = nil
			select {
			case err := <-changed:
				if err != nil {
					t.Fatal("configuration change failed", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("configuration change deadlocked with startup")
			}
			select {
			case err = <-started:
			case <-time.After(10 * time.Second):
				t.Fatal("startup deadlocked with configuration change")
			}
			if err == nil || !strings.Contains(err.Error(), "工作") || !strings.Contains(err.Error(), "does not exist") {
				t.Fatalf("stale startup was not rejected: %v", err)
			}
			for _, path := range []string{filepath.Join(root, EngineNamespace, options.Request.RunID), startIntentPath(root, options.Request.RunID)} {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatalf("rejected startup left %s: %v", path, err)
				}
			}
			if _, err := settings.SaveConfiguration(root, home, "project", "工作", "", nil); err != nil {
				t.Fatal(err)
			}
			if _, err := settings.UseConfiguration(root, home, "project", "工作", nil); err != nil {
				t.Fatal(err)
			}
			verifiedStartFixture(t, root)
			f, run, err := startWithSelectedIntake(t, options)
			if err != nil || run.Status != "ACTIVE" || run.Configuration.Name != "工作" {
				t.Fatalf("same-path restart failed: status=%s binding=%q error=%v", run.Status, run.Configuration.Name, err)
			}
			snapshot, err := f.engine.Load()
			if err != nil || snapshot.State.ConfigurationName() != "工作" || len(snapshot.State.AppliedConfigurations) == 0 {
				t.Fatal("startup did not persist its binding and initial application", err)
			}
		})
	}
}

func TestStartRevalidatesSelectionAndInitialApplicationBeforeBinding(t *testing.T) {
	for _, disableAll := range []bool{false, true} {
		t.Run(fmt.Sprintf("selection-disabled=%t", disableAll), func(t *testing.T) {
			root, home := t.TempDir(), t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			admission := testAdmission(t, root, "candidate", "sha256:package", fixtureProvider)
			verifiedStartFixture(t, root)
			effective, err := settings.Load(root, home)
			if err != nil {
				t.Fatal(err)
			}
			updated := settings.CloneConfiguration(effective.Configuration)
			updated.RoundLimits = map[string]int{"product-review": 5}
			if disableAll {
				updated.FlowSelection = &settings.FlowSelection{Disabled: []string{"product-review", "start-readiness", "development", "qa", "gate", "repair"}}
			}
			options := StartOptions{Root: testkit.WithVCSRunner(root, testkit.NewFrozenGitRepo()), ArtifactRoot: root, Configuration: effective.ConfigurationName, Admission: admission, Request: StartRequest{
				RunID: "confirmed-start", BaseSnapshot: testkit.FrozenSnapshot, IntakeConfirmationReceipt: configurationBindingIntake(t, root),
			}}
			testkit.WithVCSRunner(options.Root, &configurationChangeRunner{Runner: testkit.NewFrozenGitRepo(), change: func() error {
				_, err := settings.EditConfiguration(root, home, "project", effective.ConfigurationName, nil, func(configuration *settings.Configuration) error {
					*configuration = updated
					return nil
				})
				if err != nil {
					return err
				}
				fields, err := settings.EditableFields(effective)
				if err != nil {
					return err
				}
				for _, field := range fields {
					if field.Name == "capacity" {
						_, err = settings.EditField(root, home, "project", field.Position, "12", false, nil)
						return err
					}
				}
				return fmt.Errorf("capacity field is missing")
			}})
			_, _, err = startWithSelectedIntake(t, options)
			if err == nil || !strings.Contains(err.Error(), IntakeSelectionRequired) {
				t.Fatal("changed configuration reused its completed intake choice", err)
			}
			for _, path := range []string{filepath.Join(root, EngineNamespace, options.Request.RunID), startIntentPath(root, options.Request.RunID)} {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatal("changed selection left startup state", path, err)
				}
			}
			if disableAll {
				return
			}
			options.Settings = &effective
			f, _, err := startWithSelectedIntake(t, options)
			if err != nil {
				t.Fatal("fresh current selection failed", err)
			}

			snapshot, err := f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(snapshot.State.AppliedConfigurations[0].Configuration, updated) ||
				snapshot.State.Settings.Values.Capacity != effective.Values.Capacity {
				t.Fatal("startup lost the current initial application or changed frozen values")
			}
		})
	}
}

func TestStartResolvesNativeBaseBeforeBindingItsConfiguration(t *testing.T) {
	requireEndToEnd(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	original, root := workerMaterialFacade(t)
	request, err := original.request()
	if err != nil {
		t.Fatal(err)
	}
	request.RunID, request.FlowSelection = "confirmed-start", nil
	preview, err := prepareIdentifiedIntake(t, root, "requirements.md", "", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	request.IntakeConfirmationReceipt, request.IntakeSelection = preview.IntakeCandidate, nil
	resolutions := 0
	_, _, err = startWithSelectedIntake(t, StartOptions{Root: testkit.WithVCSRunner(root, &configurationChangeRunner{Runner: vcs.ExecRunner{}, change: func() error {
		resolutions++
		for _, path := range []string{
			filepath.Join(home, ".config", "formal-gates", "config.json.lock"),
			filepath.Join(root, ".gates", "config.json.lock"),
		} {
			release, err := coordination.AcquirePath(path, "confirmation remains unlocked")
			if err != nil {
				return err
			}
			release()
		}
		_, err := settings.EditConfiguration(root, home, "project", "工作", nil, func(configuration *settings.Configuration) error {
			configuration.RoundLimits = map[string]int{"product-review": 5}
			return nil
		})
		return err
	}}), ArtifactRoot: root, Configuration: "工作", Admission: &original.admission, Request: request})
	if err == nil || !strings.Contains(err.Error(), IntakeSelectionRequired) || resolutions != 1 {
		t.Fatalf("changed configuration did not require reselection after native resolution: resolutions=%d error=%v", resolutions, err)
	}
	if _, err := os.Stat(filepath.Join(root, EngineNamespace, request.RunID)); !os.IsNotExist(err) {
		t.Fatal("changed configuration wrote run state", err)
	}
	options := StartOptions{Root: testkit.WithVCSRunner(root, vcs.ExecRunner{}), ArtifactRoot: root, Configuration: "工作", Admission: &original.admission, Request: request}
	// Business changes are observed through the runtime projection every consumer uses.
	native := vcs.New(root, nil).WithRuntimeFiles(lifecycle.VCSRuntimeFiles(vcs.RuntimeFiles{}))
	base, err := native.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	configurationPath := filepath.Join(root, ".gates", "config.json")
	configurationBefore, err := os.ReadFile(configurationPath)
	if err != nil {
		t.Fatal(err)
	}
	codePath := filepath.Join(root, "app.go")
	codeBefore, err := os.ReadFile(codePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(codePath, []byte("package main\nfunc main() { println(1) }\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := startWithSelectedIntake(t, options); err == nil || !strings.Contains(err.Error(), "unsubmitted") || !strings.Contains(err.Error(), "app.go") {
		t.Fatal("fresh selection bypassed an uncommitted code change", err)
	}
	for _, path := range []string{filepath.Join(root, EngineNamespace, request.RunID), startIntentPath(root, request.RunID)} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatal("uncommitted code created startup state", path, err)
		}
	}
	if err := os.WriteFile(codePath, codeBefore, 0600); err != nil {
		t.Fatal(err)
	}
	options.Request.BaseSnapshot = ""
	f, run, err := startWithSelectedIntake(t, options)
	if err != nil || run.Status != "ACTIVE" || run.Configuration.Name != "工作" {
		t.Fatal("fresh choice failed native startup", run.Status, err)
	}

	if head, err := native.Resolve(); err != nil || head != base || run.BaseSnapshot != base {
		t.Fatal("startup committed project configuration or changed the native base", head, run.BaseSnapshot, err)
	}
	if after, err := os.ReadFile(configurationPath); err != nil || !bytes.Equal(after, configurationBefore) {
		t.Fatal("startup changed project configuration", err)
	}
	if paths, err := native.ChangedPaths(); err != nil || len(paths) != 0 {
		t.Fatal("saved project configuration became a business input", paths, err)
	}
	snapshot, err := f.engine.Load()
	if err != nil || snapshot.State.ConfigurationName() != "工作" || snapshot.State.AppliedConfigurations[0].Configuration.RoundLimit("product-review") != 5 {
		t.Fatal("startup did not persist the current initial application", err)
	}
}

func TestStartRequiresAConfigurationBindingName(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	verifiedStartFixture(t, root)
	effective, err := settings.Load(root, home)
	if err != nil {
		t.Fatal(err)
	}
	effective.ConfigurationName = ""
	_, _, err = startWithSelectedIntake(t, StartOptions{Root: testkit.WithVCSRunner(root, testkit.NewFrozenGitRepo()), Settings: &effective, Admission: testAdmission(t, root, "candidate", "sha256:package", fixtureProvider), Request: StartRequest{
		RunID: "unnamed-start", BaseSnapshot: testkit.FrozenSnapshot, IntakeConfirmationReceipt: configurationBindingIntake(t, root),
	}})
	if err == nil || !strings.Contains(err.Error(), "configuration binding name is required") {
		t.Fatal("startup accepted an empty configuration binding", err)
	}
	if _, err := os.Stat(filepath.Join(root, EngineNamespace, "unnamed-start")); !os.IsNotExist(err) {
		t.Fatal("unnamed startup left run state", err)
	}
}
