//go:build !windows

package harness

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"

	"formal-gates/internal/app"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/workflow"
)

func splitControlWorkflow(t *testing.T) (*app.Application, *codexScenario, string, *developmentplan.GranularityReview) {
	t.Helper()
	master, _, scenario, binary := engineNativeFixture(t, true)
	plan := stageNativeReviews(t, master, scenario, "core", "tooling", "master-merge")
	if requested, err := master.RequestWorkflowChoice(); err != nil || requested {
		t.Fatal("engine asked a separate topology confirmation", err)
	}
	if run := confirmFixtureReviewDecisions(t, master); len(run.SliceChildren) != 2 {
		t.Fatal("Controller did not create the actual original children", run.SliceChildren)
	}
	return master, scenario, binary, plan
}

// replanFixtureChildren changes what every slice delivers under the confirmed
// requirement, so that each child asks for its own plan again.
func replanFixtureChildren(t *testing.T, master *app.Application, scenario *codexScenario, plan *developmentplan.GranularityReview) {
	t.Helper()
	const addition = "Report the original command input"
	for index := range plan.Batches {
		batch := &plan.Batches[index]
		if batch.Owner != "master-merge" {
			batch.Deliverable += "; " + addition
			plan.Notes = append(plan.Notes, developmentplan.PlanNote{Batch: batch.ID, Reason: addition})
		}
	}
	run, err := master.Show()
	if err != nil {
		t.Fatal(err)
	}
	change := app.RequirementChangeInput{Impact: workflow.RequirementImpact{ChangedItems: []string{addition}}}
	for _, child := range run.RequirementChildren {
		choice := app.ChildChoice{Route: workflow.RequirementWorkRedo, Candidate: workflow.RequirementWorkCarry, Receipt: workflow.RequirementWorkCarry, Reason: addition}
		for range child.WorkDecisions {
			choice.Work = append(choice.Work, app.WorkChoice{Disposition: workflow.RequirementWorkRedo, Reason: addition})
		}
		change.Children = append(change.Children, choice)
	}
	replan, err := master.PrepareReplan(change)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := confirmFacadeFixtureControl(t, master, replan); err != nil {
		t.Fatal(err)
	}
	acceptFixtureReview(t, master, scenario, review.StartReadiness, plan)
	confirmFixtureReviewDecisions(t, master)
}

