package cli

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
)

const workflowConfirmationURI = "ui://formal-gates/workflow-confirmation.html"
const workflowConfirmationReceiptTool = harness.NativeConfirmationReceiptTool
const workflowConfirmationMetadata = "formal-gates/confirmation"

//go:embed workflow_confirmation.html
var workflowConfirmationHTML string

func workflowConfirmationApp() *harness.MCPApp {
	tools := confirmationTools()
	for _, entry := range tools {
		tool := entry.(map[string]any)
		if host.WorkflowPresentationTool(tool["name"].(string)) {
			tool["_meta"] = map[string]any{
				"ui":        map[string]any{"resourceUri": workflowConfirmationURI},
				"openai/ui": map[string]any{"preferredModelDisplayMode": "inline"},
			}
		}
	}
	return &harness.MCPApp{
		Client: "codex-mcp-client", URI: workflowConfirmationURI, HTML: workflowConfirmationHTML,
		Tools: append(tools, map[string]any{
			"name": workflowConfirmationReceiptTool, "description": "Continue the original confirmation after its body is visible.",
			"inputSchema": map[string]any{"type": "object", "additionalProperties": false,
				"properties": map[string]any{"receipt": map[string]any{"type": "string"}},
				"required":   []string{"receipt"}},
			"_meta": map[string]any{"ui": map[string]any{"visibility": []string{"app"}}},
		}),
	}
}

type workflowInlineRun struct {
	root, id string
}

type workflowInlineDisplay struct {
	run          workflowInlineRun
	marker, body string
	// resumesRun marks a display prepared while its run is consumed. The
	// callback resumes that run instead of replaying the original call.
	resumesRun bool
}

// Native delivery belongs to the live connection. A foreground-only host
// selects a display from the immutable payload in its projected reply.
// callback is the receipt whose display callback this call replays. A
// callback only admits the user's answer; the original controller receives
// every resulting operation. failure is why that answer never came.
type workflowInlineConfirmation struct {
	mu       sync.Mutex
	receipt  *workflowInlineReceipt
	display  *workflowInlineDisplay
	forward  func(context.Context, *workflowInlineDisplay) error
	callback *workflowInlineReceipt
	failure  error
}

func (inline *workflowInlineConfirmation) awaitingReceipt() bool {
	inline.mu.Lock()
	defer inline.mu.Unlock()
	return inline.receipt != nil
}

func (inline *workflowInlineConfirmation) requiresDisplay(ctx context.Context, view workflowInlineDisplay) error {
	inline.mu.Lock()
	if receipt := inline.receipt; receipt != nil && receipt.run == view.run {
		defer inline.mu.Unlock()
		if receipt.marker != view.marker {
			return fmt.Errorf("当前待办已变化，原确认未打开")
		}
		inline.receipt = nil
		return nil
	}
	inline.mu.Unlock()
	pending := &workflowControlFeedbackRequired{}
	if inline.forward == nil {
		// Let the controller collect this callback's outcome before its next
		// drive publishes another question for the same run.
		if callback := inline.callback; callback == nil || callback.completed == nil {
			pending.display = &view
		} else if callback.run == view.run {
			callback.nextDisplay.Store(true)
		}
		pending.problem = "等待当前宿主显示本次确认正文，原决定仍待处理。"
	} else if err := inline.forward(ctx, &view); err != nil {
		pending.problem = fmt.Sprintf("HOST_PRESENTATION_UNAVAILABLE: 确认正文投递失败，原决定仍待处理。%v", err)
	} else {
		pending.problem = "本次确认由原连接异步处理，无需补发。本次返回无法判断确认卡是否已弹出。程序收到原对话的正文显示回执后自动打开确认选项，用户答复另行接纳。"
	}
	return pending
}

func (value workflowConsumption) confirmationDisplay() *workflowInlineDisplay {
	if display := value.inlineDisplay; display != nil && display.run.id == value.Run.RunID && !workflowFinished(value.Run.Status) {
		return display
	}
	for _, id := range slices.Sorted(maps.Keys(value.Children)) {
		if display := value.Children[id].confirmationDisplay(); display != nil {
			return display
		}
	}
	return nil
}

func (value workflowConsumption) failedInteraction(runID string) error {
	if value.Run.RunID == runID {
		return value.interactionFailure
	}
	return value.Children[runID].interactionFailure
}

type workflowInlineReceipt struct {
	token, marker, name string
	body                string
	continuation        string
	run                 workflowInlineRun
	resumesRun          bool
	caller              host.Call
	arguments, metadata json.RawMessage
	completed           chan struct{}
	claimed             bool
	accepted            atomic.Bool
	stored              atomic.Bool
	nextDisplay         atomic.Bool
	completionMu        sync.Mutex
	returned            bool
	interacting         bool
	interrupted         bool
	outcome             workflowInlineOutcome
}

type workflowInlineReceipts struct {
	mu      sync.Mutex
	pending map[string]*workflowInlineReceipt
	owner   func(string, uint64, bool)
}

