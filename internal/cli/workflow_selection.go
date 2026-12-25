package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/harness"
	"formal-gates/internal/panel"
	"formal-gates/internal/settings"
)

func missingWorkflowRun(id string) error {
	if id == "" {
		return errors.New("no unfinished engine run; read a finished run with --run-id or workflow diagnose")
	}
	return errors.New("UNSUPPORTED_RUN_VERSION: current engine run not found; use workflow diagnose")
}

// selectWorkflowRun resolves a public reentry from existing engine authority.
func (streams IO) selectWorkflowRun(root string, runID *string, position int, out io.Writer) (*app.Application, bool, error) {
	return streams.resolveWorkflowRun(root, runID, position, out, false)
}

func (streams IO) resolveWorkflowRun(root string, runID *string, position int, out io.Writer, drive bool) (*app.Application, bool, error) {
	if position < 0 || position != 0 && strings.TrimSpace(*runID) != "" {
		return nil, true, fmt.Errorf("select a run number or an exact run-id, not both")
	}
	if strings.TrimSpace(*runID) != "" {
		f, _, err := streams.openEngineIfPresent(root, *runID)
		return f, true, err
	}
	var replySession string
	if streams.nativeTool == "drive" {
		if session, err := workflowNativeSession(streams); err == nil {
			replySession = session
		}
	}
	runs, err := streams.workflowRunChoices(root, replySession)
	if err != nil {
		return nil, true, err
	}
	if position > len(runs) {
		return nil, true, fmt.Errorf("run number is not in the current choices")
	}
	if position == 0 && len(runs) > 1 {
		text, err := streams.workflowChoiceText(runs, drive)
		if err != nil {
			return nil, false, err
		}
		fmt.Fprintln(out, text)
		return nil, false, nil
	}
	if len(runs) == 0 {
		return nil, true, nil
	}
	if position == 0 {
		position = 1
	}
	selected := runs[position-1]
	*runID = selected.id
	return selected.app, true, selected.openErr
}

// workflowRunChoice is one top-level run as users select it by number.
type workflowRunChoice struct {
	id      string
	state   app.Run
	app     *app.Application
	openErr error
}

func (choice workflowRunChoice) text(number int) string {
	text := fmt.Sprintf("%d. %s", number, choice.id)
	if choice.openErr != nil {
		return text + "，无法读取：" + choice.openErr.Error()
	}
	if receipt := choice.state.IntakeConfirmationReceipt; receipt != nil {
		text += "，需求 " + receipt.RequirementSource
	}
	return text + "，" + workflowRunStatusText(choice.state)
}

// workflowChoiceText lists the runs to choose from. A drive also hands over the
// work each of them has open.
func (streams IO) workflowChoiceText(choices []workflowRunChoice, drive bool) (string, error) {
	lines := []string{"有多个流程，用 run 填写下面的序号选择一个："}
	for index, choice := range choices {
		lines = append(lines, choice.text(index+1))
	}
	reply := workflowConversation{parts: []string{strings.Join(lines, "\n")}}
	for _, choice := range choices {
		if !drive || choice.openErr != nil {
			continue
		}
		current := []app.Run{choice.state}
		if len(choice.state.SliceChildren) > 0 {
			var err error
			current, err = choice.app.ControlRunStates()
			if err != nil {
				return "", err
			}
		}
		work, err := workflowWork(streams, choice.app, current)
		if err != nil {
			return "", err
		}
		reply.work = append(reply.work, work...)
	}
	if len(reply.work) != 0 {
		reply.say("可以直接用 reply.item 回答下面的工作项。用户要求继续其他流程时，再按序号选择。")
	}
	return reply.text(), nil
}

// workflowRunChoices retains the unfinished choices first. A native drive can
// also reenter a terminal run with an unread reply from its own session.
func (streams IO) workflowRunChoices(root, replySession string) ([]workflowRunChoice, error) {
	ids, terminal, err := app.RunIDs(root, replySession != "")
	if err != nil {
		return nil, err
	}
	parents, opened, err := streams.terminalReplyParents(root, terminal, replySession)
	if err != nil {
		return nil, err
	}
	for _, id := range terminal {
		if parents[id] {
			ids = append(ids, id)
		}
	}
	var runs []workflowRunChoice
	for _, id := range ids {
		f, run, err := streams.openRunChoice(root, id, terminal, opened)
		if err != nil {
			// Its immutable request identifies children.
			body, readErr := os.ReadFile(filepath.Join(root, app.EngineNamespace, id, "request.json"))
			var request app.StartRequest
			if readErr == nil && json.Unmarshal(body, &request) == nil && request.MasterRunID != "" {
				continue
			}
		} else if run.MasterRunID != "" {
			continue
		}
		runs = append(runs, workflowRunChoice{id: id, state: run, app: f, openErr: err})
	}
	return runs, nil
}

