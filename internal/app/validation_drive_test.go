package app_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/cli"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

type validationWork struct {
	Kind, Item, Message, Text, Request string
	// The facts behind the item, from the run in the same reply.
	Notes   workflow.DecisionNotes     `json:"-"`
	Plan    *workflow.PlanRevision     `json:"-"`
	Input   workflow.AdjudicationInput `json:"-"`
	Options []validationOption         `json:"-"`
}

// validationOption is a choice the item names. Its targets are in the order
// the item numbers them.
type validationOption struct {
	Choice  string
	Targets []string
}

func (option validationOption) numbers(targets ...string) []int {
	var numbers []int
	for _, target := range targets {
		numbers = append(numbers, slices.Index(option.Targets, target)+1)
	}
	return numbers
}

type validationResponse struct {
	Boundary   string
	Work       []validationWork
	Acceptance *workflow.Acceptance
	Blocked    map[string]string
	Run        app.Run
}

func (response validationResponse) blocked(reason string) bool {
	for _, text := range response.Blocked {
		if strings.Contains(text, reason) {
			return true
		}
	}
	return false
}

func driveValidation(t *testing.T, f *app.Application, reply any) validationResponse {
	t.Helper()
	return driveValidationWithIO(t, f, reply, cli.IO{})
}

func driveValidationWithIO(t *testing.T, f *app.Application, reply any, streams cli.IO) validationResponse {
	t.Helper()
	args := []string{"workflow", "drive", "--machine", "--root", f.Root()}
	if reply == nil {
		args = append(args, "--run-id", f.RunID())
	} else {
		body, err := json.Marshal(reply)
		if err != nil {
			t.Fatal(err)
		}
		args = append(args, "--reply", string(body))
	}
	var out, diagnostics bytes.Buffer
	streams.Context, streams.Application, streams.Stdout = t.Context(), f.Dependencies(), &out
	if streams.Stderr == nil {
		streams.Stderr = &diagnostics
	}
	code := cli.Run("formal-gates", args, streams)
	var response validationResponse
	if err := json.Unmarshal(out.Bytes(), &response); err != nil || code != 0 {
		t.Fatalf("drive exit %d: %s %.600s %v", code, diagnostics.String(), out.String(), err)
	}
	for index := range response.Work {
		response.Work[index].describe(response.Run)
	}
	return response
}

var offeredChoice = regexp.MustCompile(`choice (?:=|选择|填) (\w+)`)

func (work *validationWork) describe(run app.Run) {
	switch work.Kind {
	case app.WorkJudge:
		work.Input = *run.Adjudication
	case app.WorkRevise:
		work.Plan = run.Review.PlanRevision
		if run.RevisionNotes != nil {
			work.Notes = *run.RevisionNotes
		}
	case app.WorkDecision:
		asked := slices.IndexFunc(run.PendingAsks, func(ask app.PendingAskFace) bool { return ask.RequestID == work.Request })
		for _, named := range offeredChoice.FindAllStringSubmatch(work.Message+"\n"+work.Text, -1) {
			option := validationOption{Choice: named[1]}
			if asked >= 0 {
				option.Targets = run.PendingAsks[asked].Targets[workflow.AskOptionID(option.Choice)]
			}
			work.Options = append(work.Options, option)
		}
	}
}

func validationAdmission(t *testing.T) app.Admission {
	t.Helper()
	source := repairPackage(t)
	if err := os.WriteFile(filepath.Join(source, "gates", "quality.md"), repairBytes(t, filepath.Join(source, "gates", "implementation-quality-gate.md")), 0600); err != nil {
		t.Fatal(err)
	}
	return isolatedPackageAdmission(t, source)
}

func incorrectOracleFinding() workflow.FindingJudgment {
	return workflow.FindingJudgment{
		Decision: "DISMISSED",
		Reason:   "Requirement mandates rejection, not exit 1",
	}
}

func gateJudgment() workflow.FindingJudgment {
	return workflow.FindingJudgment{
		Decision:  "NEW",
		RootCause: "input guard",
		Severity:  "P1",
		Reason:    "malformed syntax is accepted",
	}
}

func incorrectOracleJudgment(t *testing.T, f *app.Application) map[string]any {
	t.Helper()
	work := driveValidation(t, f, nil).Work
	if len(work) != 1 || work[0].Kind != "JUDGE" || len(work[0].Input.Findings) != 2 {
		t.Fatal("missing original report and failed case", len(work))
	}
	var findings []workflow.FindingJudgment
	for range work[0].Input.Findings {
		findings = append(findings, incorrectOracleFinding())
	}
	return map[string]any{"item": work[0].Item, "findings": findings}
}