func workflowDisplayScope(token string) string { return "confirmation-display:" + token }

func workflowInlineController(caller host.Call) bool {
	return caller.Provider == host.Codex && caller.Source.Transport == host.CodexCodeModeTransport &&
		caller.Session != "" && caller.Turn != "" && caller.CodeModeCorrelation && caller.Agent == "" && caller.Parent == ""
}

// Record is already a slot-free worker call on connected launchers. This
// payload observes only the original controller's display rendezvous.
func workflowInlineWaitToken(name string, raw json.RawMessage) string {
	if name != host.WorkerTool {
		return ""
	}
	var input struct {
		Operation string
		Arguments struct{ ConfirmationContinuation string }
	}
	if json.Unmarshal(raw, &input) == nil && input.Operation == "record" {
		return input.Arguments.ConfirmationContinuation
	}
	return ""
}

type workflowInlineContinuation struct {
	Token string `json:"token"`
	Root  string `json:"root"`
	RunID string `json:"runId"`
}

// continued hands the controller its rendezvous, apart from the display
// capability of the MCP App. The controller resumes the display's own run after
// admission.
func (receipt *workflowInlineReceipt) continued(program any) any {
	facts, _ := program.(workflowHostFacts)
	if facts.NativeContinuation == nil {
		facts.NativeContinuation = &workflowNativeContinuation{}
	}
	facts.NativeContinuation.ReturnToCaller = true
	facts.NativeContinuation.Confirmation = &workflowInlineContinuation{receipt.continuation, receipt.run.root, receipt.run.id}
	return facts
}

func (run workflowInlineRun) displayKey(session, name string) string {
	key := session + "\x00" + run.root + "\x00" + run.id
	if run.id == "" {
		key += name
	}
	return key
}

func (receipts *workflowInlineReceipts) reserve(view *workflowInlineDisplay, name string, arguments, metadata json.RawMessage, caller host.Call, appPresentation, forward bool) (*workflowInlineReceipt, bool) {
	receipts.mu.Lock()
	defer receipts.mu.Unlock()
	if receipts.pending == nil {
		receipts.pending = make(map[string]*workflowInlineReceipt)
	}
	key := view.run.displayKey(caller.Session, name)
	previous := receipts.pending[key]
	if previous != nil && !previous.finished() {
		sameCall := previous.caller.Turn == caller.Turn && previous.caller.ItemID == caller.ItemID
		if previous.claimed && previous.completed != nil || previous.marker == view.marker && (forward || sameCall) {
			return previous, false
		}
	}
	receipt := &workflowInlineReceipt{
		token: rand.Text(), marker: view.marker, name: name, run: view.run, resumesRun: view.resumesRun, caller: caller,
		arguments: arguments, metadata: metadata, body: view.body,
	}
	if appPresentation && view.run.id != "" && workflowInlineController(caller) {
		receipt.completed = make(chan struct{})
		receipt.continuation = rand.Text()
	}
	receipts.pending[key] = receipt
	receipts.reportOwner(receipt, false)
	if previous != nil {
		receipts.reportOwner(previous, true)
	}
	return receipt, true
}

func (receipts *workflowInlineReceipts) release(receipt *workflowInlineReceipt) {
	receipts.mu.Lock()
	defer receipts.mu.Unlock()
	key := receipt.run.displayKey(receipt.caller.Session, receipt.name)
	if receipts.pending[key] == receipt {
		delete(receipts.pending, key)
		receipts.reportOwner(receipt, true)
	}
}

func (receipts *workflowInlineReceipts) forward(ctx context.Context, channel *harness.HostChannel, view *workflowInlineDisplay, name string, arguments, metadata json.RawMessage, caller host.Call) error {
	receipt, fresh := receipts.reserve(view, name, arguments, metadata, caller, false, true)
	if !fresh {
		return nil
	}
	delivery, cancel := context.WithTimeout(ctx, serveLivenessPingTimeout)
	defer cancel()
	result, err := channel.Forward(delivery, harness.NativeConfirmationDisplay, map[string]string{
		"session": caller.Session, "receipt": receipt.token, "body": receipt.body,
	})
	var ack struct{ OK bool }
	if err == nil && json.Unmarshal(result, &ack) == nil && ack.OK {
		return nil
	}
	receipts.release(receipt)
	if err != nil {
		return err
	}
	return fmt.Errorf("宿主未确认投递。")
}

func (receipts *workflowInlineReceipts) publish(view *workflowInlineDisplay, name string, arguments, metadata json.RawMessage, caller host.Call, reply harness.MCPToolResult, appPresentation bool) harness.MCPToolResult {
	receipt, _ := receipts.reserve(view, name, arguments, metadata, caller, appPresentation, false)
	reply.Metadata = map[string]any{workflowConfirmationMetadata: map[string]string{"body": receipt.body, "receipt": receipt.token}}
	if appPresentation {
		reply.Metadata["ui"] = map[string]any{"resourceUri": workflowConfirmationURI}
	}
	if receipt.completed != nil && receipt.caller.Turn == caller.Turn && receipt.caller.ItemID == caller.ItemID {
		reply.Program = receipt.continued(reply.Program)
	}
	return reply
}