// openedTerminalRun is a finished run the reply scan opened and read once; its
// error stays with that run alone.
type openedTerminalRun struct {
	app *app.Application
	run app.Run
	err error
}

// openRunChoice opens and reads a listed run, reusing a finished run the reply
// scan already read. A finished run keeps its original admission when its
// installation record has since been removed.
func (streams IO) openRunChoice(root, id string, terminal []string, opened map[string]openedTerminalRun) (*app.Application, app.Run, error) {
	if read, ok := opened[id]; ok {
		return read.app, read.run, read.err
	}
	var f *app.Application
	var err error
	if slices.Contains(terminal, id) {
		f, err = streams.Application.Open(root, id)
	} else {
		f, _, err = streams.openEngineIfPresent(root, id)
	}
	if err != nil {
		return f, app.Run{}, err
	}
	run, err := f.Show()
	return f, run, err
}

// terminalReplyParents finds the runs holding an unread reply the session may
// take. A finished run that cannot be opened or read is listed as unavailable
// with its own error and does not stop the other runs from being selected.
func (streams IO) terminalReplyParents(root string, ids []string, session string) (map[string]bool, map[string]openedTerminalRun, error) {
	parents := make(map[string]bool)
	opened := make(map[string]openedTerminalRun)
	for _, id := range ids {
		saved, err := readPendingWorkflowUserReplies(root, id, true)
		if err != nil {
			return nil, nil, err
		}
		if len(saved) == 0 {
			continue
		}
		read := openedTerminalRun{}
		if read.app, read.err = streams.Application.Open(root, id); read.err == nil {
			var replies []workflowUserReply
			if replies, read.err = qualifyWorkflowUserReplies(read.app, saved); read.err == nil && slices.ContainsFunc(replies, func(reply workflowUserReply) bool { return reply.acceptedIn(session) }) {
				read.run, read.err = read.app.Show()
			} else if read.err == nil {
				continue
			}
		}
		opened[id] = read
		if read.err == nil && read.run.MasterRunID != "" {
			parents[read.run.MasterRunID] = true
		} else {
			parents[id] = true
		}
	}
	return parents, opened, nil
}

// openPanelNotice tells the user where an intake with an open panel is selected.
const openPanelNotice = "配置选择面板已打开：请在面板中选择并启动；想改在对话中选择，关闭面板即可。"

// intakeEntry is the intake a selection command names, with the configuration
// it proposes to the user.
type intakeEntry struct {
	root, path    string
	position      int
	configuration string
}

func parseIntakeEntry(flags *flag.FlagSet, args []string, streams IO) (entry intakeEntry, code int, err error, done bool) {
	root := flags.String("root", ".", "project directory")
	intake := flags.Int("intake", 0, "original intake position")
	candidate := flags.String("intake-receipt", "", "exact original intake candidate file")
	configuration := flags.String("configuration", "", "saved configuration to propose; omitted keeps the one already selected")
	if code, err, done := parseFlagSet(flags, args, streams.Stdout); done {
		return entry, code, err, true
	}
	if *intake < 0 || (*intake == 0) == (*candidate == "") {
		return entry, 1, fmt.Errorf("select an original intake position"), true
	}
	entry.position, entry.configuration = *intake, *configuration
	if entry.root, err = filepath.Abs(*root); err != nil {
		return entry, 1, err, true
	}
	if *candidate != "" {
		entry.path, err = filepath.Abs(*candidate)
	} else {
		var found bool
		entry.path, found, err = selectOriginalPayload(workflowPayloadDirectory(entry.root, "", "intake"), *intake, streams.Stdout)
		if err == nil && !found {
			err = fmt.Errorf("no saved intake candidate")
		}
	}
	return entry, 1, err, err != nil
}

