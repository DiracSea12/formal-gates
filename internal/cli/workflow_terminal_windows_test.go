package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/mcp"

	uv "github.com/charmbracelet/ultraviolet"
	"golang.org/x/sys/windows"
)

// Read rendered cells after readline has repainted, not the stream of writes.
func workflowConsoleScreen(t *testing.T, output windows.Handle) string {
	t.Helper()
	var info windows.ConsoleScreenBufferInfo
	if err := windows.GetConsoleScreenBufferInfo(output, &info); err != nil {
		t.Fatal(err)
	}
	cells := make([]uint16, int(info.Size.X)*int(info.CursorPosition.Y+1))
	var n uint32
	read := windows.NewLazySystemDLL("kernel32.dll").NewProc("ReadConsoleOutputCharacterW")
	if ok, _, err := read.Call(uintptr(output), uintptr(unsafe.Pointer(&cells[0])), uintptr(len(cells)), 0, uintptr(unsafe.Pointer(&n))); ok == 0 {
		t.Fatal(err)
	}
	return strings.TrimRight(windows.UTF16ToString(cells[:n]), " ")
}

func workflowTestConsole(t *testing.T) (*os.File, *os.File) {
	t.Helper()
	// Only the child has a new console. Never attach to the caller's keyboard.
	const peer = "FORMAL_GATES_TEST_TERMINAL"
	if os.Getenv(peer) != "console" {
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v")
		cmd.Env = append(os.Environ(), peer+"=console")
		cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_CONSOLE, HideWindow: true}
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatal(err, string(output))
		} else {
			t.Log(string(output))
		}
		return nil, nil
	}
	open := func(name string) *os.File {
		file, err := os.OpenFile(name, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { file.Close() })
		return file
	}
	input, output := open("CONIN$"), open("CONOUT$")
	var pid uint32
	list := windows.NewLazySystemDLL("kernel32.dll").NewProc("GetConsoleProcessList")
	if n, _, err := list.Call(uintptr(unsafe.Pointer(&pid)), 1); n != 1 || pid != uint32(os.Getpid()) {
		t.Fatalf("the test console is not private: count %d, pid %d, %v", n, pid, err)
	}
	if err := windows.SetStdHandle(windows.STD_INPUT_HANDLE, windows.Handle(input.Fd())); err != nil {
		t.Fatal(err)
	}
	os.Stdin = input
	return input, output
}

// A Windows INPUT_RECORD carrying a KEY_EVENT_RECORD for this private console.
func writeConsoleDigits(t *testing.T, input *os.File, digits ...uint16) {
	t.Helper()
	type key struct {
		kind                     uint16
		down                     uint32
		repeat, code, scan, char uint16
		modifiers                uint32
	}
	var events []key
	for _, digit := range digits {
		events = append(events,
			key{kind: windows.KEY_EVENT, down: 1, repeat: 1, code: digit, char: digit},
			key{kind: windows.KEY_EVENT, down: 1, repeat: 1, code: windows.VK_RETURN, char: '\r'})
	}
	var n uint32
	write := windows.NewLazySystemDLL("kernel32.dll").NewProc("WriteConsoleInputW")
	if ok, _, err := write.Call(input.Fd(), uintptr(unsafe.Pointer(&events[0])), uintptr(len(events)), uintptr(unsafe.Pointer(&n))); ok == 0 || int(n) != len(events) {
		t.Fatal("writing to the isolated console", n, err)
	}
}

func consoleMode(t *testing.T, handle windows.Handle) uint32 {
	t.Helper()
	var flags uint32
	if err := windows.GetConsoleMode(handle, &flags); err != nil {
		t.Fatal(err)
	}
	return flags
}

