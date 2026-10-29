package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/settings"
)

func TestWorkflowViewsExposeTheLoadedPlanWithoutApprovingIt(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	cache := t.TempDir()
	t.Setenv("HOME", cache)
	t.Setenv("USERPROFILE", cache)
	t.Setenv("LOCALAPPDATA", cache)
	t.Setenv("XDG_CACHE_HOME", cache)
	root := t.TempDir()
	setIntakePanelPreference(t, root, false)
	plan := protocol.GranularityReview{Reason: "One command boundary", Batches: []protocol.DevelopmentBatch{{ID: "command", Subtasks: []protocol.DevelopmentSubtask{{ID: "input", Description: "Validate command input"}}, Deliverable: "Validated command", PublicEntry: "app run", Artifacts: []string{"app.go"}, Interfaces: "Command arguments", StateBoundary: "No durable state", Risk: "Invalid input", DoD: []protocol.DevelopmentCriterion{{ID: "contract", Description: "Normal and invalid inputs follow the contract"}}, Checks: []protocol.DevelopmentCheck{{ID: "test", Goal: "Verify the public command"}}, Rollback: "Revert command", Recovery: "Retry from original source", Handoff: "Record verified command outcomes", ContextCost: "One command"}}}
	body, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	mustWriteCLI(t, filepath.Join(root, "requirements.md"), cliStructuredRequirement("Validate the public command")+"\n## 方案\n\n```formal-gates-plan\n"+string(body)+"\n```\n")
	var output, failures bytes.Buffer
	if code := Run("formal-gates", []string{"workflow", "start", "--root", root, "--precheck", "--clarification-complete", "--requirement", "requirements.md"}, IO{Stdout: &output, Stderr: &failures}); code != 0 {
		t.Fatal(code, &failures)
	}
	var intake struct {
		facade.IntakePreview
		Intake int `json:"intake"`
	}
	if err := json.Unmarshal(output.Bytes(), &intake); err != nil {
		t.Fatal(err)
	}
	if code := Run("formal-gates", []string{"workflow", "select", "--root", root, "--intake", strconv.Itoa(intake.Intake), "--configuration", settings.DefaultConfigurationName}, IO{Stderr: &failures}); code != 0 {
		t.Fatal(code, &failures)
	}
	if _, err := os.Stat(panelRecord(t)); !os.IsNotExist(err) {
		t.Fatalf("conversation selection created a panel record: %v", err)
	}
	f, _, err := facade.Start(facade.StartOptions{Root: root, ArtifactRoot: root, VCSRunner: frozenGitRunner{}, Request: facade.StartRequest{RunID: "planned-view", BaseSnapshot: frozenSnapshot, IntakeConfirmationReceipt: intake.IntakeCandidate}, Admission: engineWriterAdmission(t, root)})
	if err != nil {
		t.Fatal(err)
	}
	run, err := f.Drive()
	if err != nil || run.FlowProgress.PlanSource != "draft" || run.FlowProgress.PlanConfirmed || len(run.FlowProgress.DevelopmentBatches) != 1 {
		t.Fatal("engine did not retain the non-authorizing bound route", err)
	}
	for _, machine := range []bool{false, true} {
		var value any = workflowRunView(run)
		if machine {
			value = run
		}
		body, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		var view map[string]json.RawMessage
		if err := json.Unmarshal(body, &view); err != nil {
			t.Fatal(err)
		}
		key := "flow"
		if machine {
			key = "flowProgress"
		}
		var actual protocol.FlowProgress
		if err := json.Unmarshal(view[key], &actual); err != nil || !reflect.DeepEqual(actual, run.FlowProgress) {
			t.Fatalf("%s lost the engine's route values: %+v %v", key, actual, err)
		}
	}
}
