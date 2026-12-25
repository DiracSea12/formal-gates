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

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/harness"
	"formal-gates/internal/settings"
)

func chooseCLIIntake(t *testing.T, root string, receipt *app.IntakeConfirmationReceipt, configuration string) {
	t.Helper()
	if err := app.CompleteIntakeClarification(receipt); err != nil {
		t.Fatal(err)
	}
	if receipt.IntakeID == "" {
		if err := app.IdentifyIntake(receipt); err != nil {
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
		effective, err := app.StartConfiguration(root, "")
		if err != nil {
			t.Fatal(err)
		}
		configuration = effective.ConfigurationName
	}
	if _, err := app.SelectIntake(context.Background(), root, candidate, configuration, func(app.IntakeSelection, settings.Effective, app.IntakePreview) error { return nil }, nil, ""); err != nil {
		t.Fatal(err)
	}
}

// savedIntake is the newest intake a precheck saved, and its number.
func savedIntake(t *testing.T, root string) (app.IntakePreview, int) {
	t.Helper()
	paths, err := app.OriginalPayloadPaths(workflowPayloadDirectory(root, "", "intake"))
	if err != nil || len(paths) == 0 {
		t.Fatal("precheck saved no intake", err)
	}
	return readIntake(t, root, paths[len(paths)-1]), len(paths)
}

func prepareCLIIntakeChoice(t *testing.T, root, requirement, solution string, artifacts []string, structured bool) (app.IntakePreview, error) {
	t.Helper()
	preview, err := app.PrepareIntake(root, requirement, solution, artifacts, structured)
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
	commitWorkflowInputs(t, root)
	for _, exact := range []bool{false, true} {
		var output bytes.Buffer
		args := []string{"--root", root, "--precheck", "--requirement", "requirements.md"}
		if exact {
			args = append(args, "--save-candidate", "candidate.json")
		}
		if _, err := runWorkflowStart(args, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &output}); err != nil {
			t.Fatal(err)
		}
		var preview app.IntakePreview
		args = []string{"--root", root, "--configuration", settings.DefaultConfigurationName}
		if exact {
			preview = readIntake(t, root, "candidate.json")
			args = append(args, "--intake-receipt", "candidate.json")
		} else {
			var position int
			preview, position = repliedIntake(t, root, output.String())
			args = append(args, "--intake", strconv.Itoa(position))
		}
		output.Reset()
		if _, err := presentIntakeSelection(t, func(streams IO) (any, error) {
			return runWorkflowSelect(args, streams)
		}, IO{Application: testDependencies(), Services: testExecutionServices(), nativeForm: acceptIntakeForm, Stdout: &output}); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(output.String(), "用户已选择配置「"+settings.DefaultConfigurationName+"」") {
			t.Fatal("the choice was not confirmed", output.String())
		}
		var saved app.IntakeSelection
		err := readJSONFileInto(filepath.Join(root, ".gates", "tmp", "intake-selection", preview.IntakeCandidate.IntakeID), &saved)
		if err != nil || saved.IntakeID != preview.IntakeCandidate.IntakeID || saved.Configuration != settings.DefaultConfigurationName || !filepath.IsAbs(saved.Candidate) {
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
	startAdmittedEngineRunForHost(t, root, "codex", nil)
	saveReviewOnlyConfiguration(t, root)
	cliStartRepo(t, root)
	var output bytes.Buffer
	if _, err := runWorkflowStart([]string{"--root", root, "--precheck", "--clarification-complete", "--requirement", "requirements.md"}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &output}); err != nil {
		t.Fatal(err)
	}
	intake, position := repliedIntake(t, root, output.String())
	before, err := os.ReadDir(filepath.Join(root, app.EngineNamespace))
	if err != nil {
		t.Fatal(err)
	}
	arguments, _ := json.Marshal(map[string]any{"root": root, "intake": position, "configuration": "仅评审"})
	unproposed := mustJSON(t, map[string]any{"root": root, "intake": position})
	if _, err := callConfirmationTool("select_intake", unproposed, IO{Application: testDependencies(), Services: testExecutionServices()}, func(any) error { t.Fatal("a form without a proposal"); return nil }, "", ""); err == nil || !strings.Contains(err.Error(), app.IntakeSelectionRequired) || !strings.Contains(err.Error(), "仅评审") {
		t.Fatalf("an intake without a choice must name the configurations to propose: %v", err)
	}
	output.Reset()
	if _, err := runWorkflowStart([]string{"--root", root, "--intake", strconv.Itoa(position), "--configuration", "仅评审", "--run-id", "unselected-cli"}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &output}); err == nil || !strings.Contains(err.Error(), app.IntakeSelectionRequired) {
		t.Fatalf("CLI bypass: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, app.EngineNamespace, "unselected-cli")); !os.IsNotExist(err) {
		t.Fatalf("CLI created run: %v", err)
	}
	after, err := os.ReadDir(filepath.Join(root, app.EngineNamespace))
	if err != nil || len(after) != len(before) {
		t.Fatalf("unselected MCP/CLI changed runs: %v %v", after, err)
	}
	controller, err := newPanelController("")
	if err != nil {
		t.Fatal(err)
	}
	defer controller.Close()
	caller, project := projectConfirmationFixture(t, root)
	forms := 0
	selectIntake := func() string {
		t.Helper()
		result, err := callConfirmationTool("select_intake", arguments, IO{Application: testDependencies(), Services: testExecutionServices(), Context: context.Background(), panelCtl: controller, nativeCall: caller, nativeTool: "select_intake"}, func(value any) error {
			forms++
			return acceptIntakeForm(value)
		}, "", "")
		if err != nil {
			t.Fatal(err)
		}
		return result.(harness.MCPToolResult).Text
	}
	recordConfirmationProof(t, project, *caller, "select_intake", selectIntake())
	if forms != 0 {
		t.Fatal("the form preceded its body")
	}
	started := selectIntake()
	if _, err := os.Stat(panelRecord(t)); !os.IsNotExist(err) {
		t.Fatalf("conversation selection opened service: %v", err)
	}
	runID := repliedRun(t, started)
	if repeated := selectIntake(); repliedRun(t, repeated) != runID || forms != 1 {
		t.Fatal("one selection did not lead to one run with one form", forms, repeated)
	}
	body, err := os.ReadFile(filepath.Join(root, app.EngineNamespace, runID, "request.json"))
	if err != nil {
		t.Fatal(err)
	}
	var request app.StartRequest
	if err := json.Unmarshal(body, &request); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(request.IntakeConfirmationReceipt.Artifacts, intake.IntakeCandidate.Artifacts) || request.IntakeConfirmationReceipt.IntakeID != intake.IntakeCandidate.IntakeID || request.IntakeSelection == nil || request.IntakeSelection.IntakeID != intake.IntakeCandidate.IntakeID || request.IntakeSelection.Configuration != "仅评审" {
		t.Fatalf("startup lost original intake/choice: %+v", request)
	}
	reopened, err := testDependencies().Open(root, runID)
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
	properties := form.RequestedSchema["properties"].(map[string]any)
	title, summary, divided := strings.Cut(form.Message, "\n\n")
	if _, ok := properties["reason"]; !ok || len(properties) != 1 || len(form.RequestedSchema["required"].([]string)) != 0 || !divided || title != "确认本次路线" || !strings.Contains(summary, "启动") {
		return fmt.Errorf("unexpected selection form: %+v", form)
	}
	form.Action, form.Content = "accept", json.RawMessage(`{}`)
	return nil
}