func TestWorkflowTerminalConsole(t *testing.T) {
	input, output := workflowTestConsole(t)
	if input == nil {
		return
	}
	in, out := windows.Handle(input.Fd()), windows.Handle(output.Fd())
	initialIn := consoleMode(t, in)
	t.Run("output setup failure", func(t *testing.T) {
		closed, err := os.OpenFile("CONOUT$", os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := closed.Close(); err != nil {
			t.Fatal(err)
		}
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		session := newWorkflowTerminal(ctx, stop, input)
		if err := session.initialize(closed); err == nil || consoleMode(t, in) != initialIn || session.IsOpen() {
			t.Fatal("failed output setup retained the input", err, consoleMode(t, in))
		}
	})
	const vt = windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING | windows.ENABLE_PROCESSED_OUTPUT
	for _, tc := range []struct {
		name     string
		mode     uint32
		redirect bool
	}{
		{"plain", windows.ENABLE_PROCESSED_OUTPUT | windows.ENABLE_WRAP_AT_EOL_OUTPUT, false},
		{"vt", vt | windows.ENABLE_WRAP_AT_EOL_OUTPUT, false},
		{"redirect", windows.ENABLE_WRAP_AT_EOL_OUTPUT, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := windows.SetConsoleMode(out, tc.mode); err != nil {
				t.Fatal(err)
			}
			if !tc.redirect {
				old := os.Stdout
				os.Stdout = output
				defer func() { os.Stdout = old }()
			} else if userTerminal(os.Stdout) {
				t.Fatal("the standard output must be redirected")
			}
			start := len(workflowConsoleScreen(t, out))
			ctx, stop := context.WithCancel(t.Context())
			session := newWorkflowTerminal(ctx, stop, input)
			defer func() {
				stop()
				if err := session.Close(); err != nil {
					t.Error(err)
				}
				if consoleMode(t, out) != tc.mode || consoleMode(t, in) != initialIn {
					t.Errorf("console not restored: input %#x output %#x", consoleMode(t, in), consoleMode(t, out))
				}
			}()
			streams := IO{Context: ctx, Stdin: input, Stderr: output, terminal: session}
			session.pending = []uv.Event{uv.PasteEvent{Content: "2\nnote-" + tc.name + "\n"}}
			form := mcp.ConfirmationForm("Decision " + tc.name)
			action, note, err := workflowConfirmationAnswer(&form, readTerminalWorkflowForm(streams, &form, []string{"reason"}))
			if err != nil || action != "decline" || note != "note-"+tc.name {
				t.Fatal("changed confirmation input", err, action, note)
			}
			if consoleMode(t, out) != tc.mode|vt {
				t.Errorf("output mode during interaction %#x", consoleMode(t, out))
			}
			want := []string{"Decision " + tc.name, "1 接受 / 2 拒绝 / 0 取消", "请选择：", "说明（选填） — 可留空。只供参考，不改变所选结果。", note}
			if tc.redirect {
				checkTerminalChildForms(t, streams)
				want = append(want, "1. 当前", "2. 其他", "输入选项序号（留空取消）", "输入选项序号（留空跳过）",
					"理由 — 简要说明", "不能为空，请补填", "输入 /cancel 取消并保留原待办", "retry",
					"1 采纳并修改 / 2 不采纳 / 0 取消，保留待决定 / 留空按默认：不采纳", "输入 yes 接受，其他输入取消")
			}
			screen := workflowConsoleScreen(t, out)[start:]
			if strings.Contains(screen, "\x1b") {
				t.Fatalf("visible control sequences in %q", screen)
			}
			for _, part := range want {
				if !strings.Contains(screen, part) {
					t.Errorf("missing %q in %q", part, screen)
				}
			}
		})
	}
	// These keyboard fixtures need an actual screen for the editor's sizing.
	// No keys are written to a device.
	os.Stdout, os.Stderr = output, output
	t.Run("confirmation", TestWorkflowTerminalConfirmationUsesAcceptDeclineAndOptionalNote)
	t.Run("native choice", TestNativeQuestionTerminalFieldsPreserveOriginalChoice)
	t.Run("review", TestTerminalReviewReadsChoiceAndExplicitCancellation)
	t.Run("validation", TestValidationTerminalUsesTheOfferedChoiceAndOptionalNote)
	t.Run("group", TestWorkflowDecisionTerminalFieldsRetainChoicesAndOneNote)
	t.Run("interrupt", TestNativeQuestionTerminalInterruptedReadLeavesOriginalDecisionOpen)
	t.Run("shared cancellation", TestNativeQuestionTerminalCancelKeepsSharedInput)
	t.Setenv("FORMAL_GATES_INTERACTIVE_CONFIRMATION", "1")
	t.Run("cancel read", TestWorkflowTerminalCancelledReadRejectsLateAnswer)
}

