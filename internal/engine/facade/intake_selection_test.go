package facade

import (
	"encoding/json"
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
	position, err := SaveOriginalCandidate(directory, preview.IntakeCandidate)
	if err != nil {
		t.Fatal(err)
	}
	paths, err := OriginalPayloadPaths(directory)
	if err != nil {
		t.Fatal(err)
	}
	return preview.IntakeCandidate, paths[position-1]
}

func TestStartRequiresSeparateSelectionForPublishedIntake(t *testing.T) {
	root := t.TempDir()
	verifiedStartFixture(t, root)
	receipt, candidate := publishSelectionIntake(t, root)
	configuration, err := StartConfiguration(root, "")
	if err != nil {
		t.Fatal(err)
	}
	options := StartOptions{Root: root, ArtifactRoot: root, VCSRunner: testkit.NewFrozenGitRepo(), Admission: testAdmission(t, root, "selection-runtime", "sha256:package", DefaultProvider), Request: StartRequest{RunID: "selected-intake", BaseSnapshot: testkit.FrozenSnapshot, IntakeConfirmationReceipt: receipt}}
	assertUnselected := func(options StartOptions) {
		t.Helper()
		_, _, err := Start(options)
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
	selection, err := SelectIntake(root, candidate, configuration.ConfigurationName)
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
	f, run, err := Start(options)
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

func TestIntakeSelectionRejectsDifferentConfigurationAndOriginalCandidate(t *testing.T) {
	root := t.TempDir()
	verifiedStartFixture(t, root)
	receipt, candidate := publishSelectionIntake(t, root)
	configuration, err := StartConfiguration(root, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := SelectIntake(root, candidate, configuration.ConfigurationName); err != nil {
		t.Fatal(err)
	}
	configuration.ConfigurationName = "different"
	options := StartOptions{Root: root, Settings: &configuration, ArtifactRoot: root, VCSRunner: testkit.NewFrozenGitRepo(), Admission: testAdmission(t, root, "choice-mismatch", "sha256:package", DefaultProvider), Request: StartRequest{RunID: "choice-mismatch", BaseSnapshot: testkit.FrozenSnapshot, IntakeConfirmationReceipt: receipt}}
	if _, _, err := Start(options); err == nil || !strings.Contains(err.Error(), IntakeSelectionRequired) {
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
	if _, _, err := Start(options); err == nil || !strings.Contains(err.Error(), IntakeSelectionRequired) {
		t.Fatalf("wrong intake reused choice: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, EngineNamespace, options.Request.RunID)); !os.IsNotExist(err) {
		t.Fatalf("rejected choice created a run: %v", err)
	}
}
