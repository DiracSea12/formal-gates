package harness

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/jsondoc"
	"formal-gates/internal/mcp"
)

type devinQuestionFixture struct {
	*answerReceiptFixture
	endpoint  string
	services  ExecutionServices
	active    atomic.Int64
	withdrawn atomic.Bool
	stop      sync.Once
}

func newDevinQuestionFixture(t *testing.T, handler string, readOnly bool) *devinQuestionFixture {
	t.Helper()
	return newDevinQuestionFixtureWithHooks(t, handler, readOnly, nativeHooks{})
}

// newDevinQuestionFixtureWithHooks configures the invocation client before its
// original hook channel starts serving.
func newDevinQuestionFixtureWithHooks(t *testing.T, handler string, readOnly bool, hooks nativeHooks) *devinQuestionFixture {
	t.Helper()
	f := &devinQuestionFixture{answerReceiptFixture: newAnswerReceiptFixture(t, "devin")}
	f.client.hooks = hooks
	directory, _, _ := devinPermissionFixture(t, handler, readOnly)
	for _, name := range []string{"native-request.json", "identity.json"} {
		if err := os.WriteFile(filepath.Join(f.job, name), readTestFileBytes(t, filepath.Join(directory, name)), 0600); err != nil {
			t.Fatal(err)
		}
	}
	f.services.AdmitWorkspace = func(job string, request map[string]any) (worker.WorkspaceAccess, error) {
		if job != f.job || request["provider"] != "devin" || jsondoc.Get(request["options"], "permission_mode") != "bypass" {
			return worker.WorkspaceAccess{}, fmt.Errorf("original invocation or bypass selection changed")
		}
		if f.withdrawn.Load() {
			return worker.WorkspaceAccess{}, fmt.Errorf("original action withdrawn")
		}
		f.active.Add(1)
		return worker.WorkspaceAccess{Release: func() { f.active.Add(-1) }}, nil
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f.endpoint = listener.Addr().String()
	f.client.answerStop = make(chan struct{})
	serveNativeInteractions(listener, f.client, &devinQuestionInteraction, func(input map[string]any) error {
		_, err := devinHookRequest(f.job, input)
		return err
	})
	t.Cleanup(func() {
		listener.Close()
		f.stop.Do(func() { close(f.client.answerStop) })
		f.client.invalidatePendings("")
	})
	return f
}

func devinOriginalQuestion(toolID, question string) map[string]any {
	input := devinPermissionInput("ask_user_question", map[string]any{"questions": []any{
		map[string]any{"question": question, "header": "Original header", "options": []any{
			map[string]any{"label": "North, dock", "description": "Original first detail"},
			map[string]any{"label": "Blue box", "description": "Original second detail"},
		}},
		map[string]any{"question": "Optional note?", "header": "Original note", "options": []any{
			map[string]any{"label": "No note"}, map[string]any{"label": "Attach note"},
		}},
	}})
	input["tool_use_id"] = toolID
	input["_meta"] = map[string]any{"original": "trace"}
	return input
}

type devinHookResult struct {
	code int
	out  string
	err  string
}

func (f *devinQuestionFixture) start(input map[string]any, writer io.Writer) <-chan devinHookResult {
	f.t.Helper()
	body, err := json.Marshal(input)
	if err != nil {
		f.t.Fatal(err)
	}
	done := make(chan devinHookResult, 1)
	go func() {
		var out, errout bytes.Buffer
		if writer == nil {
			writer = &out
		}
		code := RunCommand([]string{"devin-tool-permission", f.job, f.endpoint}, bytes.NewReader(body), writer, &errout, f.services)
		done <- devinHookResult{code, out.String(), errout.String()}
	}()
	return done
}

func awaitDevinHook(t *testing.T, done <-chan devinHookResult) devinHookResult {
	t.Helper()
	select {
	case result := <-done:
		return result
	case <-time.After(10 * time.Second):
		t.Fatal("original hook did not settle")
		return devinHookResult{}
	}
}

// pending returns the record once its writer has released the job. One relay
// pass skips a job that is still being written.
func (f *devinQuestionFixture) pending(toolID, status string) map[string]any {
	f.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		unlock, err := lockNativeAnswer(f.job)
		if err != nil {
			f.t.Fatal(err)
		}
		records, err := readNativePendings(f.job)
		unlock()
		if err != nil {
			f.t.Fatal(err)
		}
		for _, raw := range records {
			record := jsondoc.Object(raw)
			if record["tool_use_id"] == toolID && record["status"] == status {
				return record
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	f.t.Fatalf("original tool %s did not reach %s", toolID, status)
	return nil
}

func TestDevinHookQuestionUsesOriginalRelayAndReceipt(t *testing.T) {
	for _, role := range []struct {
		handler  string
		readOnly bool
	}{
		{definition.HandlerDevelopmentBatch, false},
		{definition.HandlerDevelopmentBatch, true},
		{definition.HandlerReadinessPlan, true},
		{definition.HandlerGate, true},
	} {
		t.Run(fmt.Sprintf("%s/%t", role.handler, role.readOnly), func(t *testing.T) {
			f := newDevinQuestionFixture(t, role.handler, role.readOnly)
			input := devinOriginalQuestion("original-tool", "Original demo?\n  detail")
			done := f.start(input, nil)
			record := f.pending("original-tool", "pending")
			for key, value := range input {
				if !jsondoc.ValuesEqual(record[key], value) {
					t.Fatal("held question changed original envelope", key, record[key], value)
				}
			}
			candidate, err := prepareNativeAnswerTest(t, nativeHeldQuestion{f.job, record}, nativeSelection{Responses: []nativeQuestionResponse{
				{Choices: []int{1}, Text: "North, dock"}, {Choices: []int{1}},
			}})
			if err != nil {
				t.Fatal(err)
			}
			forms := 0
			changed, err := RelayNativeInteractions(f.run, "original-host", nil, func(value any) error {
				if f.active.Load() != 0 {
					t.Fatal("question wait retained an execution write window")
				}
				forms++
				form := value.(*mcp.Form)
				properties := jsondoc.Object(form.RequestedSchema["properties"])
				options := mcp.FormOptions(jsondoc.Object(properties["choice_1"]))
				if form.Message != "第1题：Original header\n\nOriginal demo?\n  detail\n\n第2题：Original note\n\nOptional note?" ||
					jsondoc.Get(properties["choice_1"], "title") != "第1题：Original header" || jsondoc.Get(properties["choice_2"], "title") != "第2题：Original note" ||
					len(options) != 2 || jsondoc.Get(options[0], "description") != "Original first detail" || jsondoc.Get(options[1], "description") != "Original second detail" {
					t.Fatal("original questions or option details changed", form)
				}
				return answerForm(t, form, json.RawMessage(`{"action":"accept","content":{"choice_1":"1","choice_1-text_1":"North, dock","choice_2":"1","choice_2-text_2":""}}`))
			}, nil)
			if err != nil || !changed || forms != 1 {
				t.Fatal("original questions were not answered once", changed, forms, err)
			}
			requireAnswerReceipt(t, candidate, "queued")
			if !f.client.deliverOneAnswer() || f.client.deliverOneAnswer() {
				t.Fatal("original answer was not consumed exactly once")
			}
			result := awaitDevinHook(t, done)
			want := `{"hookSpecificOutput":{"hookEventName":"PreToolUse","updatedInput":{"answers":{"Original demo?\n  detail":{"selected":["North, dock"],"custom_text":"North, dock"},"Optional note?":{"selected":["No note"]}}}}}`
			if result.code != 0 || result.err != "" || !jsondoc.ValuesEqual(decodeTestJSON(t, result.out), decodeTestJSON(t, want)) || f.active.Load() != 0 || f.sent.Len() != 0 {
				t.Fatal("original hook reply changed or became an ACP frame", result, f.active.Load(), f.sent.String())
			}
			requireAnswerReceipt(t, candidate, "delivered")
			recovered := NativeAnswerCandidate{
				Directory: f.job,
				Pending:   f.pending("original-tool", "delivered"),
				Selection: candidate.Selection,
			}
			requireAnswerReceipt(t, recovered, "delivered")
			if submitNativeAnswer(candidate, "repeat") == nil {
				t.Fatal("delivered original question accepted another decision")
			}
			repeated := awaitDevinHook(t, f.start(input, nil))
			if repeated.code != 2 || !strings.Contains(repeated.err, "already held or answered") {
				t.Fatal("replayed hook acquired another original answer", repeated)
			}
		})
	}
}

func TestDevinHookDeclineAndCancelPreserveOriginalAction(t *testing.T) {
	for _, action := range []string{"decline", "cancel"} {
		t.Run(action, func(t *testing.T) {
			f := newDevinQuestionFixture(t, definition.HandlerGate, true)
			done := f.start(devinOriginalQuestion("original-tool", "Original?"), nil)
			record := f.pending("original-tool", "pending")
			selection, err := nativeFormActionSelection(record, nativeTestProjection(t, f.job, record), action)
			if err != nil {
				t.Fatal(err)
			}
			candidate, err := prepareNativeAnswerTest(t, nativeHeldQuestion{f.job, record}, selection)
			if err != nil {
				t.Fatal(err)
			}
			if action == "cancel" {
				if err := submitNativeAnswer(candidate, "original-host"); err != nil {
					t.Fatal(err)
				}
			} else {
				changed, err := RelayNativeInteractions(f.run, "original-host", nil, func(value any) error {
					return answerForm(t, value.(*mcp.Form), json.RawMessage(`{"action":"decline"}`))
				}, nil)
				if err != nil || !changed {
					t.Fatal(changed, err)
				}
			}
			if !f.client.deliverOneAnswer() {
				t.Fatal("original execution did not consume its terminal response")
			}
			result := awaitDevinHook(t, done)
			if result.code != 2 || jsondoc.Get(decodeTestJSON(t, result.out), "decision") != "block" || !strings.Contains(result.err, "Question "+action) {
				t.Fatal("original action did not block original tool", result)
			}
			requireAnswerReceipt(t, candidate, "delivered")
			other := candidate
			other.Selection = nativeSelection{Decline: action == "cancel", Cancel: action == "decline"}
			rejectAnswerReceipt(t, other, "different original action")
		})
	}
}

func TestDevinHookCompletionWaitsForOriginalActionReceipt(t *testing.T) {
	for _, action := range []string{"decline", "cancel"} {
		t.Run(action, func(t *testing.T) {
			f := newDevinQuestionFixture(t, definition.HandlerGate, true)
			if err := writeAtomicJSON(filepath.Join(f.job, "native-source.json"), map[string]any{"sessionId": "original-session"}); err != nil {
				t.Fatal(err)
			}
			var stdout bytes.Buffer
			locked := make(chan func(), 1)
			writer := immediateReplyWriter{write: func(body []byte) (int, error) {
				unlock, err := lockNativeAnswer(f.job)
				if err != nil {
					return 0, err
				}
				n, err := stdout.Write(body)
				locked <- unlock
				return n, err
			}}
			hook := f.start(devinOriginalQuestion("original-tool", "Original?"), writer)
			record := f.pending("original-tool", "pending")
			selection, err := nativeFormActionSelection(record, nativeTestProjection(t, f.job, record), action)
			if err != nil {
				t.Fatal(err)
			}
			candidate, err := prepareNativeAnswerTest(t, nativeHeldQuestion{f.job, record}, selection)
			if err != nil || submitNativeAnswer(candidate, "original-host") != nil {
				t.Fatal("original action could not be submitted", err)
			}
			written := make(chan struct{})
			f.client.stateMu.Lock()
			hold := f.client.holdings[0]
			send := hold.send
			hold.send = func(payload map[string]any) (func(error), error) {
				finish, err := send(payload)
				close(written)
				return finish, err
			}
			f.client.stateMu.Unlock()
			delivered := make(chan bool, 1)
			go func() { delivered <- f.client.deliverOneAnswer() }()
			unlock := <-locked
			var release sync.Once
			defer release.Do(unlock)
			select {
			case <-written:
			case <-time.After(5 * time.Second):
				t.Fatal("original stdout write was not acknowledged")
			}
			select {
			case result := <-hook:
				t.Fatal("hook completed before its original receipt was published", result)
			case <-time.After(200 * time.Millisecond):
			}
			if receipt, exact, err := RecordedNativeAnswer(candidate); err != nil || exact || receipt.Status != "awaiting-delivery" {
				t.Fatal("uncommitted stdout gained a delivered receipt", receipt, exact, err)
			}
			release.Do(unlock)
			if !<-delivered {
				t.Fatal("original action was not consumed")
			}
			result := awaitDevinHook(t, hook)
			if result.code != 2 || jsondoc.Get(decodeTestJSON(t, stdout.String()), "decision") != "block" {
				t.Fatal("original declined or cancelled hook did not retain exit 2 and block", result, stdout.String())
			}
			requireAnswerReceipt(t, candidate, "delivered")
			appendDevinInputCall(t, f.job, "original-tool", "ask_user_question", "failed")
			if err := verifyNativeInput(f.job); err != nil {
				t.Fatal("the hook's real failed result lost its delivered user action", err)
			}
		})
	}
}

func TestDevinHookDisconnectDoesNotTakeParallelAnswer(t *testing.T) {
	f := newDevinQuestionFixture(t, definition.HandlerDevelopmentBatch, false)
	connection, err := net.Dial("tcp", f.endpoint)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.NewEncoder(connection).Encode(devinOriginalQuestion("disconnected-tool", "Disconnected?")); err != nil {
		t.Fatal(err)
	}
	f.pending("disconnected-tool", "pending")
	done := f.start(devinOriginalQuestion("live-tool", "Live?"), nil)
	record := f.pending("live-tool", "pending")
	connection.Close()
	f.pending("disconnected-tool", "invalidated")
	candidate, err := prepareNativeAnswerTest(t, nativeHeldQuestion{f.job, record}, nativeSelection{Responses: []nativeQuestionResponse{{Choices: []int{2}}, {Choices: []int{1}}}})
	if err != nil || submitNativeAnswer(candidate, "original-host") != nil || !f.client.deliverOneAnswer() {
		t.Fatal("parallel original answer was blocked", err)
	}
	result := awaitDevinHook(t, done)
	if result.code != 0 || !strings.Contains(result.out, `"Live?":{"selected":["Blue box"]}`) || strings.Contains(result.out, "Disconnected?") {
		t.Fatal("parallel answer crossed original tool identity", result)
	}
	requireAnswerReceipt(t, candidate, "delivered")
}

func TestDevinHookResponseRequiresCurrentAdmissionAndWrittenStdout(t *testing.T) {
	for _, failure := range []string{"withdrawn", "stdout"} {
		t.Run(failure, func(t *testing.T) {
			f := newDevinQuestionFixture(t, definition.HandlerDevelopmentBatch, false)
			var writer io.Writer
			if failure == "stdout" {
				writer = immediateReplyWriter{write: func([]byte) (int, error) { return 0, io.ErrClosedPipe }}
			}
			done := f.start(devinOriginalQuestion("original-tool", "Original?"), writer)
			record := f.pending("original-tool", "pending")
			candidate, err := prepareNativeAnswerTest(t, nativeHeldQuestion{f.job, record}, nativeSelection{Responses: []nativeQuestionResponse{{Choices: []int{1}}, {Choices: []int{1}}}})
			if err != nil || submitNativeAnswer(candidate, "original-host") != nil {
				t.Fatal(err)
			}
			f.withdrawn.Store(failure == "withdrawn")
			if !f.client.deliverOneAnswer() {
				t.Fatal("original answer was not attempted")
			}
			result := awaitDevinHook(t, done)
			if result.code != 2 || f.active.Load() != 0 {
				t.Fatal("failed original delivery became success", result)
			}
			rejectAnswerReceipt(t, candidate, "original stdout or admission failed")
			failures, err := readJSONFile(filepath.Join(f.job, "interaction-status.json"))
			if err != nil || jsondoc.Get(jsondoc.List(failures)[0], "status") != "answer-send-failed" {
				t.Fatal("original delivery failure was not retained", failures, err)
			}
		})
	}
}

func TestDevinQuestionWithoutOriginalChannelCannotSucceed(t *testing.T) {
	directory, _, _ := devinPermissionFixture(t, definition.HandlerGate, true)
	body, _ := json.Marshal(devinOriginalQuestion("original-tool", "Original?"))
	var out, errout bytes.Buffer
	if code := devinToolPermission([]string{directory, ""}, bytes.NewReader(body), &out, &errout, ExecutionServices{AdmitWorkspace: nativeToolAdmission}); code != 2 || jsondoc.Get(decodeTestJSON(t, out.String()), "decision") != "block" || !strings.Contains(errout.String(), "original invocation endpoint") {
		t.Fatal("missing original question channel returned empty success", code, out.String(), errout.String())
	}
	if _, err := os.Stat(nativePendingPath(directory)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("unconnected hook created a second pending owner", err)
	}
}

func TestDevinHookAnswerAndSemanticAdmissionReleaseExecutionWindow(t *testing.T) {
	f := newDevinQuestionFixtureWithHooks(t, definition.HandlerDevelopmentBatch, false, nativeHooks{defaultTimeout: time.Second})
	if err := writeAtomicJSON(filepath.Join(f.job, "native-source.json"), map[string]any{"sessionId": "original-session"}); err != nil {
		t.Fatal(err)
	}
	appendDevinInputCall(t, f.job, "original-question", "ask_user_question", "failed")
	var window sync.Mutex
	var admissions atomic.Int32
	semanticEntered, continueSemantic, hookRechecks := make(chan struct{}), make(chan struct{}), make(chan struct{})
	f.services.AdmitWorkspace = func(string, map[string]any) (worker.WorkspaceAccess, error) {
		admission := admissions.Add(1)
		if admission == 3 {
			close(hookRechecks)
		}
		window.Lock()
		if admission == 2 {
			close(semanticEntered)
			<-continueSemantic
		}
		return worker.WorkspaceAccess{Release: window.Unlock}, nil
	}
	hook := f.start(devinOriginalQuestion("original-question", "Original?"), nil)
	record := f.pending("original-question", "pending")
	candidate, err := prepareNativeAnswerTest(t, nativeHeldQuestion{f.job, record}, nativeSelection{Responses: []nativeQuestionResponse{{Choices: []int{1}}, {Choices: []int{1}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := submitNativeAnswer(candidate, "original-host"); err != nil {
		t.Fatal(err)
	}
	tools, err := newNativeWorkspaceTools(f.job, f.services)
	if err != nil {
		t.Fatal(err)
	}
	semantic := make(chan error, 1)
	go func() {
		_, err := tools.invoke(nativeSemanticTool, json.RawMessage(nativeInputProgress))
		semantic <- err
	}()
	select {
	case <-semanticEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("semantic admission did not acquire the original execution window")
	}
	delivered := make(chan bool, 1)
	go func() { delivered <- f.client.deliverOneAnswer() }()
	select {
	case <-hookRechecks:
	case <-time.After(5 * time.Second):
		t.Fatal("original hook did not recheck execution qualification")
	}
	close(continueSemantic)
	select {
	case err := <-semantic:
		var blocked *blockedError
		if !errors.As(err, &blocked) || !blocked.host {
			t.Fatal("undelivered failed input admitted semantic progress", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("semantic admission retained the original execution window")
	}
	select {
	case attempted := <-delivered:
		if !attempted {
			t.Fatal("original answer was not consumed")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("original answer did not finish delivery")
	}
	result := awaitDevinHook(t, hook)
	if result.code != 0 || result.err != "" || !strings.Contains(result.out, `"Original?":{"selected":["North, dock"]}`) {
		t.Fatal("qualified original hook did not write the actual answer", result)
	}
	requireAnswerReceipt(t, candidate, "delivered")
	if facts, err := nativeToolFacts(f.job, readNativeRequest); err != nil || len(facts) != 0 {
		t.Fatal("failed input published semantic progress", facts, err)
	}
	if err := verifyNativeInput(f.job); err == nil {
		t.Fatal("a delivered answer alone settled a still-failed original tool")
	}
	appendDevinInputCall(t, f.job, "original-question", "ask_user_question", "completed")
	if err := verifyNativeInput(f.job); err != nil {
		t.Fatal("the original completed tool lost its actual answer receipt", err)
	}
}

func TestDevinParallelHookQuestionsKeepOriginalAnswers(t *testing.T) {
	f := newDevinQuestionFixture(t, definition.HandlerDevelopmentBatch, false)
	first := f.start(devinOriginalQuestion("first-tool", "First?"), nil)
	f.pending("first-tool", "pending")
	second := f.start(devinOriginalQuestion("second-tool", "Second?"), nil)
	f.pending("second-tool", "pending")
	for _, original := range []struct {
		id, text string
		choice   int
		done     <-chan devinHookResult
	}{
		{"second-tool", "Second?", 2, second},
		{"first-tool", "First?", 1, first},
	} {
		record := f.pending(original.id, "pending")
		candidate, err := prepareNativeAnswerTest(t, nativeHeldQuestion{f.job, record}, nativeSelection{Responses: []nativeQuestionResponse{{Choices: []int{original.choice}}, {Choices: []int{1}}}})
		if err != nil {
			t.Fatal(err)
		}
		if err := submitNativeAnswer(candidate, "original-host"); err != nil || !f.client.deliverOneAnswer() {
			t.Fatal("original parallel answer was not delivered", err)
		}
		result := awaitDevinHook(t, original.done)
		answers := jsondoc.Get(jsondoc.Get(jsondoc.Get(decodeTestJSON(t, result.out), "hookSpecificOutput"), "updatedInput"), "answers")
		want := []any{"North, dock", "Blue box"}[original.choice-1]
		if result.code != 0 || !jsondoc.ValuesEqual(jsondoc.Get(jsondoc.Get(answers, original.text), "selected"), []any{want}) || len(jsondoc.Object(answers)) != 2 {
			t.Fatal("parallel tool consumed a different original answer", result)
		}
		requireAnswerReceipt(t, candidate, "delivered")
	}
}

func TestDevinMultiSelectKeepsOptionsAndCustomTextSeparate(t *testing.T) {
	f := newDevinQuestionFixture(t, definition.HandlerGate, true)
	input := devinOriginalQuestion("original-tool", "Choose several?")
	questions := jsondoc.List(jsondoc.Get(input["tool_input"], "questions"))
	jsondoc.Object(questions[0])["multi_select"] = true
	done := f.start(input, nil)
	record := f.pending("original-tool", "pending")
	changed, err := RelayNativeInteractions(f.run, "original-host", nil, func(value any) error {
		form := value.(*mcp.Form)
		if !strings.Contains(form.Message, "Choose several?") {
			t.Fatal("original multi-select question changed", form.Message)
		}
		const content = `{"option_1_1":true,"option_1_2":true,"option_1_2-text_1":"  note\ntext  ","choice_2":"1","choice_2-text_2":""}`
		return answerForm(t, form, json.RawMessage(`{"action":"accept","content":`+content+`}`))
	}, nil)
	if err != nil || !changed || !f.client.deliverOneAnswer() {
		t.Fatal(changed, err)
	}
	result := awaitDevinHook(t, done)
	answer := jsondoc.Get(jsondoc.Get(jsondoc.Get(jsondoc.Get(decodeTestJSON(t, result.out), "hookSpecificOutput"), "updatedInput"), "answers"), "Choose several?")
	if result.code != 0 || !jsondoc.ValuesEqual(answer, map[string]any{"selected": []any{"North, dock", "Blue box"}, "custom_text": "  note\ntext  "}) || !jsondoc.ValuesEqual(jsondoc.Get(jsondoc.Get(record, "tool_input"), "questions"), questions) {
		t.Fatal("original multi-select or custom text changed", result, record)
	}
}

func TestDevinEndedInvocationCannotHoldHookQuestion(t *testing.T) {
	f := newDevinQuestionFixture(t, definition.HandlerDevelopmentBatch, false)
	f.stop.Do(func() { close(f.client.answerStop) })
	result := awaitDevinHook(t, f.start(devinOriginalQuestion("original-tool", "Original?"), nil))
	if result.code != 2 || jsondoc.Get(decodeTestJSON(t, result.out), "decision") != "block" {
		t.Fatal("ended invocation accepted another question", result)
	}
	if records, err := readNativePendings(f.job); err != nil || len(records) != 0 {
		t.Fatal("ended invocation created a pending request", records, err)
	}
}

func TestDevinHookReconnectCannotReplaceOriginalConnection(t *testing.T) {
	f := newDevinQuestionFixture(t, definition.HandlerDevelopmentBatch, false)
	input := devinOriginalQuestion("original-tool", "Original?")
	original := f.start(input, nil)
	record := f.pending("original-tool", "pending")
	reconnected := awaitDevinHook(t, f.start(input, nil))
	if reconnected.code != 2 || !strings.Contains(reconnected.err, "already held or answered") {
		t.Fatal("reconnected hook replaced the original question owner", reconnected)
	}
	candidate, err := prepareNativeAnswerTest(t, nativeHeldQuestion{f.job, record}, nativeSelection{Responses: []nativeQuestionResponse{{Choices: []int{2}}, {Choices: []int{1}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := submitNativeAnswer(candidate, "original-host"); err != nil || !f.client.deliverOneAnswer() {
		t.Fatal("original connection lost its answer", err)
	}
	result := awaitDevinHook(t, original)
	if result.code != 0 || !strings.Contains(result.out, `"Original?":{"selected":["Blue box"]}`) {
		t.Fatal("answer did not return to the original live hook", result)
	}
	requireAnswerReceipt(t, candidate, "delivered")
}

func TestNativeHookDeliveryRequiresStdoutConfirmation(t *testing.T) {
	f := newDevinQuestionFixture(t, definition.HandlerDevelopmentBatch, false)
	connection, err := net.Dial("tcp", f.endpoint)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	if err := json.NewEncoder(connection).Encode(devinOriginalQuestion("original-tool", "Original?")); err != nil {
		t.Fatal(err)
	}
	record := f.pending("original-tool", "pending")
	candidate, err := prepareNativeAnswerTest(t, nativeHeldQuestion{f.job, record}, nativeSelection{Responses: []nativeQuestionResponse{{Choices: []int{1}}, {Choices: []int{1}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := submitNativeAnswer(candidate, "original-host"); err != nil {
		t.Fatal(err)
	}
	finished := make(chan bool, 1)
	go func() { finished <- f.client.deliverOneAnswer() }()
	var response nativeInteractionDelivery
	if err := json.NewDecoder(connection).Decode(&response); err != nil || response.Payload == nil {
		t.Fatal("original hook never received its response", response, err)
	}
	receipt, exact, err := RecordedNativeAnswer(candidate)
	if err != nil || exact || receipt.Status != "awaiting-delivery" {
		t.Fatal("received response without stdout confirmation became delivered", receipt, exact, err)
	}
	connection.Close()
	select {
	case attempted := <-finished:
		if !attempted {
			t.Fatal("original response was not attempted")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("lost stdout confirmation stranded the answer owner")
	}
	rejectAnswerReceipt(t, candidate, "hook disconnected without stdout confirmation")
}

func TestNativeHookDeliveryRetainsWrittenReceiptAfterDisconnect(t *testing.T) {
	f := newDevinQuestionFixture(t, definition.HandlerGate, true)
	connection, err := net.Dial("tcp", f.endpoint)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	if err := json.NewEncoder(connection).Encode(devinOriginalQuestion("original-tool", "Original?")); err != nil {
		t.Fatal(err)
	}
	record := f.pending("original-tool", "pending")
	candidate, err := prepareNativeAnswerTest(t, nativeHeldQuestion{f.job, record}, nativeSelection{Responses: []nativeQuestionResponse{{Choices: []int{1}}, {Choices: []int{1}}}})
	if err != nil || submitNativeAnswer(candidate, "original-host") != nil {
		t.Fatal("original answer could not be submitted", err)
	}
	finished := make(chan bool, 1)
	go func() { finished <- f.client.deliverOneAnswer() }()
	var response nativeInteractionDelivery
	if err := json.NewDecoder(connection).Decode(&response); err != nil || response.Payload == nil {
		t.Fatal("original hook did not receive its response", response, err)
	}
	var stdout bytes.Buffer
	if err := json.NewEncoder(&stdout).Encode(response.Payload); err != nil {
		t.Fatal(err)
	}
	if err := json.NewEncoder(connection).Encode(nativeInteractionDelivery{Written: true}); err != nil {
		t.Fatal(err)
	}
	connection.Close()
	if !<-finished || !strings.Contains(stdout.String(), `"Original?":{"selected":["North, dock"]}`) {
		t.Fatal("original stdout answer was not delivered", stdout.String())
	}
	requireAnswerReceipt(t, candidate, "delivered")
}

func TestNativeHookAndACPPermissionShareOneAnswerOwner(t *testing.T) {
	f := newDevinQuestionFixture(t, definition.HandlerDevelopmentBatch, false)
	params := map[string]any{"sessionId": "original-session", "toolCall": map[string]any{"toolCallId": "original-command"}, "options": []any{
		map[string]any{"optionId": "allow-once", "kind": "allow_once", "name": "Allow once"},
	}}
	if err := f.client.holdInteraction(&acpPermissionInteraction, map[string]any{"id": "original-acp-frame", "method": "session/request_permission"}, params); err != nil {
		t.Fatal(err)
	}
	done := f.start(devinOriginalQuestion("original-question", "Original?"), nil)
	question := f.pending("original-question", "pending")
	records, err := readNativePendings(f.job)
	if err != nil || len(records) != 2 {
		t.Fatal("ACP and hook did not share original pending evidence", records, err)
	}
	permission, err := prepareNativeAnswerTest(t, nativeHeldQuestion{f.job, jsondoc.Object(records[0])}, nativeSelection{Choice: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := submitNativeAnswer(permission, "original-host"); err != nil || !f.client.deliverOneAnswer() {
		t.Fatal("original ACP permission was not delivered", err)
	}
	if jsondoc.Get(decodeTestJSON(t, f.sent.String()), "id") != "original-acp-frame" {
		t.Fatal("permission reached a different native connection", f.sent.String())
	}
	select {
	case result := <-done:
		t.Fatal("ACP permission answered the hook question", result)
	default:
	}
	candidate, err := prepareNativeAnswerTest(t, nativeHeldQuestion{f.job, question}, nativeSelection{Responses: []nativeQuestionResponse{{Choices: []int{2}}, {Choices: []int{1}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := submitNativeAnswer(candidate, "original-host"); err != nil || !f.client.deliverOneAnswer() {
		t.Fatal("original hook question was not delivered", err)
	}
	if result := awaitDevinHook(t, done); result.code != 0 {
		t.Fatal(result)
	}
	requireAnswerReceipt(t, permission, "delivered")
	requireAnswerReceipt(t, candidate, "delivered")
}

func TestDevinQuestionCommandWritesOfficialHookReply(t *testing.T) {
	f := newDevinQuestionFixture(t, definition.HandlerGate, true)
	request, err := readJSONFile(filepath.Join(f.job, "native-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	delete(jsondoc.Object(request), "engine")
	if err := writeAtomicJSON(filepath.Join(f.job, "native-request.json"), request); err != nil {
		t.Fatal(err)
	}
	input, _ := json.Marshal(devinOriginalQuestion("original-tool", "Original?"))
	command := exec.Command(supervisorBinary(t), "harness", "devin-tool-permission", f.job, f.endpoint)
	command.Stdin = bytes.NewReader(input)
	var out, errout bytes.Buffer
	command.Stdout, command.Stderr = &out, &errout
	done := make(chan error, 1)
	go func() { done <- command.Run() }()
	record := f.pending("original-tool", "pending")
	candidate, err := prepareNativeAnswerTest(t, nativeHeldQuestion{f.job, record}, nativeSelection{Responses: []nativeQuestionResponse{{Choices: []int{2}}, {Choices: []int{1}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := submitNativeAnswer(candidate, "original-host"); err != nil || !f.client.deliverOneAnswer() {
		t.Fatal("original command answer was not delivered", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal("original hook command failed", err, errout.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("original hook command did not finish")
	}
	want := `{"hookSpecificOutput":{"hookEventName":"PreToolUse","updatedInput":{"answers":{"Original?":{"selected":["Blue box"]},"Optional note?":{"selected":["No note"]}}}}}`
	if !jsondoc.ValuesEqual(decodeTestJSON(t, out.String()), decodeTestJSON(t, want)) || errout.Len() != 0 {
		t.Fatal("original command stdout differs from official hook contract", out.String(), errout.String())
	}
	requireAnswerReceipt(t, candidate, "delivered")
}

func TestDevinOptionalQuestionKeepsExplicitSkip(t *testing.T) {
	f := newDevinQuestionFixture(t, definition.HandlerDevelopmentBatch, false)
	done := f.start(devinOriginalQuestion("original-tool", "Original demo?"), nil)
	record := f.pending("original-tool", "pending")
	if _, err := prepareNativeAnswerTest(t, nativeHeldQuestion{f.job, record}, nativeSelection{Responses: []nativeQuestionResponse{{}, {}}}); err == nil {
		t.Fatal("missing original answers became an empty success")
	}
	candidate, err := prepareNativeAnswerTest(t, nativeHeldQuestion{f.job, record}, nativeSelection{Responses: []nativeQuestionResponse{{Choices: []int{1}}, {}}})
	if err != nil {
		t.Fatal(err)
	}
	changed, err := RelayNativeInteractions(f.run, "original-host", nil, func(value any) error {
		// The optional second question is explicitly left unanswered on the same form.
		return answerForm(t, value.(*mcp.Form), json.RawMessage(`{"action":"accept","content":{"choice_1":"1","choice_1-text_1":""}}`))
	}, nil)
	if err != nil || !changed || !f.client.deliverOneAnswer() {
		t.Fatal("explicit optional skip lost the original answer", changed, err)
	}
	result := awaitDevinHook(t, done)
	want := `{"hookSpecificOutput":{"hookEventName":"PreToolUse","updatedInput":{"answers":{"Original demo?":{"selected":["North, dock"]}}}}}`
	if result.code != 0 || !jsondoc.ValuesEqual(decodeTestJSON(t, result.out), decodeTestJSON(t, want)) {
		t.Fatal("skipped optional question acquired an inferred answer", result)
	}
	requireAnswerReceipt(t, candidate, "delivered")
}