func TestWorkflowTerminalNativeFormDisplaysOnce(t *testing.T) {
	input, output := workflowTestConsole(t)
	if input == nil {
		return
	}
	root := t.TempDir()
	run := app.Run{RunID: "original"}
	job := filepath.Join(root, app.EngineNamespace, run.RunID, "jobs", "question")
	writeLiveNativePendingCLI(t, "codex", filepath.Join(job, "interaction-pending.json"), `[{"connection":1,"request_id":"terminal-input","method":"item/tool/requestUserInput","status":"pending","questions":[{"id":"item","question":"Which dock?","options":[{"label":"North","description":"By the gate"},{"label":"South","description":"By the bridge"}]}]}]`)
	ctx, stop := context.WithCancel(t.Context())
	terminal := newWorkflowTerminal(ctx, stop, input)
	defer terminal.Close()
	terminal.pending = []uv.Event{uv.PasteEvent{Content: "2\n"}}
	streams := IO{Context: ctx, Stdin: input, Stderr: output, terminal: terminal, nativeCall: &host.Call{Provider: host.Claude, Session: "parent"}}
	if changed, err := relayWorkflowNativeInteractions(streams, root, run); err != nil || !changed {
		t.Fatal("direct keyboard answer did not reach the original request", changed, err)
	}
	screen := workflowConsoleScreen(t, windows.Handle(output.Fd()))
	for _, part := range []string{"Which dock?", "1. North — By the gate", "2. South — By the bridge"} {
		if strings.Count(screen, part) != 1 {
			t.Errorf("expected %q once in %q", part, screen)
		}
	}
}

func TestTerminalDriveDeclinesReviewInvalidation(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	input, output := workflowTestConsole(t)
	if input == nil {
		return
	}
	nativeReviewHome(t)
	root, _, run, _ := terminalReviewSourceFixture(t, true, true, startNativeReviewRun)
	drive := func(reply map[string]string, keys string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		keyboard, stop := context.WithCancel(ctx)
		terminal := newWorkflowTerminal(keyboard, stop, input)
		defer terminal.Close()
		terminal.pending = []uv.Event{uv.PasteEvent{Content: keys}}
		args := []string{"workflow", "drive", "--root", root, "--reply", string(mustJSON(t, reply))}
		var out bytes.Buffer
		streams := IO{Application: testDependencies(), Services: testExecutionServices(), Context: ctx,
			Stdin: input, Stderr: output, Stdout: &out, terminal: terminal}
		if code := Run("formal-gates", args, streams); code != 0 {
			t.Fatal("terminal drive failed", code, workflowConsoleScreen(t, windows.Handle(output.Fd())))
		}
		return out.String()
	}
	item := run.WorkItems()[0].Item
	closed := drive(map[string]string{"item": item, "invalidReason": "原报告遗漏证据，请重审。"}, "0\n")
	reopen := reopenDecisionReply(t, closed, "")
	saved, err := readPendingWorkflowUserReplies(root, run.RunID, false)
	if err != nil || len(saved) != 1 || saved[0].Action != "cancel" || len(replyWork(closed)) != 1 {
		t.Fatal("keyboard cancellation did not preserve only its original window", closed, saved, err)
	}
	view := drive(reopen, "2\n保留原报告\n")
	saved, err = readPendingWorkflowUserReplies(root, run.RunID, false)
	if err != nil {
		t.Fatal(err)
	}
	reply := saved[len(saved)-1]
	if reply.Action != "decline" || reply.Reason != "保留原报告" || reply.RequestID != saved[0].RequestID {
		t.Fatal("reopening did not return the final keyboard answer to the same question", reply)
	}
	work := replyWork(view)
	if len(work) != 2 || showTask(t, view).text != reply.Reason || work[0].kind != "VERIFY" || work[0].item != item || !strings.Contains(work[0].message, "用户不同意作废") {
		t.Fatal("keyboard decline lost the original review", view)
	}
}

