package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/harness"
	"formal-gates/internal/settings"
)

func chooseCLIIntake(t *testing.T, root string, receipt *facade.IntakeConfirmationReceipt, configuration string) {
	t.Helper()
	if err := facade.CompleteIntakeClarification(receipt); err != nil {
		t.Fatal(err)
	}
	if receipt.IntakeID == "" {
		if err := facade.IdentifyIntake(receipt); err != nil {
			t.Fatal(err)
		}
	}
	candidate := filepath.Join(root, ".gates", "tmp", "intake-material-"+receipt.IntakeID+".json")
	if err := os.MkdirAll(filepath.Dir(candidate), 0700); err != nil {
		t.Fatal(err)
	}
	if err := saveWorkflowCandidate(candidate, *receipt); err != nil {
		t.Fatal(err)
	}
	if configuration == "" {
		effective, err := facade.StartConfiguration(root, "")
		if err != nil {
			t.Fatal(err)
		}
		configuration = effective.ConfigurationName
	}
	if _, err := facade.SelectIntake(context.Background(), root, candidate, configuration, func(facade.IntakeSelection, settings.Configuration) error { return nil }, nil, ""); err != nil {
		t.Fatal(err)
	}
}

func prepareCLIIntakeChoice(t *testing.T, root, requirement, solution string, artifacts []string, structured bool) (facade.IntakePreview, error) {
	t.Helper()
	preview, err := facade.PrepareIntake(root, requirement, solution, artifacts, structured)
	if err == nil {
		chooseCLIIntake(t, root, &preview.IntakeCandidate, "")
	}
	return preview, err
}

func TestIntakeChoiceSupportsRelativeProjectAndExactCandidate(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("LOCALAPPDATA", home)
	t.Setenv("XDG_CACHE_HOME", home)
	working, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chdir(working); err != nil {
			t.Error(err)
		}
	})
	root := "project"
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	mustWriteCLI(t, filepath.Join(root, "requirements.md"), cliStructuredRequirement("Select the displayed configuration for this intake."))
	for _, exact := range []bool{false, true} {
		var output bytes.Buffer
		args := []string{"--root", root, "--precheck", "--requirement", "requirements.md"}
		if exact {
			args = append(args, "--save-candidate", "candidate.json")
		}
		if _, err := runWorkflowStart(args, IO{Stdout: &output}); err != nil {
			t.Fatal(err)
		}
		var preview struct {
			Intake int `json:"intake"`
			facade.IntakePreview
		}
		if err := json.Unmarshal(output.Bytes(), &preview); err != nil {
			t.Fatal(err)
		}
		args = []string{"--root", root, "--configuration", settings.DefaultConfigurationName}
		if exact {
			args = append(args, "--intake-receipt", "candidate.json")
		} else {
			args = append(args, "--intake", strconv.Itoa(preview.Intake))
		}
		output.Reset()
		if _, err := runWorkflowSelect(args, IO{nativeForm: acceptIntakeForm, Stdout: &output}); err != nil {
			t.Fatal(err)
		}
		var selection facade.IntakeSelection
		if err := json.Unmarshal(output.Bytes(), &selection); err != nil {
			t.Fatal(err)
		}
		if selection.IntakeID != preview.IntakeCandidate.IntakeID || selection.Configuration != settings.DefaultConfigurationName || !filepath.IsAbs(selection.Candidate) {
			t.Fatalf("selection lost candidate identity: %+v", selection)
		}
		body, err := os.ReadFile(filepath.Join(root, ".gates", "tmp", "intake-selection", selection.IntakeID))
		if err != nil {
			t.Fatal(err)
		}
		var saved facade.IntakeSelection
		if err := json.Unmarshal(body, &saved); err != nil || !reflect.DeepEqual(saved, selection) {
			t.Fatalf("choice evidence: %+v %v", saved, err)
		}
	}
	if _, err := os.Stat(panelRecord(t)); !os.IsNotExist(err) {
		t.Fatalf("conversation selection created a panel record: %v", err)
	}
}