func TestWorkflowAskSelectionBindsActualChild(t *testing.T) {
	t.Parallel()
	master, scenario, binary, plan := splitControlWorkflow(t)
	replanFixtureChildren(t, master, scenario, plan)
	run, err := master.Show()
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, len(run.SliceChildren))
	for _, id := range run.SliceChildren {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		child, err := harnessDependencies().Open(scenario.workspace, id)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := child.Drive(); err != nil {
			t.Fatal(err)
		}
	}
	current, err := master.ControlRuns()
	if err != nil || len(current) != 3 || len(current[1].PendingAsks) != 1 || len(current[2].PendingAsks) != 1 {
		t.Fatal("current query did not contain both real child Asks", err)
	}
	target := current[2]
	number := len(current[0].PendingAsks) + 2
	files := func() map[string]string {
		t.Helper()
		all := map[string]string{}
		err := filepath.WalkDir(filepath.Join(scenario.workspace, app.EngineNamespace), func(path string, entry os.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			body, err := os.ReadFile(path)
			all[path] = string(body)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return all
	}
	invoke := func(input string, args ...string) ([]byte, error) {
		command := scenario.command(binary, append([]string{"workflow"}, args...)...)
		command.Stdin = strings.NewReader(input)
		return command.CombinedOutput()
	}
	before := files()
	for _, entry := range []string{"show", "status", "next"} {
		body, err := invoke("", entry, "--root", scenario.workspace, "--run-id", run.RunID)
		if err != nil {
			t.Fatalf("%s: %v %s", entry, err, body)
		}
		_, section, shown := strings.Cut(string(body), "子流程 2："+target.RunID+"\n")
		if !shown || !strings.Contains(section, fmt.Sprintf("待决定的问题 %d（ask）：", number)) {
			t.Fatalf("%s did not display the shared actual target: %s", entry, body)
		}
	}
	if !reflect.DeepEqual(before, files()) {
		t.Fatal("pure control projection wrote workflow evidence")
	}
	for _, input := range []string{`{"ask":99,"choice":"full"}`, `{"ask":2,"choice":"unoffered"}`} {
		if body, err := invoke(input, "next", "--root", scenario.workspace, "--run-id", run.RunID, "--decision", "-"); err == nil {
			t.Fatalf("invalid current choice accepted: %s", body)
		}
	}
	input, err := json.Marshal(app.ControlInput{Ask: number, Choice: "approve"})
	if err != nil {
		t.Fatal(err)
	}
	paths := []string{filepath.Join(t.TempDir(), "confirmation.json"), filepath.Join(t.TempDir(), "confirmation.json")}
	var wg sync.WaitGroup
	results := make(chan error, len(paths))
	for _, path := range paths {
		wg.Add(1)
		go func() {
			defer wg.Done()
			body, err := invoke(string(input), "next", "--root", scenario.workspace, "--run-id", run.RunID, "--decision", "-", "--save-candidate", path)
			if err != nil {
				err = fmt.Errorf("%w: %s", err, body)
			}
			results <- err
		}()
	}
	wg.Wait()
	close(results)
	for err := range results {
		if err != nil {
			t.Fatal(err)
		}
	}
	var candidate app.ControlCandidate
	for _, path := range paths {
		body, err := os.ReadFile(path)
		var actual app.ControlCandidate
		if err != nil || json.Unmarshal(body, &actual) != nil {
			t.Fatal("original candidate unavailable", err)
		}
		if actual.Root != scenario.workspace || actual.Run.RunID != target.RunID || actual.Input.Ask != number || actual.Event.Decide.Request != workflow.RequestID(target.PendingAsks[0].RequestID) || actual.Event.Decide.Token != target.PendingAsks[0].Token || actual.Event.RouteDecision() == nil {
			t.Fatal("global selection lost the original target, Ask, token or full plan")
		}
		if candidate.Event.ID != "" && !reflect.DeepEqual(candidate, actual) {
			t.Fatal("parallel preparation changed original binding")
		}
		candidate = actual
	}
	if !reflect.DeepEqual(before, files()) {
		t.Fatal("candidate preparation wrote workflow state")
	}
	body, err := confirmInstalledFixtureControl(t, scenario.command(binary, "workflow", "serve"), scenario.workspace, scenario.runID, candidate)
	if err != nil {
		t.Fatalf("original confirmation rejected: %v %s", err, body)
	}
	accepted := files()
	if _, err := harnessDependencies().Open(scenario.workspace, target.RunID); err != nil {
		t.Fatal(err)
	}
	if body, err := confirmInstalledFixtureControl(t, scenario.command(binary, "workflow", "serve"), scenario.workspace, scenario.runID, candidate); err != nil || !reflect.DeepEqual(accepted, files()) {
		t.Fatalf("reopened confirmation replay changed original state: %v %s", err, body)
	}
	remaining, err := master.PrepareCurrentControl(app.ControlInput{Ask: len(current[0].PendingAsks) + 1, Choice: "approve"})
	if err != nil {
		t.Fatal(err)
	}
	stalePath := filepath.Join(t.TempDir(), "confirmation.json")
	if err := writeAtomicJSON(stalePath, remaining); err != nil {
		t.Fatal(err)
	}
	owner, err := harnessDependencies().Open(scenario.workspace, remaining.Run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	abort, err := owner.PrepareControl(app.ControlInput{Request: workflow.ControlAbort, Reason: "Stop the first child"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := confirmFacadeFixtureControl(t, owner, abort); err != nil {
		t.Fatal(err)
	}
	_ = fixtureControlPosition(t, scenario.workspace, scenario.runID, remaining)
	prior := files()
	if body, err := confirmInstalledFixtureControl(t, scenario.command(binary, "workflow", "serve"), scenario.workspace, scenario.runID, remaining); err == nil || !strings.Contains(string(body), "REQUEST_ALREADY_RESOLVED") || !reflect.DeepEqual(prior, files()) {
		t.Fatalf("stale original candidate changed state: %v %s", err, body)
	}
	if turns := nativePeerTurns(t, scenario); turns != 0 {
		t.Fatalf("control selection executed %d native turns", turns)
	}
}

func TestSavedControlSubmissionTargetsParentAndChild(t *testing.T) {
	t.Parallel()
	master, scenario, binary, _ := splitControlWorkflow(t)
	run, err := master.Show()
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{run.SliceChildren["core"], run.RunID} {
		t.Run(id, func(t *testing.T) {
			target, err := harnessDependencies().Open(scenario.workspace, id)
			if err != nil {
				t.Fatal(err)
			}
			saved := filepath.Join(t.TempDir(), "confirmation.json")
			prepare := scenario.command(binary, "workflow", "next", "--root", scenario.workspace, "--run-id", id, "--decision", "-", "--save-candidate", saved)
			prepare.Stdin = strings.NewReader(`{"request":"ABORT","reason":"Stop this original run"}`)
			if body, err := prepare.CombinedOutput(); err != nil {
				t.Fatalf("prepare original control: %v %s", err, body)
			}
			var candidate app.ControlCandidate
			if err := json.Unmarshal(readTestFileBytes(t, saved), &candidate); err != nil || candidate.Root != scenario.workspace || candidate.Run.RunID != id {
				t.Fatal("public preparation lost the original target", err)
			}
			if body, err := confirmInstalledFixtureControl(t, scenario.command(binary, "workflow", "serve"), scenario.workspace, scenario.runID, candidate); err != nil {
				t.Fatalf("original saved candidate: %v %s", err, body)
			}
			requireRecordedControl(t, target, candidate)
		})
	}
}
