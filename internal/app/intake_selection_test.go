package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"formal-gates/internal/coordination"
	"formal-gates/internal/settings"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/testkit"
)

func publishSelectionIntake(t *testing.T, root string) (IntakeConfirmationReceipt, string) {
	t.Helper()
	preview, err := PrepareIntake(root, "requirements.md", "", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := IdentifyIntake(&preview.IntakeCandidate); err != nil {
		t.Fatal(err)
	}
	if err := CompleteIntakeClarification(&preview.IntakeCandidate); err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(root, ".gates", "tmp", "intake")
	intakePath, _, err := SaveOriginalCandidate(directory, preview.IntakeCandidate)
	if err != nil {
		t.Fatal(err)
	}
	return preview.IntakeCandidate, intakePath
}

func TestStartRequiresSeparateSelectionForPublishedIntake(t *testing.T) {
	root := t.TempDir()
	verifiedStartFixture(t, root)
	receipt, candidate := publishSelectionIntake(t, root)
	configuration, err := StartConfiguration(root, "")
	if err != nil {
		t.Fatal(err)
	}
	options := StartOptions{Root: testkit.WithVCSRunner(root, testkit.NewFrozenGitRepo()), ArtifactRoot: root, Admission: testAdmission(t, root, "selection-runtime", "sha256:package", fixtureProvider), Request: StartRequest{RunID: "selected-intake", BaseSnapshot: testkit.FrozenSnapshot, IntakeConfirmationReceipt: receipt}}
	assertUnselected := func(options StartOptions) {
		t.Helper()
		_, _, err := testDependencies().Start(options)
		if err == nil || !strings.Contains(err.Error(), IntakeSelectionRequired) {
			t.Fatalf("unselected start: %v", err)
		}
		if _, err := os.Stat(filepath.Join(root, EngineNamespace, options.Request.RunID)); !os.IsNotExist(err) {
			t.Fatalf("unselected start created run: %v", err)
		}
	}
	assertUnselected(options)
	options.Configuration = configuration.ConfigurationName
	assertUnselected(options)
	options.Settings = &configuration
	assertUnselected(options)
	selection, err := SelectIntake(context.Background(), root, candidate, configuration.ConfigurationName, func(IntakeSelection, settings.Effective, IntakePreview) error { return nil }, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	other, _ := publishSelectionIntake(t, root)
	if other.IntakeID == receipt.IntakeID {
		t.Fatal("same material reused a prior intake identity")
	}
	otherOptions := options
	otherOptions.Request.RunID = "other-intake"
	otherOptions.Request.IntakeConfirmationReceipt = other
	assertUnselected(otherOptions)
	f, run, err := testDependencies().Start(options)
	if err != nil || run.Status != "ACTIVE" {
		t.Fatalf("selected start: %s %v", run.Status, err)
	}
	body, err := os.ReadFile(filepath.Join(f.stateDir, "request.json"))
	if err != nil {
		t.Fatal(err)
	}
	var request StartRequest
	if err := json.Unmarshal(body, &request); err != nil {
		t.Fatal(err)
	}
	if request.IntakeSelection == nil || !reflect.DeepEqual(*request.IntakeSelection, selection) || !reflect.DeepEqual(request.IntakeConfirmationReceipt, receipt) {
		t.Fatalf("selection snapshot or original receipt changed: %+v", request)
	}
}

func TestStartedIntakeCannotSelectAnotherRunAfterAbort(t *testing.T) {
	root := t.TempDir()
	verifiedStartFixture(t, root)
	receipt, candidate := publishSelectionIntake(t, root)
	configuration, err := StartConfiguration(root, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := CheckIntakeSelection(root, candidate, "", ""); err == nil || !strings.Contains(err.Error(), "explicitly select this intake before startup") {
		t.Fatalf("unselected intake lacks a readable reason: %v", err)
	}
	choose := func() {
		t.Helper()
		if _, err := SelectIntake(context.Background(), root, candidate, configuration.ConfigurationName, func(IntakeSelection, settings.Effective, IntakePreview) error { return nil }, nil, ""); err != nil {
			t.Fatal(err)
		}
	}
	choose()
	options := StartOptions{Root: testkit.WithVCSRunner(root, testkit.NewFrozenGitRepo()), ArtifactRoot: root, Admission: testAdmission(t, root, "used-intake", "sha256:package", fixtureProvider), Request: StartRequest{RunID: "used-intake", BaseSnapshot: testkit.FrozenSnapshot, IntakeConfirmationReceipt: receipt}}
	// A request payload alone is not a successfully established run.
	prefix := filepath.Join(root, EngineNamespace, "incomplete")
	if err := os.MkdirAll(prefix, 0700); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONAtomic(filepath.Join(prefix, "request.json"), StartRequest{IntakeSelection: &IntakeSelection{IntakeID: receipt.IntakeID}}); err != nil {
		t.Fatal(err)
	}
	if runID, err := IntakeRun(root, receipt.IntakeID); err != nil || runID != "" {
		t.Fatal("incomplete prefix consumed intake", runID, err)
	}
	// A damaged record of another run does not stand in the way of a new intake.
	damaged := filepath.Join(root, EngineNamespace, "damaged")
	if err := os.MkdirAll(damaged, 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"request.json", "terminal-summary.json"} {
		if err := os.WriteFile(filepath.Join(damaged, name), []byte(`{"runId":`), 0600); err != nil {
			t.Fatal(err)
		}
	}
	f, _, err := testDependencies().Start(options)
	if err != nil {
		t.Fatal(err)
	}
	assertUsed := func() {
		t.Helper()
		if runID, err := IntakeRun(root, receipt.IntakeID); err != nil || runID == "" {
			t.Fatal("established startup did not consume intake", runID, err)
		}
		options.Request.RunID = "another-run"
		if _, _, err := testDependencies().Start(options); err == nil || !strings.Contains(err.Error(), "该受理已启动 run used-intake") {
			t.Fatalf("historical selection started another run: %v", err)
		}
		called := false
		if _, err := SelectIntake(context.Background(), root, candidate, configuration.ConfigurationName, func(IntakeSelection, settings.Effective, IntakePreview) error {
			called = true
			return nil
		}, nil, ""); err == nil || called || !strings.Contains(err.Error(), "如需继续请打开该 run；如需新 run 请重新预检并选择") {
			t.Fatalf("used intake opened another selection or lost its recovery guidance: called=%t err=%v", called, err)
		}
		if _, err := os.Stat(filepath.Join(root, EngineNamespace, options.Request.RunID)); !os.IsNotExist(err) {
			t.Fatal("rejected historical choice created startup files", err)
		}
	}
	assertUsed()
	if run, err := abortVerifiedRun(t, f); err != nil || run.Status != "ABORTED" {
		t.Fatal("abort did not retain terminal startup evidence", run.Status, err)
	}
	assertUsed()
	if _, err := CheckIntakeSelection(root, candidate, "", ""); err == nil || !strings.Contains(err.Error(), "该受理已启动 run used-intake") {
		t.Fatalf("historical selection was reported as current: %v", err)
	}
}

func TestConcurrentStartsConsumeIntakeOnce(t *testing.T) {
	root := t.TempDir()
	verifiedStartFixture(t, root)
	receipt, candidate := publishSelectionIntake(t, root)
	configuration, err := StartConfiguration(root, "")
	if err != nil {
		t.Fatal(err)
	}
	selection, err := SelectIntake(context.Background(), root, candidate, configuration.ConfigurationName, func(IntakeSelection, settings.Effective, IntakePreview) error { return nil }, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	admission := testAdmission(t, root, "concurrent-intake", "sha256:package", fixtureProvider)
	type result struct {
		id  string
		f   *Application
		run Run
		err error
	}
	ready := make(chan struct{})
	results := make(chan result, 2)
	for _, id := range []string{"selected-one", "selected-two"} {
		go func(id string) {
			<-ready
			f, run, err := testDependencies().Start(StartOptions{Root: testkit.WithVCSRunner(root, testkit.NewFrozenGitRepo()), ArtifactRoot: root, Configuration: configuration.ConfigurationName, Admission: admission, Request: StartRequest{RunID: id, BaseSnapshot: testkit.FrozenSnapshot, IntakeConfirmationReceipt: receipt}})
			results <- result{id: id, f: f, run: run, err: err}
		}(id)
	}
	close(ready)
	var winner *Application
	for range 2 {
		item := <-results
		if item.err != nil {
			if !strings.Contains(item.err.Error(), IntakeSelectionRequired) || !strings.Contains(item.err.Error(), "该受理已启动 run selected-") {
				t.Fatalf("duplicate intake startup failed for another reason: %v", item.err)
			}
			for _, path := range []string{filepath.Join(root, EngineNamespace, item.id), startIntentPath(root, item.id)} {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatalf("duplicate intake startup left files at %s: %v", path, err)
				}
			}
			continue
		}
		if winner != nil || item.f == nil || item.run.RunID != item.id || item.run.Status != "ACTIVE" {
			t.Fatalf("one intake did not establish exactly one active run: %+v", item)
		}
		winner = item.f
	}
	if winner == nil {
		t.Fatal("neither concurrent startup established its run")
	}
	request, err := winner.request()
	if err != nil || request.IntakeSelection == nil || !reflect.DeepEqual(*request.IntakeSelection, selection) || !reflect.DeepEqual(request.IntakeConfirmationReceipt, receipt) {
		t.Fatalf("winning startup lost its original selection or intake: %+v %v", request, err)
	}
	if runID, err := IntakeRun(root, receipt.IntakeID); err != nil || runID == "" {
		t.Fatalf("winning startup did not consume its intake: %q %v", runID, err)
	}
	reopened, err := testDependencies().Open(root, winner.runID)
	if err != nil {
		t.Fatal(err)
	}
	run, err := reopened.Drive()
	if err != nil || run.RunID != winner.runID || run.Status != "ACTIVE" {
		t.Fatalf("consumed intake blocked its established run after reopen: %+v %v", run, err)
	}
}

func TestIntakeSelectionRejectsDifferentConfigurationAndOriginalCandidate(t *testing.T) {
	root := t.TempDir()
	verifiedStartFixture(t, root)
	receipt, candidate := publishSelectionIntake(t, root)
	configuration, err := StartConfiguration(root, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := SelectIntake(context.Background(), root, candidate, configuration.ConfigurationName, func(IntakeSelection, settings.Effective, IntakePreview) error { return nil }, nil, ""); err != nil {
		t.Fatal(err)
	}
	configuration.ConfigurationName = "different"
	options := StartOptions{Root: testkit.WithVCSRunner(root, testkit.NewFrozenGitRepo()), Settings: &configuration, ArtifactRoot: root, Admission: testAdmission(t, root, "choice-mismatch", "sha256:package", fixtureProvider), Request: StartRequest{RunID: "choice-mismatch", BaseSnapshot: testkit.FrozenSnapshot, IntakeConfirmationReceipt: receipt}}
	if _, _, err := testDependencies().Start(options); err == nil || !strings.Contains(err.Error(), IntakeSelectionRequired) {
		t.Fatalf("different configuration reused choice: %v", err)
	}
	configuration, err = StartConfiguration(root, "")
	if err != nil {
		t.Fatal(err)
	}
	other, _ := publishSelectionIntake(t, root)
	body, _ := json.Marshal(other)
	if err := WriteOriginalPayload(candidate, body, false); err != nil {
		t.Fatal(err)
	}
	if _, _, err := testDependencies().Start(options); err == nil || !strings.Contains(err.Error(), IntakeSelectionRequired) {
		t.Fatalf("wrong intake reused choice: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, EngineNamespace, options.Request.RunID)); !os.IsNotExist(err) {
		t.Fatalf("rejected choice created a run: %v", err)
	}
}

func TestIntakeSelectionRequiresCurrentInteractionAndConfiguration(t *testing.T) {
	for _, operation := range []string{"no-interaction", "decline", "configuration-change", "material-change", "other-selection"} {
		t.Run(operation, func(t *testing.T) {
			root, home := t.TempDir(), t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			verifiedStartFixture(t, root)
			receipt, candidate := publishSelectionIntake(t, root)
			effective, err := StartConfiguration(root, "")
			if err != nil {
				t.Fatal(err)
			}
			path, _ := intakeSelectionPath(root, receipt.IntakeID)
			var winner IntakeSelection
			confirm := func(choice IntakeSelection, configuration settings.Effective, preview IntakePreview) error {
				if choice.IntakeID != receipt.IntakeID || choice.Candidate != candidate || choice.Configuration != effective.ConfigurationName ||
					!reflect.DeepEqual(configuration.Configuration, effective.Configuration) || !reflect.DeepEqual(preview.IntakeCandidate, receipt) {
					t.Fatal("interaction lost its original candidate, material versions or saved configuration")
				}
				switch operation {
				case "decline":
					return errors.New("user declined")
				case "configuration-change":
					_, err := settings.EditConfiguration(root, home, "project", effective.ConfigurationName, nil, func(config *settings.Configuration) error {
						config.RoundLimits = map[string]int{"product-review": 5}
						return nil
					})
					return err
				case "material-change":
					return os.WriteFile(filepath.Join(root, "requirements.md"), []byte("changed material"), 0600)
				case "other-selection":
					_, err := settings.SaveConfiguration(root, home, "project", "other", effective.ConfigurationName, nil)
					if err != nil {
						return err
					}
					winner, err = SelectIntake(context.Background(), root, candidate, "other", func(IntakeSelection, settings.Effective, IntakePreview) error { return nil }, nil, "")
					return err
				}
				return nil
			}
			if operation == "no-interaction" {
				confirm = nil
			}
			if _, err := SelectIntake(context.Background(), root, candidate, effective.ConfigurationName, confirm, nil, ""); err == nil {
				t.Fatal("uncompleted or stale interaction recorded a selection")
			}
			body, err := os.ReadFile(path)
			if operation == "other-selection" {
				var saved IntakeSelection
				if err != nil || json.Unmarshal(body, &saved) != nil || saved != winner {
					t.Fatal("late interaction overwrote the completed selection", string(body), err)
				}
			} else if !os.IsNotExist(err) {
				t.Fatal("rejected interaction wrote selection", string(body), err)
			}
		})
	}
}

func TestStartRejectsMaterialOnlyAndChangedConfigurationSelections(t *testing.T) {
	for _, weak := range []bool{true, false} {
		t.Run(fmt.Sprint(weak), func(t *testing.T) {
			root, home := t.TempDir(), t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			verifiedStartFixture(t, root)
			receipt, candidate := publishSelectionIntake(t, root)
			effective, err := StartConfiguration(root, "")
			if err != nil {
				t.Fatal(err)
			}
			chosen, err := SelectIntake(context.Background(), root, candidate, effective.ConfigurationName, func(IntakeSelection, settings.Effective, IntakePreview) error { return nil }, nil, "")
			if err != nil {
				t.Fatal(err)
			}
			path, _ := intakeSelectionPath(root, receipt.IntakeID)
			if weak {
				chosen.Digest, _ = IntakeDigest(receipt)
				body, _ := json.Marshal(chosen)
				if err := WriteOriginalPayload(path, body, false); err != nil {
					t.Fatal(err)
				}
			} else {
				if _, err := settings.EditConfiguration(root, home, "project", effective.ConfigurationName, nil, func(config *settings.Configuration) error {
					config.RoundLimits = map[string]int{"product-review": 5}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := CheckIntakeSelection(root, candidate, effective.ConfigurationName, ""); err == nil || !strings.Contains(err.Error(), IntakeSelectionRequired) {
				t.Fatal("invalid selection passed read validation", err)
			}
			options := StartOptions{Root: testkit.WithVCSRunner(root, testkit.NewFrozenGitRepo()), ArtifactRoot: root, Admission: testAdmission(t, root, "selected-runtime", "sha256:package", fixtureProvider), Request: StartRequest{RunID: "unselected", BaseSnapshot: testkit.FrozenSnapshot, IntakeConfirmationReceipt: receipt}}
			if _, _, err := testDependencies().Start(options); err == nil || !strings.Contains(err.Error(), IntakeSelectionRequired) {
				t.Fatal("invalid selection started run", err)
			}
			for _, path := range []string{filepath.Join(root, EngineNamespace, "unselected"), startIntentPath(root, "unselected"), filepath.Join(root, ".gates", "run-locks", "unselected.lock")} {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatal("invalid selection reached run side effect", path, err)
				}
			}
			if _, err := SelectIntake(context.Background(), root, candidate, effective.ConfigurationName, func(IntakeSelection, settings.Effective, IntakePreview) error { return nil }, nil, ""); err != nil {
				t.Fatal(err)
			}
			if _, err := CheckIntakeSelection(root, candidate, effective.ConfigurationName, ""); err != nil {
				t.Fatal("fresh selection did not survive reread", err)
			}
			_, run, err := testDependencies().Start(options)
			if err != nil || run.Status != "ACTIVE" {
				t.Fatal("freshly selected current configuration failed", run.Status, err)
			}
		})
	}
}

func TestIntakeSelectionCancellationDuringCommitPreservesPriorChoice(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	verifiedStartFixture(t, root)
	receipt, candidate := publishSelectionIntake(t, root)
	current, err := StartConfiguration(root, "")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var unlock func()
	_, err = SelectIntake(ctx, root, candidate, current.ConfigurationName, func(IntakeSelection, settings.Effective, IntakePreview) error {
		var err error
		unlock, err = coordination.AcquirePath(filepath.Join(root, ".gates", "config.json.lock"), "configuration edit")
		if err != nil {
			return err
		}
		cancel()
		unlock()
		return nil
	}, nil, "")

	if !errors.Is(err, context.Canceled) {
		t.Fatal("cancelled selection committed", err)
	}
	path, _ := intakeSelectionPath(root, receipt.IntakeID)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("cancelled interaction persisted selection", err)
	}
}

func TestParallelIntakeInteractionsPreserveCompletedSelection(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	verifiedStartFixture(t, root)
	receipt, candidate := publishSelectionIntake(t, root)
	effective, err := StartConfiguration(root, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := settings.SaveConfiguration(root, home, "project", "other", effective.ConfigurationName, nil); err != nil {
		t.Fatal(err)
	}
	opened, release := make(chan struct{}), make(chan struct{})
	finished := make(chan error, 1)
	go func() {
		_, err := SelectIntake(context.Background(), root, candidate, effective.ConfigurationName, func(IntakeSelection, settings.Effective, IntakePreview) error { close(opened); <-release; return nil }, nil, "")
		finished <- err
	}()
	<-opened
	winner, err := SelectIntake(context.Background(), root, candidate, "other", func(IntakeSelection, settings.Effective, IntakePreview) error { return nil }, nil, "")
	if err != nil {
		close(release)
		t.Fatal(err)
	}
	close(release)
	if err := <-finished; err == nil || !strings.Contains(err.Error(), IntakeSelectionRequired) {
		t.Fatal("late parallel choice was accepted", err)
	}
	path, _ := intakeSelectionPath(root, receipt.IntakeID)
	body, err := os.ReadFile(path)
	var saved IntakeSelection
	if err != nil || json.Unmarshal(body, &saved) != nil || saved != winner {
		t.Fatal("parallel choice changed committed evidence", string(body), err)
	}
}

func TestStartRejectsChangedSelectionMaterialWithoutArtifactOverride(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	verifiedStartFixture(t, root)
	receipt, candidate := publishSelectionIntake(t, root)
	effective, err := StartConfiguration(root, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := SelectIntake(context.Background(), root, candidate, effective.ConfigurationName, func(IntakeSelection, settings.Effective, IntakePreview) error { return nil }, nil, ""); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "requirements.md"), []byte(validationDocument+"\nchanged requirements"), 0600); err != nil {
		t.Fatal(err)
	}
	options := StartOptions{Root: testkit.WithVCSRunner(root, testkit.NewFrozenGitRepo()), Admission: testAdmission(t, root, "material-runtime", "sha256:package", fixtureProvider), Request: StartRequest{RunID: "changed-material", BaseSnapshot: testkit.FrozenSnapshot, IntakeConfirmationReceipt: receipt}}
	if _, _, err := testDependencies().Start(options); err == nil {
		t.Fatal("direct startup accepted changed material without artifact override")
	}
	if _, err := os.Stat(filepath.Join(root, EngineNamespace, options.Request.RunID)); !os.IsNotExist(err) {
		t.Fatal("changed material created run", err)
	}
}