func TestWorkflowTerminalDriveSerializesChildDecisions(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	input, output := workflowTestConsole(t)
	if input == nil {
		return
	}
	f, master, children := pendingWorkflowChildRoutes(t)
	root := f.Root()
	streams := IO{Application: testDependencies(), Services: testExecutionServices(), Stdin: input, Stderr: output}
	in, out := windows.Handle(input.Fd()), windows.Handle(output.Fd())
	if err := windows.SetConsoleMode(out, windows.ENABLE_PROCESSED_OUTPUT|windows.ENABLE_WRAP_AT_EOL_OUTPUT); err != nil {
		t.Fatal(err)
	}
	initialIn, initialOut := consoleMode(t, in), consoleMode(t, out)
	checkRestored := func() {
		t.Helper()
		if consoleMode(t, in) != initialIn || consoleMode(t, out) != initialOut {
			t.Fatal("drive did not restore the original console", consoleMode(t, in), consoleMode(t, out))
		}
	}
	start := func() (context.CancelFunc, <-chan workflowOutcome) {
		turn := streams
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		turn.Context = ctx
		done := make(chan workflowOutcome, 1)
		go func() {
			current, err := consumeWorkflow(turn, f, root, master.RunID)
			done <- workflowOutcome{current, err}
		}()
		return cancel, done
	}
	wait := func(done <-chan workflowOutcome, text string, count int) string {
		t.Helper()
		for {
			screen := workflowConsoleScreen(t, out)
			if strings.Count(screen, text) >= count {
				return screen
			}
			select {
			case current := <-done:
				t.Fatal("drive returned before a child question", current.err, current.result.Boundary, current.result.Blocked, screen)
			case <-time.After(20 * time.Millisecond):
			}
		}
	}
	// The console reader flushes the input queue when opened. A drive with
	// no terminal question must leave typeahead for its original owner.
	writeConsoleDigits(t, input, '7')
	for _, observe := range []bool{true, false} {
		streams.consumerObserveOnly = observe
		cancel, done := start()
		value := <-done
		cancel()
		if value.err != nil || workflowConsoleScreen(t, out) != "" {
			t.Fatal("idle drive tried to prompt", observe, value.err)
		}
		checkRestored()
		var queued uint32
		count := windows.NewLazySystemDLL("kernel32.dll").NewProc("GetNumberOfConsoleInputEvents")
		if ok, _, err := count.Call(input.Fd(), uintptr(unsafe.Pointer(&queued))); ok == 0 || queued < 2 {
			t.Fatal("idle drive consumed keyboard input", observe, queued, err)
		}
	}
	answers := map[string]string{}
	for id := range children {
		number := fmt.Sprint(len(answers) + 1)
		job := filepath.Join(root, app.EngineNamespace, id, "jobs", "question")
		answers[number] = filepath.Join(job, "interaction-answer.json")
		writeLiveNativePendingCLI(t, "devin", filepath.Join(job, "interaction-pending.json"), fmt.Sprintf(`[{
			"connection":1,"request_id":"child-%[1]s","method":"elicitation/create","status":"pending",
			"sessionId":"session-%[1]s","toolCallId":"ask-%[1]s","summary":"child question %[1]s","message":"child question %[1]s",
			"options":[{"value":"accept","decision":"accept"},{"value":"decline","decision":"decline"},{"value":"cancel","decision":"cancel"}],
			"requestedSchema":{"type":"object","properties":{"answer":{"title":"answer child %[1]s","type":"string"}},"required":["answer"]}}]`, number))
	}
	cancel, done := start()
	defer cancel()
	screen := wait(done, "answer child ", 1)
	_, current, _ := strings.Cut(screen, "answer child ")
	if strings.Count(screen, "child question ") != 1 || len(current) == 0 || (current[0] != '1' && current[0] != '2') {
		t.Fatalf("native questions overlapped: %s", strings.Join(strings.Fields(screen), " "))
	}
	first := uint16(current[0])
	writeConsoleDigits(t, input, first, '1'+'2'-first)
	if value := <-done; value.err != nil {
		t.Fatal(value.err)
	}
	if screen := workflowConsoleScreen(t, out); strings.Count(screen, "child question ") != 2 || strings.Count(screen, "answer child ") != 2 {
		t.Fatal("expected both original prompts", screen)
	}
	checkRestored()
	for number, path := range answers {
		var answer struct {
			Connection           int
			Cancel               bool
			WrittenAt            string `json:"written_at"`
			Request              string `json:"request_id"`
			Answers              map[string]string
			Option, Confirmation string
		}
		if err := readJSONFileInto(path, &answer); err != nil || answer.Connection != 1 || answer.Request != "child-"+number ||
			answer.Cancel || answer.Answers["answer"] != number || answer.Option != "accept" || answer.Confirmation != harness.TerminalConfirmationSource {
			t.Fatal("incorrect original native answer", number, answer, err)
		}
	}
	for id := range children {
		child, err := streams.Application.Open(root, id)
		if err != nil {
			t.Fatal(err)
		}
		request, err := child.PrepareControl(app.ControlInput{Request: workflow.ControlAbort})
		if err != nil {
			t.Fatal(err)
		}
		request.Event.Request.Adoption = nil
		_, run, err := child.SubmitConversationControl(host.Call{}, request)
		if err != nil || len(run.PendingAsks) != 2 {
			t.Fatal("expected a choice and abort decision in each child", err, run.PendingAsks)
		}
		children[id] = run
	}
	for attempt := 1; attempt <= 2; attempt++ {
		cancel, done := start()
		wait(done, "输入选项序号", attempt)
		time.Sleep(300 * time.Millisecond)
		screen := workflowConsoleScreen(t, out)
		cancel()
		if value := <-done; !errors.Is(value.err, context.Canceled) {
			t.Fatal("cancelled drive did not finish", value.err)
		}
		checkRestored()
		if strings.Count(screen, "输入选项序号") != attempt || strings.Count(screen, "处理待决定事项") != attempt || strings.Count(screen, "分片已确认的计划有以下变化。") != attempt {
			t.Fatalf("another child wrote its question before an answer: %s", strings.Join(strings.Fields(screen), " "))
		}
		for id, original := range children {
			child, err := streams.Application.Open(root, id)
			if err != nil {
				t.Fatal(err)
			}
			after, err := child.Show()
			if err != nil || !reflect.DeepEqual(after.PendingAsks, original.PendingAsks) {
				t.Fatal("cancelling a drive changed the original child decisions", id, err)
			}
		}
	}
}