func TestPublicStartupRequiresIndependentIntakeSelection(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	cache := t.TempDir()
	t.Setenv("LOCALAPPDATA", cache)
	t.Setenv("XDG_CACHE_HOME", cache)
	root := t.TempDir()
	setIntakePanelPreference(t, root, false)
	startAdmittedEngineRun(t, root)
	saveReviewOnlyConfiguration(t, root)
	cliStartRepo(t, root)
	var output bytes.Buffer
	if _, err := runWorkflowStart([]string{"--root", root, "--precheck", "--clarification-complete", "--requirement", "requirements.md"}, IO{Stdout: &output}); err != nil {
		t.Fatal(err)
	}
	var intake struct {
		Intake int `json:"intake"`
		facade.IntakePreview
	}
	if err := json.Unmarshal(output.Bytes(), &intake); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadDir(filepath.Join(root, facade.EngineNamespace))
	if err != nil {
		t.Fatal(err)
	}
	arguments, _ := json.Marshal(map[string]any{"root": root, "intake": intake.Intake, "configuration": "仅评审"})
	if _, err := callConfirmationTool("confirm_start", arguments, IO{}, func(any) error { t.Fatal("native startup confirmation"); return nil }, "", ""); err == nil || !strings.Contains(err.Error(), facade.IntakeSelectionRequired) {
		t.Fatalf("MCP bypass: %v", err)
	}
	output.Reset()
	if _, err := runWorkflowStart([]string{"--root", root, "--intake", strconv.Itoa(intake.Intake), "--configuration", "仅评审", "--run-id", "unselected-cli"}, IO{Stdout: &output}); err == nil || !strings.Contains(err.Error(), facade.IntakeSelectionRequired) {
		t.Fatalf("CLI bypass: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, facade.EngineNamespace, "unselected-cli")); !os.IsNotExist(err) {
		t.Fatalf("CLI created run: %v", err)
	}
	after, err := os.ReadDir(filepath.Join(root, facade.EngineNamespace))
	if err != nil || len(after) != len(before) {
		t.Fatalf("unselected MCP/CLI changed runs: %v %v", after, err)
	}
	controller, err := newPanelController("")
	if err != nil {
		t.Fatal(err)
	}
	defer controller.Close()
	if _, err := callConfirmationTool("select_intake", arguments, IO{Context: context.Background(), panelCtl: controller}, acceptIntakeForm, "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(panelRecord(t)); !os.IsNotExist(err) {
		t.Fatalf("conversation selection opened service: %v", err)
	}
	result, err := callConfirmationTool("confirm_start", arguments, IO{}, func(any) error { t.Fatal("native startup confirmation"); return nil }, "", "")
	if err != nil {
		t.Fatalf("selected start: %v", err)
	}
	var view struct {
		RunID string `json:"runId"`
	}
	if err := json.Unmarshal(mustJSON(t, result), &view); err != nil || view.RunID == "" {
		t.Fatalf("start identity: %v %v", result, err)
	}
	body, err := os.ReadFile(filepath.Join(root, facade.EngineNamespace, view.RunID, "request.json"))
	if err != nil {
		t.Fatal(err)
	}
	var request facade.StartRequest
	if err := json.Unmarshal(body, &request); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(request.IntakeConfirmationReceipt.Artifacts, intake.IntakeCandidate.Artifacts) || request.IntakeConfirmationReceipt.IntakeID != intake.IntakeCandidate.IntakeID || request.IntakeSelection == nil || request.IntakeSelection.IntakeID != intake.IntakeCandidate.IntakeID || request.IntakeSelection.Configuration != "仅评审" {
		t.Fatalf("startup lost original intake/choice: %+v", request)
	}
	reopened, err := facade.Open(root, view.RunID)
	if err != nil {
		t.Fatal(err)
	}
	run, err := reopened.Show()
	if err != nil || run.Configuration.Name != "仅评审" {
		t.Fatalf("saved binding: %+v %v", run.Configuration, err)
	}
}

func acceptIntakeForm(value any) error {
	form, ok := value.(*harness.Form)
	if !ok {
		return fmt.Errorf("expected an intake selection form, got %T", value)
	}
	property, ok := form.RequestedSchema["properties"].(map[string]any)["choice"].(map[string]any)
	if !ok || !reflect.DeepEqual(property["enum"], []string{"select", "cancel"}) {
		return fmt.Errorf("unexpected selection form")
	}
	form.Action, form.Content = "accept", json.RawMessage(`{"choice":"select"}`)
	return nil
}