func prepareValidationFormOption(t *testing.T, f *app.Application, run app.Run, choice string) app.ControlCandidate {
	t.Helper()
	group, err := f.PrepareControlDecisionGroup(run, nil, app.DecisionNativeForm)
	if err != nil || len(group) != 1 || !slices.ContainsFunc(group[0].Options, func(o workflow.AskOption) bool {
		return string(o.ID) == choice
	}) {
		t.Fatal("missing validation form option", choice, err)
	}
	input := group[0].Preview.Input
	input.Choice = choice
	candidate, err := f.PrepareControlDecisions(run, []app.ControlInput{input})
	if err != nil {
		t.Fatal(err)
	}
	return candidate
}

func selectValidationFormOption(t *testing.T, f *app.Application, run app.Run, choice string) {
	t.Helper()
	candidate := prepareValidationFormOption(t, f, run, choice)
	receipt, _, err := f.SubmitUserControl(host.Call{}, candidate, func(any) error { return nil })
	if err != nil || receipt.Status != "ACCEPTED" {
		t.Fatal("validation form answer rejected", choice, receipt.Status, err)
	}
}

func currentDisposition(t *testing.T, f *app.Application) app.PendingAskFace {
	t.Helper()
	run, err := f.Show()
	if err != nil || len(run.PendingAsks) != 1 {
		t.Fatal("missing remedy of a problem that nobody repairs", run.PendingAsks, err)
	}
	ask := run.PendingAsks[0]
	r := ask.Validation
	if r.Kind != "VALIDATION_DETAIL_DISPOSITION" || r.Category != "" || len(r.Obligations) != 1 ||
		!slices.Equal(r.Remedies, []string{"REQUEST_REQUIREMENT_CHANGE", "DISMISS"}) {
		t.Fatal("disposition lost the original problem or legal remedies", r)
	}
	for _, option := range ask.Options {
		if option.ID == "decline" {
			t.Fatal("retaining the blocker must leave the question open", ask.Options)
		}
	}
	return ask
}

func dispositionItem(t *testing.T, work []validationWork) string {
	t.Helper()
	if len(work) != 1 {
		t.Fatal("expected one disposition", work)
	}
	item := work[0]
	if item.Kind != "DECISION" || len(item.Options) != 2 || item.Options[0].Choice != "REQUEST_REQUIREMENT_CHANGE" || item.Options[1].Choice != "DISMISS" {
		t.Fatal("incorrect conversation remedies", item)
	}
	return item.Item
}

func TestDriveReopensClosedQADisposition(t *testing.T) {
	if os.Getenv("FORMAL_GATES_INTERACTIVE_CONFIRMATION") != "1" {
		t.Skip("requires an interactive terminal")
	}
	f := app.ValidationWorkFixture(t, validationAdmission(t), "blackbox")
	disableValidationRepair(t, f)
	terminal := cli.IO{Stdin: os.Stdin, Stderr: os.Stderr}
	t.Log("留空关闭处置窗口。")
	closed := driveValidationWithIO(t, f, newValidationProblem(t, f), terminal)
	original := currentDisposition(t, f)
	reopened, err := f.Dependencies().Open(f.Root(), f.RunID())
	if err != nil {
		t.Fatal(err)
	}
	again := driveValidationWithIO(t, reopened, nil, terminal)
	if current := currentDisposition(t, reopened); current.RequestID != original.RequestID || !reflect.DeepEqual(again.Work, closed.Work) {
		t.Fatal("ordinary drive replaced the closed question", current.RequestID, again)
	}
	if len(again.Work) != 2 {
		t.Fatal("expected the closed group and its conversation choices", again)
	}
	reopen := again.Work[0]
	if reopen.Kind != "DECISION" || len(reopen.Options) != 1 || reopen.Options[0].Choice != "reopen" {
		t.Fatal("closing the disposition must offer reopening", reopen)
	}
	item := dispositionItem(t, again.Work[1:])
	t.Log("重新打开原题，选择修订需求。")
	change := driveValidationWithIO(t, reopened, map[string]string{"item": reopen.Item, "choice": "reopen"}, terminal)
	run, err := reopened.Show()
	if err != nil || len(run.PendingAsks) != 1 || run.PendingAsks[0].Control != workflow.ControlRequestRequirementChange {
		t.Fatal("the reopened disposition did not accept the selection", run.PendingAsks, err)
	}
	remaining := acknowledgeDispositionText(t, reopened, terminal, change, "重新核对验收标准")
	keepRequirementAndCheckDisposition(t, reopened, original, item, remaining)
}