func checkTerminalChildForms(t *testing.T, streams IO) {
	t.Helper()
	streams.terminal.pending = []uv.Event{uv.PasteEvent{Content: "2\n\nretry\n\n1\nyes\n0\n"}}
	held, finish, err := workflowTerminalInteraction(streams)
	if err != nil {
		t.Fatal(err)
	}
	confirmed := make(chan error, 1)
	go func() { confirmed <- confirmTerminalChoice(streams, "Next child") }()
	form := mcp.Form{Message: "First child", RequestedSchema: map[string]any{
		"properties": map[string]any{
			"choice": map[string]any{"type": "string", "title": "范围", "enum": []string{"here", "other"}, "enumNames": []string{"当前", "其他"}},
			"reason": map[string]any{"type": "string", "title": "理由", "description": "简要说明"},
			"extra":  map[string]any{"type": "string", "title": "补充", "enum": []string{"optional"}},
		},
		"required": []string{"choice", "reason"},
	}}
	if err := readTerminalWorkflowForm(held, &form, []string{"choice", "reason", "extra"}); err != nil || string(form.Content) != `{"choice":"other","reason":"retry"}` {
		finish(err)
		t.Fatal("choice or retry crossed forms", err, string(form.Content))
	}
	choice, err := readTerminalReviewDisposition(held, held.terminal, false)
	finish(err)
	if err != nil || choice != "CONFIRM" {
		t.Fatal("lost review choice", err, choice)
	}
	if err := <-confirmed; err != nil {
		t.Fatal("lost the next child's confirmation", err)
	}
	cancel := mcp.ConfirmationForm("Cancel")
	if err := readTerminalWorkflowForm(streams, &cancel, []string{"reason"}); !errors.Is(err, errUserControlCancelled) || cancel.Action != "cancel" {
		t.Fatal("lost cancellation", err, cancel.Action)
	}
}