// runWorkflowSelect records the user's choice at a terminal. The terminal is
// not the main conversation, which starts the run itself.
func runWorkflowSelect(args []string, streams IO) (int, error) {
	entry, code, err, done := parseIntakeEntry(newFlagSet("workflow select", streams), args, streams)
	if done {
		return code, err
	}
	configuration, note, err := selectIntakeConfiguration(streams, entry)
	if err != nil {
		return 1, err
	}
	text := intakeSelectedText(streams, configuration, entry.position)
	if note != "" {
		text += "\n用户说明：" + note
	}
	return printText(streams.Stdout, text)
}

// runIntakeSelection takes an intake to its run: it returns the run the intake
// already has, or starts one with the user's choice, asking for it first when
// none is recorded.
func runIntakeSelection(args []string, streams IO) (int, error) {
	flags := newFlagSet("select_intake", streams)
	packageRoot := flags.String("package-root", "", "")
	entry, code, err, done := parseIntakeEntry(flags, args, streams)
	if done {
		return code, err
	}
	receipt, err := readEngineIntakeReceipt(entry.path)
	if err != nil {
		return 1, err
	}
	runID, err := app.IntakeRun(entry.root, receipt.IntakeID)
	if err != nil {
		return 1, err
	}
	if runID != "" {
		f, _, err := streams.openEngineIfPresent(entry.root, runID)
		if err != nil {
			return 1, err
		}
		if _, err := printText(streams.Stdout, "这份受理已经启动，没有另建 run，当前状态如下。要另起一个，请重新预检。\n"); err != nil {
			return 1, err
		}
		return printCurrentWorkflowRun(streams, f, nil)
	}
	configuration, note, err := selectIntakeConfiguration(streams, entry)
	if err != nil {
		return 1, err
	}
	chosen := "用户选定配置「" + configuration + "」。"
	if note != "" {
		chosen += "\n用户说明：" + note
	}
	if _, err := printText(streams.Stdout, chosen+"\n"); err != nil {
		return 1, err
	}
	start := []string{"--root", entry.root, "--intake", strconv.Itoa(entry.position)}
	if *packageRoot != "" {
		start = append(start, "--package-root", *packageRoot)
	}
	return runWorkflowStart(start, streams)
}

// selectIntakeConfiguration returns the user's choice for an intake with the
// note given in the form. An open panel is the intake's only selection entry
// until it closes. Otherwise a recorded choice stands, and only a different
// proposal, or the lack of a valid choice, asks the user.
func selectIntakeConfiguration(streams IO, entry intakeEntry) (configuration, note string, err error) {
	ctx := streams.Context
	if ctx == nil {
		ctx = context.Background()
	}
	result, err := panel.WaitOpenIntake(ctx, entry.root, entry.path, func() {
		harness.NoteDuty(ctx, openPanelNotice)
		if streams.Stderr != nil {
			fmt.Fprintln(streams.Stderr, openPanelNotice)
		}
	})
	if err != nil {
		return "", "", err
	}
	if result != nil && result.Status == "selected" {
		selection, err := app.CheckIntakeSelection(entry.root, entry.path, "", "")
		return selection.Configuration, "", err
	}
	original, originalErr := app.CheckIntakeSelection(entry.root, entry.path, "", "")
	selection, err := app.SelectIntake(ctx, entry.root, entry.path, entry.configuration, func(choice app.IntakeSelection, configured settings.Effective, preview app.IntakePreview) (err error) {
		note, err = confirmIntakeSelection(streams, choice, original.Configuration, configured, preview)
		return err
	}, nil, "")
	if errors.Is(err, errUserControlCancelled) && originalErr == nil {
		err = fmt.Errorf("%w\n%s", err, intakeSelectedText(streams, original.Configuration, entry.position))
	}
	if err != nil {
		return "", "", err
	}
	return selection.Configuration, note, panel.SelectOpenIntake(ctx, entry.root, entry.path, selection.Configuration)
}