func acknowledgeDispositionText(t *testing.T, f *app.Application, terminal cli.IO, view validationResponse, text string) validationResponse {
	t.Helper()
	var receipt string
	var pending []validationWork
	for _, task := range view.Work {
		if task.Kind != app.WorkShow {
			pending = append(pending, task)
			continue
		}
		run, kind, err := app.WorkIdentity(task.Item)
		if err != nil || run != f.RunID() || kind != app.WorkShow || receipt != "" || task.Text != text {
			t.Fatal("expected one original answer for this run", task, err)
		}
		receipt = task.Item
	}
	if receipt == "" {
		t.Fatal("missing original reply", text, view.Work)
	}
	ack := driveValidationWithIO(t, f, map[string]string{"item": receipt}, terminal)
	if !reflect.DeepEqual(ack.Work, pending) {
		t.Fatal("acknowledgement must remove only the delivered answer", pending, ack.Work)
	}
	return ack
}

func keepRequirementAndCheckDisposition(t *testing.T, f *app.Application, original app.PendingAskFace, item string, change validationResponse) {
	t.Helper()
	if len(change.Work) != 1 || change.Work[0].Kind != "REVISE" {
		t.Fatal("expected the requested revision", change)
	}
	kept := driveValidation(t, f, map[string]any{"item": change.Work[0].Item, "choice": "abort", "reason": "保留当前需求"})
	if kept.Acceptance == nil || kept.Acceptance.Status != "ACCEPTED" {
		t.Fatal("requirement answer rejected", kept)
	}
	fresh := currentDisposition(t, f)
	if fresh.RequestID == original.RequestID || dispositionItem(t, kept.Work) == item {
		t.Fatal("unresolved QA requires a new disposition", fresh.RequestID, kept.Work)
	}
	before, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := f.Dependencies().Open(f.Root(), f.RunID())
	if err != nil {
		t.Fatal(err)
	}
	again := driveValidation(t, reopened, nil)
	current := currentDisposition(t, reopened)
	after, err := reopened.Show()
	if err != nil || before.Revision != after.Revision || current.RequestID != fresh.RequestID || !reflect.DeepEqual(again.Work, kept.Work) {
		t.Fatal("reopening repeated the offer", before.Revision, after.Revision, current.RequestID, again, err)
	}
}

