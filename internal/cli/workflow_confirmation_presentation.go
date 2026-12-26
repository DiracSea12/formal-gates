package cli

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	"formal-gates/internal/app"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/mcp"
	"formal-gates/internal/settings"
)

// workflowConfirmationItem explains one decision. A form shows its title and
// summary; the conversation shows the other fields.
type workflowConfirmationItem struct {
	source         map[string]string
	title, summary string
	// problem says in plain words what is being decided and why. original
	// quotes the host, the worker or the failed check behind it, labelled so.
	problem, original string
	// fix is the change the problem's author suggests; needsFix holds the
	// decision until the author has stated one.
	fix      string
	needsFix bool
	// change is the revision already made, action what confirming does and
	// options what each choice still open to the user leads to.
	change, action  string
	reason, effects string
	options         []string
}

const workflowPreparedConfirmation = "confirmationPresentation"

func workflowConfirmationHost(streams IO) (host.Call, host.Descriptor, bool) {
	call, callErr := workflowCaller(streams)
	descriptor, err := host.Lookup(call.Provider)
	return call, descriptor, callErr == nil && err == nil && call.Session != "" && call.Agent == "" && call.Parent == ""
}

// programShowsConfirmation reports a host whose program displays each
// confirmation body itself before the form opens.
func programShowsConfirmation(streams IO) bool {
	_, descriptor, main := workflowConfirmationHost(streams)
	return main && descriptor.DirectConfirmationPresentation && descriptor.ReadDisplayedMessage != nil
}

// These name the call that opens a waiting question again.
const (
	workflowDriveAgain = "再次调用 drive"
	workflowCallAgain  = "用原参数再次调用本工具"
)

// workflowUndisplayedText asks for the call whose program displays the body.
func workflowUndisplayedText(call string) string {
	return "有决定等用户处理。" + call + "，程序会显示正文并打开表单。"
}

func workflowReopenText(call string) string {
	return "原待办保留。" + call + "，程序会重新打开表单。"
}

func workflowUnansweredText(form *mcp.FormUnanswered, call string) string {
	return form.Error() + "，决定未提交，" + workflowReopenText(call)
}

func workflowFormUnavailable(streams IO, problem string, items ...workflowConfirmationItem) error {
	body := "请在推进流程的主会话中继续。"
	if _, _, main := workflowConfirmationHost(streams); main {
		body = workflowConfirmationBody(items)
	}
	return &workflowControlFeedbackRequired{feedback: body, problem: problem}
}

// fillWorkflowFixes takes the changes the caller states for the items without
// one, in the order the user reads them.
func fillWorkflowFixes(items []workflowConfirmationItem, fixes []string) {
	for index := range items {
		if len(fixes) != 0 && items[index].needsFix && items[index].fix == "" {
			items[index].fix, fixes = strings.TrimSpace(fixes[0]), fixes[1:]
		}
	}
}

// An inline channel owns its own display receipt. During consumption a
// manual display belongs to the exact body returned as a SHOW item.
func requireWorkflowConfirmation(streams IO, run workflowInlineRun, values settings.Values, items []workflowConfirmationItem) error {
	if len(items) == 0 {
		return nil
	}
	items = slices.Clone(items)
	if streams.holdInteraction == nil {
		fillWorkflowFixes(items, streams.presentation.Fixes)
	}
	missing := 0
	var sources []map[string]string
	for index := range items {
		item := &items[index]
		sources = append(sources, item.source)
		if item.needsFix && item.fix == "" {
			missing++
			item.fix = "本次候选尚未说明具体改法。"
		}
	}
	body := workflowConfirmationBody(items)
	feedback := &workflowControlFeedbackRequired{feedback: body, sources: sources}
	if !streams.feedbackInChat() {
		if missing != 0 {
			feedback.problem = "当前候选缺少具体改法。请先在原材料或候选说明里补齐。"
			return feedback
		}
		if _, err := terminalControlInput(streams); err != nil {
			return err
		}
		return writeWorkflowReviewText(streams.Stderr, body)
	}
	call, descriptor, main := workflowConfirmationHost(streams)
	if !main {
		feedback.problem = "当前工具未获得主对话的原生会话身份，未打开确认窗口。"
		return feedback
	}
	if missing != 0 {
		feedback.problem = fmt.Sprintf("下面有 %d 条还没有具体改法，请由原提出者补齐：用原参数重试同一调用，并在 presentation.fixes 里按这些条目的顺序各写一条。", missing)
		return feedback
	}
	marker := host.ConfirmationMarker(sources, body)
	if inline := streams.inlineConfirmation; inline != nil {
		// A run consumer binds the interaction hold while it consumes the run.
		return inline.requiresDisplay(streams.Context, workflowInlineDisplay{run: run, marker: marker, body: body, resumesRun: streams.holdInteraction != nil})
	}
	programShows := programShowsConfirmation(streams)
	if streams.holdInteraction != nil && !programShows {
		item, acknowledged := (app.Run{RunID: run.id}).ShowWork(marker, streams.show.Item)
		if acknowledged || streams.reopened {
			return nil
		}
		show := workflowShowText(item, body)
		feedback.show = &show
	} else if descriptor.ReadDisplayedMessage == nil {
		if streams.presentation.Shown == marker {
			return nil
		}
		feedback.problem = fmt.Sprintf("请将下面的正文单独原样发给用户，再用原参数重试同一调用，并加上 presentation.shown = %q，已填的 presentation.fixes 照旧带上。程序无法核对 %s 主对话是否已显示正文，将凭该重试打开表单。", marker, descriptor.ManifestName)
	} else {
		message, err := workflowDisplayedConfirmation(descriptor, call, values, marker, body)
		if message != "" && err == nil {
			return nil
		}
		switch {
		case programShows && streams.holdInteraction != nil:
			feedback.problem = workflowUndisplayedText(workflowDriveAgain)
		case programShows:
			feedback.problem = workflowUndisplayedText(workflowCallAgain)
		default:
			feedback.problem = fmt.Sprintf("当前 %s 连接未取得本次正文的原生显示回执，原决定仍待处理。请将下面的正文单独原样发给用户（%s），再用原参数重试同一调用。", descriptor.ManifestName, descriptor.ConfirmationOutlet)
		}
		if err != nil {
			feedback.problem = err.Error() + "。原决定仍待处理。"
		}
		if !programShows {
			feedback.problem = marker + "\n" + feedback.problem
		}
	}
	for index, source := range sources {
		feedback.sources[index] = maps.Clone(source)
		feedback.sources[index][workflowPreparedConfirmation] = marker
	}
	return feedback
}