// confirmIntakeSelection asks the user to select the proposed configuration.
// The program presents the saved material and configuration before the short
// native form. original is the choice this one would replace, if any. The
// result preserves the user's optional note.
func confirmIntakeSelection(streams IO, choice app.IntakeSelection, original string, configured settings.Effective, preview app.IntakePreview) (string, error) {
	if streams.nativeForm == nil {
		if streams.feedbackInChat() {
			return "", fmt.Errorf("USER_CONTROL_REQUIRED: 当前宿主不支持表单。请用户在配置面板或交互终端中亲自选择本次路线和配置。")
		}
		if _, err := terminalControlInput(streams); err != nil {
			return "", err
		}
	}
	materials := "需求与方案：" + preview.IntakeCandidate.RequirementSource + "。"
	if preview.IntakeCandidate.RequirementSource != preview.SolutionSource {
		materials = "需求：" + preview.IntakeCandidate.RequirementSource + "。\n方案：" + preview.SolutionSource + "。"
	}
	details := materials + intakeBaselineText(preview.IntakeCandidate) + "\n" + workflowIntakeSelectionDetails(configured, streams.connectionProvider())
	problem := "请选择本次要走的路线和配置。"
	if original != "" {
		problem = "原来选定的是配置「" + original + "」，这次提议改用「" + choice.Configuration + "」。"
	}
	item := workflowConfirmationItem{
		source:  map[string]string{"intake": choice.IntakeID, "selection": choice.Digest},
		problem: problem,
		action:  "确认后按配置「" + choice.Configuration + "」直接启动。",
		effects: details,
	}
	if err := requireWorkflowConfirmation(streams, workflowInlineRun{}, configured.Values, []workflowConfirmationItem{item}); err != nil {
		return "", err
	}
	message, err := workflowConfirmationCard("确认本次路线", "采用「"+choice.Configuration+"」配置，确认后按所选路线启动。")
	if err != nil {
		message, err = workflowConfirmationCard("确认本次路线", "按对话中的已保存配置启动，确认后直接继续。")
	}
	if err != nil {
		return "", err
	}
	form := harness.ConfirmationForm(message)
	action, note, err := workflowConfirmationAnswer(&form, workflowNativeForm(streams)(&form))
	if err != nil {
		return "", err
	}
	if action != "accept" && note != "" {
		return "", fmt.Errorf("%w\n用户说明：%s", errUserControlCancelled, note)
	}
	if action != "accept" {
		return "", errUserControlCancelled
	}
	return note, nil
}

func workflowIntakeSelectionDetails(selected settings.Effective, provider string) string {
	configured := selected.Configuration
	var nodes []string
	for _, node := range definition.MainFlowNodes() {
		if configured.FlowNodeRuns(node.ID) {
			nodes = append(nodes, definition.DutyName(node.ID))
		}
	}
	qaModes := cmp.Or(qaModeNames.Replace(strings.Join(configured.QAModes, "、")), "未选择")
	lines := []string{
		"启用节点：" + strings.Join(nodes, "、") + "。",
		"QA：" + qaModes + "。质量门：" + configuredGatesText(configured) + "。",
	}
	defaults := settings.ExecutionChoice{Provider: provider, Model: selected.Values.Model, ReasoningEffort: selected.Values.ReasoningEffort}
	var rounds, inheriting []string
	for _, node := range definition.ExecutionNodes() {
		if key := settings.RoundLimitKey(node.ID); slices.Contains(settings.RoundLimitNodes, key) {
			source := "默认"
			if _, saved := configured.RoundLimits[key]; saved {
				source = "已保存"
			}
			rounds = append(rounds, fmt.Sprintf("%s %d 轮（%s）", definition.DutyName(node.ID), configured.RoundLimit(node.ID), source))
		}
		choice := configured.Execution[node.ID]
		if parts := executionChoiceParts(choice); len(parts) > 0 {
			parts = append(parts, inheritedExecutionParts(choice, defaults)...)
			lines = append(lines, definition.DutyName(node.ID)+"："+strings.Join(parts, "，")+"。")
		} else if configured.FlowNodeRuns(node.ID) {
			inheriting = append(inheriting, definition.DutyName(node.ID))
		}
	}
	if len(inheriting) > 0 {
		parts := inheritedExecutionParts(settings.ExecutionChoice{}, defaults)
		lines = append(lines, strings.Join(inheriting, "、")+"："+strings.Join(parts, "，")+"。")
	}
	lines = append(lines, "自动轮数上限："+strings.Join(rounds, "，")+"。")
	return strings.Join(lines, "\n")
}
