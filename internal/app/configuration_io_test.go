package app

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/settings"
)

func TestSharedConfigurationRenameReportsCompleteScope(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	dependencies := testDependencies()
	value := settings.DefaultConfiguration()
	value.Gates = &[]string{"quality"}
	if _, err := settings.WriteConfiguration(root, home, "user", "previous", value, false, nil); err != nil {
		t.Fatal(err)
	}
	resolve := func() (map[string][]string, error) { return dependencies.BoundConfigurations(root) }
	rename := func(approve func(ConfigurationChange) error) error {
		_, err := settings.RenameConfiguration(root, home, "user", "previous", "restored", resolve, nil, dependencies.ConfigurationWriteGuard(root, approve))
		return err
	}
	var required *ConfigurationUserControlRequired
	if err := rename(nil); !errors.As(err, &required) {
		t.Fatal("rename did not request a scope-aware decision", err)
	}
	change := required.Change
	if change.Name != "previous" || len(change.Effects) != 1 || change.Effects[0].Configuration != "restored" ||
		!strings.Contains(change.Preview(), "删除或更名共享配置") || !strings.Contains(change.Preview(), "普通门从全部限制为：quality") {
		t.Fatal("the preview did not explain both removal and the new shared restrictions", change.Preview())
	}
	confirmed := 0
	if err := rename(func(current ConfigurationChange) error {
		confirmed++
		if current.Digest != change.Digest {
			t.Fatal("retry changed the original authorized scope", current.Preview())
		}
		return nil
	}); err != nil || confirmed != 1 {
		t.Fatal("the rename did not commit the complete original scope once", confirmed, err)
	}
	_, options, err := settings.LoadConfigurations(root, home)
	current, selectErr := settings.SelectConfiguration(options, "restored")
	_, previousErr := settings.SelectConfiguration(options, "previous")
	if err != nil || selectErr != nil || previousErr == nil || current.Configuration.Gates == nil || !slices.Equal(*current.Configuration.Gates, *value.Gates) {
		t.Fatal("rename did not retain the original restricted value", current, err, selectErr, previousErr)
	}
}

func TestConfigurationIOOpenAndShowPreserveFailureAndRecover(t *testing.T) {
	requireEndToEnd(t)
	f, root := workerMaterialFacade(t)
	if _, err := f.Drive(); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(root, ".gates", "config.json")
	saved := config + ".saved"
	if err := os.Rename(config, saved); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(config, 0700); err != nil {
		t.Fatal(err)
	}
	// A library path being replaced is a file-read failure, not invalid JSON.
	if _, err := f.Drive(); err != nil {
		t.Fatal(err)
	}
	reopened, err := testDependencies().Open(root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(f.stateDir, "state.json")
	before, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	for _, read := range []func() (workflow.NextResult, error){func() (workflow.NextResult, error) { run, err := reopened.Show(); return run.Next, err }, reopened.Next} {
		next, err := read()
		if err != nil || next.Wait == nil || next.Wait.Reason != workflow.WaitConfigurationUnavailable || !strings.Contains(next.Wait.Detail, config) {
			t.Fatal("read-only view hid the persistent file-read error", next, err)
		}
		after, err := os.ReadFile(statePath)
		if err != nil || !bytes.Equal(before, after) {
			t.Fatal("read-only Show/Next wrote the read failure", err)
		}
	}
	if _, err := reopened.Drive(); err != nil {
		t.Fatal(err)
	}
	stopped, err := reopened.engine.Load()
	if err != nil || stopped.State.ConfigurationReadFailure() == nil {
		t.Fatal("reopening lost the prior failure", err)
	}
	decisions := len(stopped.State.Decisions)
	if err := os.Remove(config); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(saved, config); err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.Drive(); err != nil {
		t.Fatal(err)
	}
	recovered, err := reopened.engine.Load()
	if err != nil || recovered.State.ConfigurationReadFailure() != nil || len(recovered.State.Decisions) != decisions {
		t.Fatal("recovery required a new user decision or retained the failure", err)
	}
	projected, err := reopened.engine.Project(runstate.Observation{})
	if err != nil || projected.Plan.Next.Wait != nil && projected.Plan.Next.Wait.Reason == workflow.WaitConfigurationUnavailable {
		t.Fatal("repaired library stayed stopped", err)
	}
}