func (receipts *workflowInlineReceipts) reportOwner(receipt *workflowInlineReceipt, release bool) {
	if receipts.owner == nil {
		return
	}
	receipts.owner(workflowDisplayScope(receipt.token), 0, release)
	if receipt.continuation != "" {
		receipts.owner(workflowDisplayScope(receipt.continuation), 0, release)
	}
}

func (receipt *workflowInlineReceipt) finished() bool {
	select {
	case <-receipt.completed:
		return true
	default:
		return false
	}
}

func (receipt *workflowInlineReceipt) complete(ctx context.Context, reply harness.MCPToolResult, err error) {
	receipt.completionMu.Lock()
	defer receipt.completionMu.Unlock()
	receipt.returned = true
	receipt.outcome = workflowInlineOutcome{Status: "pending", Text: reply.Text, Result: reply.Program}
	if err != nil {
		receipt.outcome.Text = strings.TrimSpace(reply.Text + "\n\n" + err.Error())
	}
	receipt.interrupted = receipt.interrupted || ctx.Err() != nil || workflowInlineInterrupted(err)
	if !receipt.interacting {
		close(receipt.completed)
	}
}

func workflowInlineInterrupted(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// A cancelled foreground reply may return before the hosted interaction
// finishes saving or admitting the real response.
func (receipt *workflowInlineReceipt) beginInteraction() bool {
	receipt.completionMu.Lock()
	defer receipt.completionMu.Unlock()
	if receipt.returned {
		return false
	}
	receipt.interacting = true
	return true
}

func (receipt *workflowInlineReceipt) endInteraction(err error) {
	receipt.completionMu.Lock()
	defer receipt.completionMu.Unlock()
	receipt.interacting = false
	receipt.interrupted = receipt.interrupted || workflowInlineInterrupted(err)
	if receipt.returned {
		close(receipt.completed)
	}
}

type workflowInlineOutcome struct {
	Status string `json:"confirmationStatus"`
	Text   string `json:"text,omitempty"`
	Result any    `json:"result,omitempty"`
}

func (receipts *workflowInlineReceipts) wait(ctx context.Context, token string, caller host.Call) workflowInlineOutcome {
	var current *workflowInlineReceipt
	receipts.mu.Lock()
	for _, receipt := range receipts.pending {
		if receipt.continuation == token && receipt.completed != nil && workflowInlineController(caller) &&
			receipt.caller.Session == caller.Session && receipt.caller.Turn == caller.Turn && receipt.caller.ItemID == caller.ItemID {
			current = receipt
			break
		}
	}
	receipts.mu.Unlock()
	if current == nil {
		return workflowInlineOutcome{Status: "inactive"}
	}
	// Bound an individual MCP call independently of the decision lifetime.
	timer := time.NewTimer(15 * time.Second)
	defer timer.Stop()
	select {
	case <-current.completed:
		if current.accepted.Load() {
			return workflowInlineOutcome{Status: "accepted"}
		}
		if current.nextDisplay.Load() || current.interrupted && current.stored.Load() {
			return workflowInlineOutcome{Status: "resume"}
		}
		return current.outcome
	case <-ctx.Done():
		return workflowInlineOutcome{Status: "inactive"}
	case <-timer.C:
		return workflowInlineOutcome{Status: "waiting"}
	}
}

// claim returns no receipt when no live display owns the token.
func (receipts *workflowInlineReceipts) claim(token, session string, replacedProgram bool, dependencies app.Dependencies) (_ *workflowInlineReceipt, claimErr error) {
	if session == "" || token == "" {
		return nil, fmt.Errorf("当前显示回执缺少原对话或原待办")
	}
	receipts.mu.Lock()
	var claimed *workflowInlineReceipt
	for _, receipt := range receipts.pending {
		if receipt.token != token || receipt.claimed {
			continue
		}
		claimed = receipt
		if receipt.caller.Session == session && !replacedProgram {
			receipt.claimed = true
		}
		break
	}
	receipts.mu.Unlock()
	if claimed == nil {
		return nil, nil
	}
	if claimed.caller.Session != session {
		return nil, fmt.Errorf("当前显示回执不属于原对话，原确认未打开")
	}
	if replacedProgram {
		return nil, fmt.Errorf("确认来源已换用新版程序，原决定仍待处理")
	}
	defer func() {
		if claimErr != nil {
			if claimed.completed != nil {
				close(claimed.completed)
				receipts.reportOwner(claimed, true)
			} else {
				receipts.release(claimed)
			}
		}
	}()
	if claimed.run.id != "" {
		owner, err := dependencies.Open(claimed.run.root, claimed.run.id)
		if err != nil {
			return nil, err
		}
		run, err := owner.Show()
		if err != nil {
			return nil, err
		}
		if workflowFinished(run.Status) {
			return nil, fmt.Errorf("当前待办已结束，原确认未打开")
		}
	}
	return claimed, nil
}