func TestDriveValidationDecisions(t *testing.T) {
	admission := validationAdmission(t)
	t.Run("incorrect oracle", func(t *testing.T) {
		f := app.ValidationWorkFixture(t, admission, "blackbox", "quality")
		judgment := incorrectOracleJudgment(t, f)
		judged := driveValidation(t, f, judgment)
		if judged.Acceptance == nil || judged.Acceptance.Status != "ACCEPTED" {
			t.Fatal("the judgment was not accepted", judged)
		}
		if len(judged.Work) != 1 || judged.Work[0].Kind != app.WorkShow || !strings.Contains(judged.Work[0].Text, incorrectOracleFinding().Reason) {
			t.Fatal("the user is not told that the case was returned", judged.Work)
		}
		run := requireValidationProgress(t, f, driveValidation(t, f, map[string]string{"item": judged.Work[0].Item}))
		var returned []qa.ReviewFinding
		for _, input := range run.ValidationInputs {
			if input.Handler == "engine.qa.design.v6" {
				returned = input.RevisionInstruction.Review().Findings()
			}
		}
		if len(run.PendingAsks) != 0 || len(returned) != 1 || returned[0].ID != "invalid" {
			t.Fatal("the incorrect case was not returned alone and without a question", run.PendingAsks, returned)
		}
	})
	t.Run("incomplete judgment", func(t *testing.T) {
		f := app.ValidationWorkFixture(t, admission, "blackbox", "quality")
		work := driveValidation(t, f, nil).Work
		if len(work) != 1 || work[0].Kind != app.WorkJudge || len(work[0].Input.Findings) != 2 {
			t.Fatal("missing original report and failed case", work)
		}
		judgments := []workflow.FindingJudgment{failedExecutionJudgment(), failedExecutionJudgment()}
		for index, item := range work[0].Input.Findings {
			if item.Finding.Raw != nil {
				judgments[index] = gateJudgment()
			}
		}
		unfinished := slices.Clone(judgments)
		unfinished[1] = workflow.FindingJudgment{Decision: judgments[1].Decision, Reason: judgments[1].Reason}
		refused := driveValidation(t, f, map[string]any{"item": work[0].Item, "findings": unfinished})
		if refused.Acceptance != nil || len(refused.Work) != 1 || refused.Work[0].Item != work[0].Item || !refused.blocked("findings 第 2 项.rootCause：缺少。") || refused.blocked("findings 第 1 项") {
			t.Fatal("the missing field of the second judgment is not named", refused.Work, refused.Blocked)
		}
		accepted := driveValidation(t, f, map[string]any{"item": work[0].Item, "findings": judgments})
		if accepted.Acceptance == nil || accepted.Acceptance.Status != "ACCEPTED" {
			t.Fatal("the completed judgments were not accepted", accepted.Blocked)
		}
	})
	t.Run("requirement kept", func(t *testing.T) {
		f := app.ValidationWorkFixture(t, admission, "blackbox")
		disableValidationRepair(t, f)
		driveValidation(t, f, newValidationProblem(t, f))
		item := dispositionItem(t, driveValidation(t, f, nil).Work)
		original := currentDisposition(t, f)
		change := driveValidation(t, f, map[string]any{"item": item, "choice": "REQUEST_REQUIREMENT_CHANGE", "reason": "核对失败用例的验收标准"})
		if change.Acceptance == nil || change.Acceptance.Status != "ACCEPTED" {
			t.Fatal("expected the requirement decision", change)
		}
		keepRequirementAndCheckDisposition(t, f, original, item, change)
	})
	t.Run("selected QA only", func(t *testing.T) {
		f := app.ValidationWorkFixture(t, admission, "blackbox", "whitebox", "quality")
		work := driveValidation(t, f, nil).Work
		if len(work) != 1 || work[0].Kind != "JUDGE" || len(work[0].Input.Findings) != 1 {
			t.Fatal("expected one gate finding", len(work))
		}
		judgment := gateJudgment()
		decisions := driveValidation(t, f, map[string]any{"item": work[0].Item, "findings": []workflow.FindingJudgment{judgment}}).Work
		if len(decisions) != 1 || decisions[0].Kind != "DECISION" {
			t.Fatal("missing repair options", decisions)
		}
		before, err := f.Show()
		if err != nil {
			t.Fatal(err)
		}
		wave := before.Validation.Waves[0]
		var black, white, gate *workflow.ValidationTarget
		for _, target := range wave.Targets {
			switch target.Mode {
			case qa.ReviewBlackbox:
				black = target
			case qa.ReviewWhitebox:
				white = target
			default:
				gate = target
			}
		}
		var retry validationOption
		for _, option := range decisions[0].Options {
			switch option.Choice {
			case "retry_qa":
				retry = option
				for id, name := range map[string]string{black.Task.String(): "黑盒", white.Task.String(): "白盒"} {
					if label := fmt.Sprintf("可重试：检查项 %d：%s", option.numbers(id)[0], name); !strings.Contains(decisions[0].Text, label) {
						t.Errorf("QA choices do not state %q: %s", label, decisions[0].Text)
					}
				}
			case "waive":
				if len(option.Targets) != 1 || !strings.Contains(decisions[0].Text, "豁免的检查不记为通过：检查项 1：exit status zero") {
					t.Error("waiver does not identify the gate problem", decisions[0].Text)
				}
			}
		}
		if len(retry.Targets) != 2 || !slices.Contains(retry.Targets, black.Task.String()) || !slices.Contains(retry.Targets, white.Task.String()) {
			t.Fatal("QA choices must exclude gate problems", retry.Targets)
		}
		reply := map[string]any{"item": decisions[0].Item, "choice": "retry_qa"}
		again := driveValidation(t, f, reply)
		if len(again.Work) != 1 || again.Work[0].Item != decisions[0].Item || again.Acceptance != nil || len(again.Blocked) == 0 {
			t.Fatal("missing target consumed the decision")
		}
		reply["targets"] = retry.numbers(black.Task.String())
		accepted := driveValidation(t, f, reply)
		if accepted.Acceptance == nil || accepted.Acceptance.Status != "ACCEPTED" ||
			!accepted.blocked("workspace HEAD "+testkit.FrozenSnapshot) {
			t.Fatal("retry must commit before the detached workspace stops continuation", accepted.Acceptance, accepted.Blocked)
		}
		after, err := f.Show()
		if err != nil || len(after.Validation.Waves) != 2 {
			t.Fatal("missing retry wave", err)
		}
		fresh := after.Validation.Waves[1]
		for _, original := range []*workflow.ValidationTarget{gate, white} {
			if retained := fresh.Targets[original.Task.String()]; retained == nil || retained.ResultAction != original.ResultAction {
				t.Fatal("retry replaced unselected result", original.Task)
			}
		}
		for _, target := range fresh.Targets {
			if target.Mode == qa.ReviewBlackbox && target.Task != black.Task {
				return
			}
		}
		t.Fatal("selected QA did not receive a new task")
	})
}

