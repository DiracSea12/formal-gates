package cli

import (
	"encoding/json"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

func revisionFinding(severity, title string) review.Finding {
	return review.Finding{Severity: severity, Category: "implementation-detail", Title: title, Message: title + "：说明不完整", NormalPath: "阅读命令说明", ActualError: title + "没有写明", DeferralImpact: "使用者无法判断结果", SuggestedChange: "补齐" + title, Locations: []string{"requirements.md"}}
}

// adoptFindings gives the user's adoption of every offered finding.
func adoptFindings(t *testing.T, f *app.Application, run app.Run) app.Run {
	t.Helper()
	inputs := make([]app.ControlInput, len(run.PendingAsks))
	for i := range inputs {
		inputs[i] = app.ControlInput{Ask: i + 1, Choice: "CONFIRM"}
	}
	decision, err := f.PrepareControlDecisions(run, inputs)
	if err != nil {
		t.Fatal(err)
	}
	_, run, err = f.SubmitUserControl(host.Call{}, decision, func(any) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	return run
}

func adoptedReviewRun(t *testing.T, findings ...review.Finding) (string, *app.Application, app.Run) {
	t.Helper()
	root, f, _, verification := terminalReviewSource(t, false, true, startNativeReviewRepository, findings)
	_, run, err := f.SubmitControl(host.Call{}, verification, nil)
	if err != nil {
		t.Fatal(err)
	}
	return root, f, adoptFindings(t, f, run)
}

func editRevisedRequirement(t *testing.T, root string) {
	t.Helper()
	path := filepath.Join(root, "requirements.md")
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	mustWriteCLI(t, path, string(body)+"\n命令失败时写明退出码。\n")
}

// userDecisions lists the questions the user still has to answer; a revision
// without its answer belongs to the main agent.
func userDecisions(run app.Run) []app.PendingAskFace {
	return slices.DeleteFunc(slices.Clone(run.PendingAsks), func(ask app.PendingAskFace) bool {
		return ask.Control == workflow.ControlRequestRequirementChange && ask.Package == nil
	})
}

// settledAt reports that one commit at revision settled every question of the
// user. The revision owed to an adopted finding opens in the next commit.
func settledAt(run app.Run, revision uint64) bool {
	if len(run.ReviewCorrections) != 0 {
		revision++
	}
	return len(userDecisions(run)) == 0 && run.Revision == revision
}

func revisionTask(t *testing.T, text string) workReply {
	t.Helper()
	work := replyWork(text)
	if len(work) != 1 || work[0].kind != app.WorkRevise {
		t.Fatal("修订工作没有交付", text)
	}
	return work[0]
}

// revisionFindings counts the numbered findings a revision hands over.
func revisionFindings(task workReply) int {
	return len(regexp.MustCompile(`(?m)^意见 \d+ \[`).FindAllString(task.text, -1))
}

func wordingAnswer() map[string]any {
	return map[string]any{"change": "方案末尾写明退出码", "meaningChanged": false}
}

func meaningAnswer() map[string]any {
	return map[string]any{"change": "方案末尾写明退出码", "meaningChanged": true, "meaning": "失败时须返回约定的退出码", "points": []string{"AC-001"}}
}

func adoptedPackage(t *testing.T, f *app.Application) *workflow.RequirementDecisionPackage {
	t.Helper()
	state := nativeConsumerState(t, f)
	// The first entry is the requirement confirmed at start.
	if len(state.RequirementRevisions) != 2 {
		t.Fatal("修订应只采用一次", len(state.RequirementRevisions)-1)
	}
	for range state.PendingReviewCorrections() {
		t.Fatal("修订采用后仍有待落实意见")
	}
	return state.PendingAsks[state.RequirementRevisions[1].RequestID].Package
}

// startBothReviewsRun runs the product and the technical review, then ends.
func startBothReviewsRun(t *testing.T, root string) *app.Application {
	t.Helper()
	saveReviewOnlyConfiguration(t, root)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := settings.EditConfiguration(root, home, "project", "仅评审", nil, func(configuration *settings.Configuration) error {
		configuration.FlowSelection = &settings.FlowSelection{Disabled: []string{"development", "qa", "gate", "repair"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return startNativeReviewRun(t, root)
}

func TestDriveRevisionCarriesOutFindingsFromEveryReport(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, f, _, verification := terminalReviewSource(t, false, false, startBothReviewsRun, []review.Finding{revisionFinding("P2", "失败输出")})
	if _, _, err := f.SubmitControl(host.Call{}, verification, nil); err != nil {
		t.Fatal(err)
	}
	decide := func(input app.ControlInput) {
		t.Helper()
		candidate, err := f.PrepareControl(input)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := f.SubmitUserControl(host.Call{}, candidate, func(any) error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
	decide(app.ControlInput{Ask: 1, Choice: "DISMISS", Reason: "先看技术审"})
	_, technical := terminalReviewVerification(t, f, review.StartReadiness, false, []review.Finding{revisionFinding("P2", "验证命令")})
	_, open, err := f.SubmitControl(host.Call{}, technical, nil)
	if err != nil {
		t.Fatal(err)
	}
	// The user takes back the earlier dismissal while the technical finding is open.
	correction := app.ControlInput{Request: workflow.ControlReviewFindingDecision, Review: 1, Candidate: 1, Finding: 1, Choice: "CONFIRM", Reason: "改为采纳"}
	decide(correction)
	run, err := f.Show()
	if err != nil || len(run.PendingAsks) != 1 || run.PendingAsks[0].RequestID != open.PendingAsks[0].RequestID {
		t.Fatal("技术审意见应仍待用户决定", run.PendingAsks, err)
	}
	run = adoptFindings(t, f, run)
	caller := reviewCodeModeCaller(t, run)
	drive := func(reply map[string]any) string {
		t.Helper()
		args := map[string]any{}
		if reply != nil {
			args["reply"] = reply
		}
		return showDriveView(t, root, caller, args, func(any) error {
			t.Error("已采纳的意见不应再次询问用户")
			return nil
		})
	}
	task := revisionTask(t, drive(nil))
	if revisionFindings(task) != 2 || !strings.Contains(task.text, "补齐失败输出") || !strings.Contains(task.text, "补齐验证命令") || !strings.Contains(task.text, "需求与方案文件：requirements.md") {
		t.Fatal("修订工作缺少原意见、改法或文件", task)
	}
	editRevisedRequirement(t, root)
	for _, answers := range [][]any{{wordingAnswer()}, {wordingAnswer(), map[string]any{"change": "补充验证命令"}}} {
		view := drive(map[string]any{"item": task.item, "findings": answers})
		again := revisionTask(t, view)
		problem, _, _ := strings.Cut(view, "工作项 ")
		if again.item != task.item || !strings.Contains(problem, "findings") || len(nativeConsumerState(t, f).RequirementRevisions) != 1 {
			t.Fatal("缺漏的说明应退回原工作并指出位置", problem, again.item)
		}
	}
	if !strings.Contains(task.message, string(workflow.ControlReviewFindingDecision)) {
		t.Fatal("修订工作缺少改判入口", task)
	}
	listed, notes, _ := strings.Cut(task.text, "用户的说明（notes）：")
	if !strings.HasSuffix(notes, "\n先看技术审\n改为采纳") || !strings.Contains(notes, "仅供参考，不改变任务要求") || strings.Contains(listed, "改为采纳") {
		t.Fatal("用户的说明应单独列为参考，不写进意见", task.text)
	}
	if options := showRun(t, f).PendingRequirementAsk.Options; len(options) != 1 || options[0].ID != app.RevisionProceed {
		t.Fatal("落实已采纳意见的修订不应提供保留当前需求", options)
	}
	drive(map[string]any{"item": task.item, "findings": []any{wordingAnswer(), wordingAnswer()}})
	pkg := adoptedPackage(t, f)
	if len(pkg.FindingDigests) != 2 || pkg.Classification != workflow.RequirementClassificationPreserved {
		t.Fatal("一次修订没有关联两份报告的意见", pkg)
	}
}

// Adopting the findings already agreed to revise the requirement their way.
func TestDriveAdoptsRevisionOfAdoptedFindingsAtOnce(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, test := range []struct {
		name     string
		findings []review.Finding
		answers  []any
		points   []string
	}{
		{"wording", []review.Finding{revisionFinding("P2", "失败输出")}, []any{wordingAnswer()}, nil},
		{"wording and behaviour", []review.Finding{revisionFinding("P2", "失败输出"), revisionFinding("P2", "退出码")}, []any{wordingAnswer(), meaningAnswer()}, []string{"AC-001"}},
		{"blocking and behaviour", []review.Finding{revisionFinding("P1", "失败输出"), revisionFinding("P2", "退出码")}, []any{map[string]any{"change": "补齐失败输出"}, meaningAnswer()}, []string{"AC-001"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			nativeReviewHome(t)
			root, f, run := adoptedReviewRun(t, test.findings...)
			caller := reviewCodeModeCaller(t, run)
			drive := func(reply map[string]any) string {
				t.Helper()
				args := map[string]any{}
				if reply != nil {
					args["reply"] = reply
				}
				return showDriveView(t, root, caller, args, func(any) error {
					t.Error("落实已采纳的意见不应再次询问用户")
					return nil
				})
			}
			task := revisionTask(t, drive(nil))
			if strings.Contains(task.text, "用户的说明（notes）") {
				t.Fatal("用户没写说明时不应出现说明", task)
			}
			editRevisedRequirement(t, root)
			drive(map[string]any{"item": task.item, "findings": test.answers})
			pkg := adoptedPackage(t, f)
			if !slices.Equal(pkg.Impact.ChangedPoints, test.points) || (pkg.Classification == workflow.RequirementClassificationChanged) != (len(test.points) != 0) {
				t.Fatal("修订没有按每条说明归类", pkg.Impact, pkg.Classification)
			}
		})
	}
}

// driveRevisionProcess drives the run named by the environment as a separate
// program and writes its reply for the parent test.
func driveRevisionProcess(t *testing.T) bool {
	root := os.Getenv("FORMAL_GATES_REVISION_PROJECT")
	if root == "" {
		return false
	}
	f, err := testDependencies().Open(root, os.Getenv("FORMAL_GATES_REVISION_RUN"))
	if err != nil {
		t.Fatal(err)
	}
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(os.Getenv("FORMAL_GATES_REVISION_ARGUMENTS")), &args); err != nil {
		t.Fatal(err)
	}
	reply := showDriveView(t, root, reviewCodeModeCaller(t, run), args, func(any) error {
		t.Error("新进程不应直接打开窗口")
		return nil
	})
	mustWriteCLI(t, os.Getenv("FORMAL_GATES_REVISION_REPLY"), reply)
	return true
}

func startRevisionProcess(t *testing.T, root string, run app.Run, args map[string]any) func() string {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(t.TempDir(), "reply.txt")
	cmd := exec.CommandContext(testWaitContext(t, t.Context()), executable, "-test.run=^"+strings.Split(t.Name(), "/")[0]+"$", "-test.count=1")
	cmd.Args[0] = os.Args[0]
	cmd.Env = append(os.Environ(), "FORMAL_GATES_REVISION_PROJECT="+root, "FORMAL_GATES_REVISION_RUN="+run.RunID, "FORMAL_GATES_REVISION_ARGUMENTS="+string(mustJSON(t, args)), "FORMAL_GATES_REVISION_REPLY="+output)
	var log strings.Builder
	cmd.Stdout, cmd.Stderr = &log, &log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	return func() string {
		t.Helper()
		if err := cmd.Wait(); err != nil {
			t.Fatal(err, log.String())
		}
		reply, err := os.ReadFile(output)
		if err != nil {
			t.Fatal(err)
		}
		return string(reply)
	}
}

func TestDriveKeepsAnsweredRevisionAcrossWindowAndProcess(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	if driveRevisionProcess(t) {
		return
	}
	nativeReviewHome(t)
	root, f, run := requestedRevisionRun(t, startNativeReviewRepository)
	caller := reviewCodeModeCaller(t, run)
	action, forms := "cancel", 0
	drive := func(reply any) string {
		t.Helper()
		args := map[string]any{}
		if reply != nil {
			args["reply"] = reply
		}
		return showDriveView(t, root, caller, args, func(value any) error {
			forms++
			form := value.(*harness.Form)
			form.Action, form.Content = action, json.RawMessage(`{}`)
			return nil
		})
	}
	task := revisionTask(t, drive(nil))
	editRevisedRequirement(t, root)
	shown := showTask(t, drive(map[string]any{"item": task.item, "findings": []any{meaningAnswer()}}))
	if other := showTask(t, startRevisionProcess(t, root, run, map[string]any{})()); other.item != shown.item || other.text != shown.text {
		t.Fatal("新进程没有继续询问同一份修订", other)
	}
	view := drive(map[string]any{"item": shown.item})
	if !strings.Contains(view, "用户已关闭「确认需求修订」窗口") {
		t.Fatal("没有说明用户关闭了窗口", view)
	}
	closed := reopenDecisionReply(t, view, run.RunID)
	if other := reopenDecisionReply(t, startRevisionProcess(t, root, run, map[string]any{})(), run.RunID); forms != 1 || other["item"] != closed["item"] {
		t.Fatal("关闭窗口后新进程丢失了原修订", forms, other, closed)
	}
	action = "accept"
	if drive(closed); forms != 2 {
		t.Fatal("重新打开应只询问同一份修订一次", forms)
	}
	if pkg := adoptedPackage(t, f); !slices.Equal(pkg.Impact.ChangedPoints, []string{"AC-001"}) {
		t.Fatal("采用的不是原来的修订", pkg)
	}
}

func TestDriveReturnsDeclinedRevisionToMainAgent(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, _, run := requestedRevisionRun(t, startNativeReviewRepository)
	caller := reviewCodeModeCaller(t, run)
	drive := func(reply map[string]any) string {
		t.Helper()
		args := map[string]any{}
		if reply != nil {
			args["reply"] = reply
		}
		return showDriveView(t, root, caller, args, func(value any) error {
			value.(*harness.Form).Action = "decline"
			return nil
		})
	}
	task := revisionTask(t, drive(nil))
	editRevisedRequirement(t, root)
	shown := showTask(t, drive(map[string]any{"item": task.item, "findings": []any{meaningAnswer()}}))
	if text := shown.text; !strings.Contains(text, "拒绝则退回修改") || strings.Contains(text, "保留原需求") {
		t.Fatal("没有如实说明拒绝的后果", text)
	}
	view := drive(map[string]any{"item": shown.item})
	if !strings.Contains(view, "用户未同意「确认需求修订」") || strings.Contains(view, "已关闭") {
		t.Fatal("没有说明用户拒绝了修订", view)
	}
	for _, item := range replyWork(view) {
		if item.kind == app.WorkRevise {
			if item.item != task.item || !strings.Contains(item.message, "用户没有同意上次交回的修订") {
				t.Fatal("没有说明用户拒绝了上次修订", item)
			}
			return
		}
	}
	t.Fatal("用户拒绝后没有交回修订工作")
}

func TestIndependentProcessesAdoptRevisionOnce(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	if driveRevisionProcess(t) {
		return
	}
	nativeReviewHome(t)
	root, f, run := adoptedReviewRun(t, revisionFinding("P2", "失败输出"))
	task := revisionTask(t, startRevisionProcess(t, root, run, map[string]any{})())
	editRevisedRequirement(t, root)
	answer := map[string]any{"reply": map[string]any{"item": task.item, "findings": []any{wordingAnswer()}}}
	delivering := startRevisionProcess(t, root, run, map[string]any{})
	completing := startRevisionProcess(t, root, run, answer)
	delivering()
	completing()
	adopted := adoptedPackage(t, f)
	startRevisionProcess(t, root, run, answer)()
	if !reflect.DeepEqual(adopted, adoptedPackage(t, f)) {
		t.Fatal("同一份答复被再次采用")
	}
}

// decidedFinding is a disposition workflow_next offers for change, with the
// numbers that select it.
type decidedFinding struct{ review, candidate, finding, disposition string }

var decidedFindingLine = regexp.MustCompile(`(?m)^- review = (\d+)，candidate = (\d+)，finding = (\d+)：[^：\n]*：(.*)。当前处置：(.*)$`)

func decidedFindings(t *testing.T, root string, caller IO) map[string]decidedFinding {
	t.Helper()
	result, err := callConfirmationTool("workflow_next", json.RawMessage(`{}`), caller, nil, root, "")
	if err != nil {
		t.Fatal(err)
	}
	findings := map[string]decidedFinding{}
	for _, line := range decidedFindingLine.FindAllStringSubmatch(result.(harness.MCPToolResult).Text, -1) {
		findings[line[4]] = decidedFinding{line[1], line[2], line[3], line[5]}
	}
	return findings
}

// correctFinding changes the disposition of a decided finding the way the main
// agent does: it reads the finding's numbers, prepares the request, shows its
// text and lets the user answer one window.
func correctFinding(t *testing.T, root string, f *app.Application, title, choice, answer string) (string, string, string) {
	t.Helper()
	run := showRun(t, f)
	caller := reviewCodeModeCaller(t, run)
	card, forms := "", 0
	call := func(name string, args map[string]any) (string, error) {
		t.Helper()
		result, err := callConfirmationTool(name, mustJSON(t, args), caller, func(value any) error {
			forms++
			form := value.(*harness.Form)
			card = form.Message
			form.Action, form.Content = answer, json.RawMessage(`{}`)
			return nil
		}, root, "")
		return result.(harness.MCPToolResult).Text, err
	}
	finding, listed := decidedFindings(t, root, caller)[title]
	if !listed {
		t.Fatal("当前运行没有列出已处置的意见", title)
	}
	fields := []map[string]any{{"name": "request", "value": workflow.ControlReviewFindingDecision},
		{"name": "review", "value": finding.review}, {"name": "candidate", "value": finding.candidate}, {"name": "finding", "value": finding.finding},
		{"name": "choice", "value": choice}}
	if choice == "RESEVERITIZE" {
		fields = append(fields, map[string]any{"name": "severity", "value": "P3"}, map[string]any{"name": "severity-rationale", "value": "只影响说明"})
	}
	prepared, err := call("workflow_next", map[string]any{"fields": fields})
	if err != nil {
		t.Fatal(err)
	}
	arguments := map[string]any{"candidate": preparedCandidate(t, prepared)}
	shown, err := call("confirm_control", arguments)
	if err != nil || quotedText(shown) == "" || forms != 0 {
		t.Fatal("应先把改判内容展示在对话", shown, forms, err)
	}
	recordConfirmationProof(t, run, *caller.nativeCall, "confirm_control", shown)
	view, err := call("confirm_control", arguments)
	if forms != 1 || answer == "accept" && err != nil {
		t.Fatal("改判应只打开一次窗口", forms, err)
	}
	return view, quotedText(shown), card
}

func TestCorrectedFindingLeavesTheRevisionWithTheRest(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, f, run := adoptedReviewRun(t, revisionFinding("P2", "失败输出"), revisionFinding("P2", "退出码"))
	caller := reviewCodeModeCaller(t, run)
	drive := func(reply map[string]any) string {
		t.Helper()
		args := map[string]any{}
		if reply != nil {
			args["reply"] = reply
		}
		return showDriveView(t, root, caller, args, func(any) error {
			t.Error("改判后不应再询问原修订")
			return nil
		})
	}
	first := drive(nil)
	if decidedFindingLine.MatchString(first) {
		t.Fatal("drive 的返回不应带已处置的意见")
	}
	task := revisionTask(t, first)
	editRevisedRequirement(t, root)
	view, text, card := correctFinding(t, root, f, "退出码", "DISMISS", "accept")
	if !strings.Contains(text, "退出码") || !strings.Contains(text, "原处置：采纳；改为：不采纳") || !strings.Contains(card, "「退出码」由采纳改为不采纳") {
		t.Fatal("用户看不出改的是哪条意见", text, card)
	}
	rest := revisionTask(t, view)
	if rest.item == task.item || revisionFindings(rest) != 1 || !strings.Contains(rest.text, "补齐失败输出") {
		t.Fatal("修订工作没有换成剩余意见", rest)
	}
	if again := revisionTask(t, drive(nil)); again.item != rest.item {
		t.Fatal("再次继续时修订工作变了", again)
	}
	drive(map[string]any{"item": rest.item, "findings": []any{wordingAnswer()}})
	if pkg := adoptedPackage(t, f); len(pkg.FindingDigests) != 1 {
		t.Fatal("修订应只落实剩余意见", pkg)
	}
}

func TestCorrectingTheOnlyFindingContinuesTheRun(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, f, _, verification := terminalReviewSource(t, false, false, startBothReviewsRun, []review.Finding{revisionFinding("P2", "失败输出")})
	_, run, err := f.SubmitControl(host.Call{}, verification, nil)
	if err != nil {
		t.Fatal(err)
	}
	run = adoptFindings(t, f, run)
	drive := func() string {
		t.Helper()
		return showDriveView(t, root, reviewCodeModeCaller(t, run), nil, func(any) error {
			t.Error("改判后不应再询问用户")
			return nil
		})
	}
	revisionTask(t, drive())
	correctFinding(t, root, f, "失败输出", "DISMISS", "accept")
	view := drive()
	state := nativeConsumerState(t, f)
	issued := slices.ContainsFunc(slices.Collect(maps.Values(state.PendingActions())), func(action workflow.PendingAction) bool {
		return action.ReviewSeries == review.StartReadiness
	})
	open := slices.ContainsFunc(slices.Collect(maps.Values(state.PendingAsks)), func(ask workflow.PendingAsk) bool { return !ask.Resolved })
	if state.RequirementBarrierActive() || len(state.RequirementRevisions) != 1 || !issued || open {
		t.Fatal("撤回后流程没有继续到技术审", view, state.RequirementBarrierActive(), issued, open)
	}
}

func TestDeclinedFindingCorrectionKeepsTheRevision(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, f, run := adoptedReviewRun(t, revisionFinding("P2", "失败输出"))
	drive := func() string {
		t.Helper()
		return showDriveView(t, root, reviewCodeModeCaller(t, run), nil, func(any) error {
			t.Error("拒绝后不应再打开窗口")
			return nil
		})
	}
	task := revisionTask(t, drive())
	before := nativeConsumerState(t, f)
	correctFinding(t, root, f, "失败输出", "DISMISS", "decline")
	after := nativeConsumerState(t, f)
	if !reflect.DeepEqual(before.PendingAsks, after.PendingAsks) || !reflect.DeepEqual(before.ReviewSeries, after.ReviewSeries) || !reflect.DeepEqual(before.Decisions, after.Decisions) {
		t.Fatal("用户拒绝后原处置或待办变了")
	}
	if again := revisionTask(t, drive()); again.item != task.item {
		t.Fatal("用户拒绝后原修订工作变了", again)
	}
}

// The severity decides what each finding's answer has to state.
func TestReseveritizedFindingReturnsTheRevision(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, f, run := adoptedReviewRun(t, revisionFinding("P1", "失败输出"), revisionFinding("P2", "退出码"))
	caller := reviewCodeModeCaller(t, run)
	drive := func(reply map[string]any) string {
		t.Helper()
		args := map[string]any{}
		if reply != nil {
			args["reply"] = reply
		}
		return showDriveView(t, root, caller, args, func(any) error {
			t.Error("改级后不应再询问原修订")
			return nil
		})
	}
	task := revisionTask(t, drive(nil))
	editRevisedRequirement(t, root)
	view, _, _ := correctFinding(t, root, f, "失败输出", "RESEVERITIZE", "accept")
	again := revisionTask(t, view)
	if again.item == task.item || revisionFindings(again) != 2 || revisionTask(t, drive(nil)).item != again.item {
		t.Fatal("改级后没有重新交回修订", again)
	}
	drive(map[string]any{"item": again.item, "findings": []any{wordingAnswer(), wordingAnswer()}})
	if pkg := adoptedPackage(t, f); pkg.Classification != workflow.RequirementClassificationPreserved || len(pkg.FindingDigests) != 2 {
		t.Fatal("修订没有按当前级别落实", pkg)
	}
}

func TestReseveritizedFindingIsAdoptedInOneWindow(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, f, _ := adoptedReviewRun(t, revisionFinding("P1", "失败输出"))
	_, text, card := correctFinding(t, root, f, "失败输出", "RESEVERITIZE", "accept")
	finding := showRun(t, f).Review.Actions[0].Candidates[0].Findings[0]
	if finding.Severity != "P3" || finding.EffectiveDecision != "RESEVERITIZE" || finding.DecisionReason != "只影响说明" || !strings.Contains(text, "改为：严重级别改为 P3") || !strings.Contains(card, "P3") {
		t.Fatal("严重级别没有随这一次确认改变", finding, text, card)
	}
}

func TestDecidedFindingChangesWhileTheRunContinues(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, test := range []struct {
		name, disposition string
		settle            func(t *testing.T, root string, f *app.Application, caller IO)
	}{
		{"review carried into the adopted revision", "采纳", func(t *testing.T, root string, f *app.Application, caller IO) {
			task := revisionTask(t, showDriveView(t, root, caller, nil, nil))
			editRevisedRequirement(t, root)
			showDriveView(t, root, caller, map[string]any{"reply": map[string]any{"item": task.item, "findings": []any{wordingAnswer()}}}, nil)
			adoptedPackage(t, f)
		}},
		{"report with only P3 left", "严重级别改为 P3", func(t *testing.T, root string, f *app.Application, caller IO) {
			correctFinding(t, root, f, "失败输出", "RESEVERITIZE", "accept")
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			nativeReviewHome(t)
			root, f, _, verification := terminalReviewSource(t, false, false, startBothReviewsRun, []review.Finding{revisionFinding("P2", "失败输出")})
			_, run, err := f.SubmitControl(host.Call{}, verification, nil)
			if err != nil {
				t.Fatal(err)
			}
			caller := reviewCodeModeCaller(t, run)
			if decided := decidedFindings(t, root, caller); len(decided) != 0 {
				t.Fatal("还没有处置的意见被列为已处置", decided)
			}
			adoptFindings(t, f, run)
			test.settle(t, root, f, caller)
			if decided := decidedFindings(t, root, caller); decided["失败输出"].disposition != test.disposition {
				t.Fatal("没有列出当前处置", decided)
			}
			correctFinding(t, root, f, "失败输出", "DISMISS", "accept")
			if decided := decidedFindings(t, root, caller); decided["失败输出"].disposition != "不采纳" {
				t.Fatal("处置没有按用户的决定改变", decided)
			}
		})
	}
}

func showRun(t *testing.T, f *app.Application) app.Run {
	t.Helper()
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	return run
}