func workflowConfirmationBody(items []workflowConfirmationItem) string {
	parts := make([]string, 0, len(items))
	for _, item := range items {
		parts = append(parts, item.text())
	}
	return strings.Join(parts, "\n\n")
}

func (item workflowConfirmationItem) text() string {
	lines := []string{strings.TrimSpace(item.problem)}
	if item.original != "" {
		lines = append(lines, item.original)
	}
	var options string
	for _, option := range item.options {
		options += "\n- " + option
	}
	seen := slices.Clone(lines)
	for _, field := range []struct{ label, value string }{
		{"建议改法", item.fix}, {"实际修改", item.change}, {"本次操作", item.action}, {"理由", item.reason}, {"影响", item.effects},
	} {
		if value := strings.TrimSpace(field.value); value != "" && !slices.Contains(seen, value) {
			seen = append(seen, value)
			lines = append(lines, field.label+"："+value)
		}
	}
	if options != "" {
		lines = append(lines, "可选处理："+options)
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

func (item workflowConfirmationItem) card() (string, error) {
	return workflowConfirmationCard(item.title, item.summary)
}

func workflowDisplayedConfirmation(descriptor host.Descriptor, call host.Call, values settings.Values, marker, body string) (string, error) {
	root, err := harness.NativeConfigRoot(call.Provider, values)
	if err != nil {
		return "", err
	}
	expected := workflowConfirmationDisplayText(body)
	return descriptor.ReadDisplayedMessage(call, root, marker, func(displayed string) bool {
		return workflowConfirmationDisplayText(displayed) == expected
	})
}

// The headings and Chinese sentence endings permit normal chat styling.
// File names, commands and content inside each sentence retain their bytes.
func workflowConfirmationDisplayText(body string) string {
	lines := strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n")
	for index, line := range lines {
		line = strings.TrimSpace(line)
		if !workflowDisplayHasLiteral(line) {
			line = strings.TrimRight(line, "。！？")
		}
		lines[index] = line
	}
	return strings.Join(slices.DeleteFunc(lines, func(line string) bool { return line == "" }), "\n")
}

func workflowDisplayHasLiteral(line string) bool {
	if strings.ContainsAny(line, "\\`") {
		return true
	}
	for index := 0; index < len(line); index++ {
		if line[index] == '/' && (index == 0 || index+1 == len(line) || !asciiDecimal(line[index-1]) || !asciiDecimal(line[index+1])) {
			return true
		}
	}
	return false
}

func asciiDecimal(ch byte) bool {
	return ch >= '0' && ch <= '9'
}

const (
	workflowConfirmationTitleLimit   = 12
	workflowConfirmationSummaryLimit = 48
)

// workflowSummary picks the most specific summary the form has room for.
func workflowSummary(candidates ...string) string {
	for _, summary := range candidates {
		if utf8.RuneCountInString(summary) <= workflowConfirmationSummaryLimit {
			return summary
		}
	}
	return ""
}

func workflowConfirmationCard(title, summary string) (string, error) {
	if strings.ContainsAny(title+summary, "\n\r") || utf8.RuneCountInString(title) > workflowConfirmationTitleLimit || utf8.RuneCountInString(summary) > workflowConfirmationSummaryLimit {
		return "", fmt.Errorf("CONFIRMATION_SUMMARY_REQUIRED: 请准备最多 %d 字的标题和最多 %d 字的单行摘要", workflowConfirmationTitleLimit, workflowConfirmationSummaryLimit)
	}
	return title + "\n\n" + summary, nil
}