func newValidationProblem(t *testing.T, f *app.Application) map[string]any {
	t.Helper()
	work := driveValidation(t, f, nil).Work
	if len(work) != 1 || work[0].Kind != "JUDGE" || len(work[0].Input.Findings) != 1 {
		t.Fatal("expected one validation finding", work)
	}
	j := gateJudgment()
	if work[0].Input.Findings[0].Finding.ExecutionFailure != nil {
		j = failedExecutionJudgment()
	}
	return map[string]any{"item": work[0].Item, "findings": []workflow.FindingJudgment{j}}
}

// failedExecutionJudgment confirms a product problem that a case found.
func failedExecutionJudgment() workflow.FindingJudgment {
	j := gateJudgment()
	j.Severity = ""
	return j
}

func editValidationConfiguration(t *testing.T, f *app.Application, edit func(*settings.Configuration)) {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	_, err = settings.EditConfiguration(f.Root(), home, "project", "验证", nil, func(c *settings.Configuration) error {
		edit(c)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func disableValidationRepair(t *testing.T, f *app.Application) {
	t.Helper()
	editValidationConfiguration(t, f, func(c *settings.Configuration) {
		c.SetFlowNodeEnabled("repair", false)
	})
}

func TestDriveReplacesDispositionAfterConfigurationChange(t *testing.T) {
	admission := validationAdmission(t)
	for _, change := range []string{"repair", "implementation-quality-gate"} {
		t.Run(change, func(t *testing.T) {
			f, passGate := app.ValidationGateFindingFixture(t, admission)
			disableValidationRepair(t, f)
			result := driveValidation(t, f, newValidationProblem(t, f))
			item := dispositionItem(t, result.Work)
			before := requireValidationProgress(t, f, result)
			original := before.PendingAsks[0]
			answer := prepareValidationFormOption(t, f, before, "DISMISS")
			editValidationConfiguration(t, f, func(c *settings.Configuration) {
				if change == "repair" {
					c.SetFlowNodeEnabled("repair", true)
				} else {
					c.Gates = &[]string{"quality", change}
				}
			})
			if change == "repair" {
				receipt, _, err := f.SubmitUserControl(host.Call{}, answer, func(any) error { return nil })
				if err == nil || receipt.Status == "ACCEPTED" {
					t.Fatal("accepted the old disposition after repair was enabled", receipt)
				}
			}
			next := driveValidation(t, f, nil)
			after := requireValidationProgress(t, f, next)
			for _, ask := range after.PendingAsks {
				if ask.RequestID == original.RequestID || ask.Validation != nil && ask.Validation.Kind == "VALIDATION_DETAIL_DISPOSITION" {
					t.Fatal("obsolete disposition blocks the changed route", ask.RequestID, next.Boundary)
				}
			}
			if change == "repair" {
				for _, input := range after.ValidationInputs {
					if input.Handler == "engine.repair.v7" {
						return
					}
				}
				t.Fatal("enabled repair did not dispatch", next, after.Next.Kind)
			}
			passGate(change)
			replacement := dispositionItem(t, driveValidation(t, f, nil).Work)
			if replacement == item {
				t.Fatal("new wave retained the old disposition")
			}
			receipt, _, err := f.SubmitUserControl(host.Call{}, answer, func(any) error { return nil })
			if err == nil || receipt.Status == "ACCEPTED" || dispositionItem(t, driveValidation(t, f, nil).Work) != replacement {
				t.Fatal("late form reply changed the new disposition", receipt, err)
			}
		})
	}
}

func TestDriveWithoutRepairOffersDisposition(t *testing.T) {
	admission := validationAdmission(t)
	for _, source := range []string{"QA", "gate"} {
		t.Run(source, func(t *testing.T) {
			gates := []string{"blackbox"}
			if source == "gate" {
				gates = append(gates, "whitebox", "quality")
			}
			f := app.ValidationWorkFixture(t, admission, gates...)
			disableValidationRepair(t, f)
			reply := newValidationProblem(t, f)
			result := driveValidation(t, f, reply)
			run, err := f.Show()
			if err != nil || result.Acceptance == nil || result.Acceptance.Status != "ACCEPTED" {
				t.Fatal("judgment was not accepted", result, err)
			}
			if len(run.PendingAsks) != 1 || len(result.Work) != 1 {
				t.Fatalf("unresolved %s obligation: boundary=%s work=%v asks=%v blocked=%v next=%+v", source, result.Boundary, result.Work, run.PendingAsks, result.Blocked, run.Next.Operator)
			}
			dispositionItem(t, result.Work)
			if !slices.Equal(run.PendingAsks[0].Validation.Remedies, []string{"REQUEST_REQUIREMENT_CHANGE", "DISMISS"}) {
				t.Fatal("disabled repair must not be offered", run.PendingAsks[0].Validation)
			}
		})
	}
}

func requireValidationProgress(t *testing.T, f *app.Application, result validationResponse) app.Run {
	t.Helper()
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Work) != 0 || len(run.PendingAsks) != 0 || run.Status == "COMPLETE" || run.Status == "ABORTED" {
		return run
	}
	if len(run.PendingActions) != 0 {
		return run
	}
	if next := run.Next.HostAction; next != nil {
		for _, intent := range run.AdapterIntents {
			if slices.Contains(next.Steps, intent.Step) {
				return run
			}
		}
	}
	t.Fatalf("no work, pending decision or running action: status=%s boundary=%s next=%v blocked=%v", run.Status, result.Boundary, run.Next.Kind, result.Blocked)
	return run
}

func validationRemedies(t *testing.T, admission app.Admission, repair bool) (*app.Application, validationWork) {
	t.Helper()
	f := app.ValidationWorkFixture(t, admission, "blackbox")
	if !repair {
		disableValidationRepair(t, f)
	}
	response := driveValidation(t, f, newValidationProblem(t, f))
	if response.Acceptance == nil || response.Acceptance.Status != "ACCEPTED" {
		t.Fatal("judgment rejected", response)
	}
	requireValidationProgress(t, f, response)
	if len(response.Work) != 1 || response.Work[0].Kind != "DECISION" || len(response.Work[0].Options) == 0 {
		t.Fatal("expected legal remedies", response)
	}
	return f, response.Work[0]
}

func exerciseValidationRemedy(t *testing.T, f *app.Application, question validationWork, index int) {
	t.Helper()
	option := question.Options[index]
	answer := map[string]any{"item": question.Item, "choice": option.Choice, "targets": option.numbers(option.Targets...), "reason": "核对本次失败范围"}
	result := driveValidation(t, f, answer)
	if result.Acceptance == nil || result.Acceptance.Status != "ACCEPTED" {
		t.Fatal("offered remedy rejected", result)
	}
	requireValidationProgress(t, f, result)
	if option.Choice != "requirement" && option.Choice != "REQUEST_REQUIREMENT_CHANGE" {
		return
	}
	if len(result.Work) != 1 || result.Work[0].Kind != "REVISE" || !strings.Contains(result.Work[0].Message, "reply.choice 填 abort") {
		t.Fatal("expected the revision with the option to keep the current requirement", result)
	}
	kept := driveValidation(t, f, map[string]string{"item": result.Work[0].Item, "choice": "abort"})
	if kept.Acceptance == nil || kept.Acceptance.Status != "ACCEPTED" {
		t.Fatal("keeping the current requirement failed", kept)
	}
	requireValidationProgress(t, f, kept)
}

func TestDriveValidationRemediesAlwaysMakeProgress(t *testing.T) {
	admission := validationAdmission(t)
	for _, repair := range []bool{true, false} {
		t.Run(fmt.Sprintf("repair=%t", repair), func(t *testing.T) {
			first, offer := validationRemedies(t, admission, repair)
			for i, option := range offer.Options {
				t.Run(option.Choice, func(t *testing.T) {
					f, question := first, offer
					if i != 0 {
						f, question = validationRemedies(t, admission, repair)
						if !reflect.DeepEqual(question.Options, offer.Options) {
							t.Fatal("same facts yielded different choices", question.Options, offer.Options)
						}
					}
					exerciseValidationRemedy(t, f, question, i)
				})
			}
		})
	}
}
