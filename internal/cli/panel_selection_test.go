package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/harness"
	"formal-gates/internal/panel"
	"formal-gates/internal/settings"
)

type observedPanelTransport struct {
	base    http.RoundTripper
	address string
	opened  chan struct{}
	waiting chan context.Context
	once    sync.Once
}

func (t *observedPanelTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.URL.Host == t.address && waitsForIntakePanel(request) {
		t.waiting <- request.Context()
	}
	response, err := t.base.RoundTrip(request)
	if err == nil && request.URL.Host == t.address && request.URL.Path == "/api/windows/open" && response.StatusCode == http.StatusOK {
		t.once.Do(func() {
			close(t.opened)
		})
	}
	return response, err
}
func waitSelectionOutput(t *testing.T, out *lockedTestBuffer, token string) {
	t.Helper()
	waitSelectionOutputUntil(t, out, token, nil)
}

func waitSelectionOutputUntil(t *testing.T, out *lockedTestBuffer, token string, finished <-chan struct{}) {
	t.Helper()
	// The wait ends on the token, the writer finishing or the test's wait bound.
	ctx := testWaitContext(t, t.Context())
	for {
		// Checking and subscribing share the writer's lock.
		out.mu.Lock()
		if strings.Contains(string(out.buf), token) {
			out.mu.Unlock()
			return
		}
		if out.changed == nil {
			out.changed = make(chan struct{})
		}
		changed := out.changed
		out.mu.Unlock()
		select {
		case <-changed:
		case <-finished:
			if strings.Contains(out.String(), token) {
				return
			}
			t.Fatalf("output ended without %q: %s", token, out.String())
		case <-ctx.Done():
			if strings.Contains(out.String(), token) {
				return
			}
			t.Fatalf("missing %q: %s (%v)", token, out.String(), ctx.Err())
		}
	}
}

func TestConversationSelectsAfterPanelClosesAndStartsConfirmedIntake(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, form := range []string{"name", "position", "default", "terminal", "cancelled"} {
		t.Run(form, func(t *testing.T) {
			exercisePendingPanelSelection(t, true, form)
		})
	}
}

func TestPanelClickResolvesConfigureBeforeServiceStops(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	exercisePendingPanelSelection(t, false, "name")
}

func TestPanelChoiceAnswersWaitingSelection(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, form := range []string{"panel-proposed", "panel-other"} {
		t.Run(form, func(t *testing.T) {
			exercisePendingPanelSelection(t, true, form)
		})
	}
}

func exercisePendingPanelSelection(t *testing.T, conversation bool, form string) {
	t.Helper()
	cache := t.TempDir()
	t.Setenv("LOCALAPPDATA", cache)
	t.Setenv("XDG_CACHE_HOME", cache)
	root := t.TempDir()
	const session, toolUseID = "panel-selection-owner", "toolu_select_intake"
	if conversation && form != "terminal" {
		claudeHome := t.TempDir()
		t.Setenv("CLAUDE_CONFIG_DIR", claudeHome)
		recordClaudeSession(t, claudeHome, root, session)
	}
	startAdmittedEngineRun(t, root)
	saveReviewOnlyConfiguration(t, root)
	cliStartRepo(t, root)
	preview, err := app.PrepareIntake(root, "requirements.md", "", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	canonical, err := panel.CanonicalRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := app.IdentifyIntake(&preview.IntakeCandidate); err != nil {
		t.Fatal(err)
	}
	if err := app.CompleteIntakeClarification(&preview.IntakeCandidate); err != nil {
		t.Fatal(err)
	}
	candidate, position, err := app.SaveOriginalPayload(workflowPayloadDirectory(canonical, "", "intake"), mustJSON(t, preview.IntakeCandidate))
	if err != nil {
		t.Fatal(err)
	}
	before, err := filepath.Glob(filepath.Join(root, app.EngineNamespace, "*", "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	_, options, err := settings.LoadConfigurations(root, home)
	if err != nil {
		t.Fatal(err)
	}
	var chosen settings.ConfigurationOption
	for _, option := range options {
		if option.Active {
			chosen = option
			break
		}
	}
	if chosen.Name == "" {
		t.Fatal("no active configuration was published")
	}
	selection := chosen.Name
	switch form {
	case "position":
		selection = strconv.Itoa(chosen.Position)
	case "default":
		selection = ""
	}
	expectedConfiguration := chosen.Name
	if form == "panel-other" {
		expectedConfiguration = "other"
		if _, err := settings.SaveConfiguration(root, home, "project", expectedConfiguration, chosen.Name, nil); err != nil {
			t.Fatal(err)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	service, err := panel.PrepareService(ctx, home, testDependencies())
	if err != nil {
		t.Fatal(err)
	}
	serviceStopped := make(chan struct{})
	var serviceErr error
	go func() {
		defer close(serviceStopped)
		serviceErr = service.Serve(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-serviceStopped
		service.Release()
	})
	descriptor, err := service.OpenWindow(ctx, root, candidate, "", "")
	window := panel.Window{ID: descriptor.Window, URL: descriptor.URL}
	if err != nil {
		t.Fatal(err)
	}
	original := http.DefaultTransport
	observer := &observedPanelTransport{base: original, address: service.Instance.Addr, opened: make(chan struct{}), waiting: make(chan context.Context, 4)}
	http.DefaultTransport = observer
	defer func() {
		http.DefaultTransport = original
	}()
	in, feed := io.Pipe()
	defer in.Close()
	defer feed.Close()
	var out, stderr lockedTestBuffer
	done := make(chan error, 1)
	dependencies := testDependencies()
	dependencies.NativeConfigRoot = harness.NativeConfigRoot
	go func() {
		code, err := runWorkflowServe([]string{"--root", root}, IO{Application: dependencies, Services: testExecutionServices(), Context: ctx, Stdin: in, Stdout: &out, Stderr: &stderr})
		if err == nil && code != 0 {
			err = fmt.Errorf("serve exit %d", code)
		}
		done <- err
	}()
	encoder := json.NewEncoder(feed)
	send := func(id int, name string, args any, metadata ...map[string]string) {
		t.Helper()
		params := map[string]any{"name": name, "arguments": args}
		if len(metadata) != 0 {
			params["_meta"] = metadata[0]
		}
		if err := encoder.Encode(map[string]any{"id": id, "method": "tools/call", "params": params}); err != nil {
			t.Fatal(err)
		}
	}
	if err := encoder.Encode(map[string]any{"id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2025-11-25", "capabilities": map[string]any{"elicitation": map[string]any{"form": map[string]any{}}}}}); err != nil {
		t.Fatal(err)
	}
	send(2, "configure", map[string]any{"intake": position})
	select {
	case <-observer.opened:
	case <-time.After(10 * time.Second):
		t.Fatalf("configure did not open existing panel: %s %s", out.String(), stderr.String())
	}
	if _, result, err := panelTestWindowStatus(ctx, service.Instance, window.ID); err != nil || result != nil {
		t.Fatal("opening panel completed selection", result, err)
	}
	clickPanel := func() {
		t.Helper()
		if err := selectPanelTestWindow(ctx, service.Instance, root, home, window.ID, expectedConfiguration); err != nil {
			t.Fatal(err)
		}
	}
	// awaitPanel returns the context of a selection call waiting on the panel.
	awaitPanel := func() context.Context {
		t.Helper()
		select {
		case waiting := <-observer.waiting:
			return waiting
		case <-time.After(10 * time.Second):
			t.Fatalf("selection did not wait for its open panel: %s %s", out.String(), stderr.String())
			return nil
		}
	}
	closePanel := func() {
		t.Helper()
		if strings.Contains(out.String(), `"method":"elicitation/create"`) {
			t.Fatal("selection opened a form beside its open panel", out.String())
		}
		if err := closePanelTestWindow(ctx, service.Instance, window.ID); err != nil {
			t.Fatal(err)
		}
	}
	closesPanel := conversation && !strings.HasPrefix(form, "panel-")
	if conversation {
		if !closesPanel {
			send(6, "select_intake", map[string]any{"intake": position, "configuration": chosen.Name})
			awaitPanel()
			clickPanel()
			waitSelectionOutput(t, &out, `"id":6`)
			assertPanelSelection(t, out.String(), expectedConfiguration)
			selection = expectedConfiguration
		} else if form == "terminal" {
			go func() {
				<-observer.waiting
				if err := closePanelTestWindow(ctx, service.Instance, window.ID); err != nil {
					t.Error(err)
				}
			}()
			if _, err := presentIntakeSelection(t, func(streams IO) (any, error) {
				return runWorkflowSelect([]string{"--root", root, "--intake", strconv.Itoa(position), "--configuration", expectedConfiguration}, streams)
			}, IO{Application: testDependencies(), Services: testExecutionServices(), nativeForm: acceptIntakeForm, Stdout: io.Discard}); err != nil {
				t.Fatal(err)
			}
		} else {
			answer := func(id int) map[string]any {
				t.Helper()
				waitSelectionOutput(t, &out, fmt.Sprintf(`"id":%d`, id))
				for _, line := range strings.Split(out.String(), "\n") {
					var frame struct {
						ID     int            `json:"id"`
						Result map[string]any `json:"result"`
					}
					if json.Unmarshal([]byte(line), &frame) == nil && frame.ID == id {
						return frame.Result
					}
				}
				t.Fatalf("missing reply to call %d", id)
				return nil
			}
			configuration := selection
			if configuration == "" {
				configuration = expectedConfiguration
			}
			arguments := map[string]any{"intake": position, "configuration": configuration}
			if form == "cancelled" {
				send(7, "select_intake", arguments)
				waiting := awaitPanel()
				if err := encoder.Encode(map[string]any{"method": "notifications/cancelled", "params": map[string]any{"requestId": 7}}); err != nil {
					t.Fatal(err)
				}
				select {
				case <-waiting.Done():
				case <-time.After(10 * time.Second):
					t.Fatal("cancelled selection kept waiting on its panel")
				}
				if open, result, err := panelTestWindowStatus(ctx, service.Instance, window.ID); err != nil || !open || result != nil {
					t.Fatal("cancelled selection changed its panel", open, result, err)
				}
			}
			send(4, "select_intake", arguments)
			awaitPanel()
			closePanel()
			if view := replyText(t, answer(4)); !strings.Contains(view, "未获得主对话的原生会话身份") || strings.Contains(out.String(), `"method":"elicitation/create"`) {
				t.Fatal("selection without a native controller opened a form", view)
			}
			arguments["source"] = map[string]string{"session": session}
			metadata := map[string]string{"claudecode/toolUseId": toolUseID}
			send(5, "select_intake", arguments, metadata)
			view := replyText(t, answer(5))
			send(8, "worker", map[string]any{"operation": "operations", "arguments": map[string]string{"call": toolUseID}, "source": arguments["source"]})
			var facts workflowHostFacts
			if err := json.Unmarshal(claudePayload(t, answer(8)).Result, &facts); err != nil || len(facts.FeedbackDeliveries) != 1 {
				t.Fatal("the plugin did not learn what the selection shows", facts, err)
			}
			marker, body := facts.FeedbackDeliveries[0].ConfirmationMarker, facts.FeedbackDeliveries[0].Feedback
			if marker == "" || strings.Contains(view, body) || !strings.Contains(body, "配置「"+expectedConfiguration+"」") || strings.Contains(out.String(), `"method":"elicitation/create"`) {
				t.Fatal("selection opened a form before its original native display", view)
			}
			recordClaudeDisplay(t, session, toolUseID, marker)
			send(6, "select_intake", arguments, metadata)
			waitSelectionOutput(t, &out, `"method":"elicitation/create"`)
			var formID json.RawMessage
			for _, line := range strings.Split(out.String(), "\n") {
				var frame struct {
					ID     json.RawMessage `json:"id"`
					Method string          `json:"method"`
					Params struct {
						Schema map[string]any `json:"requestedSchema"`
					} `json:"params"`
				}
				if json.Unmarshal([]byte(line), &frame) == nil && frame.Method == "elicitation/create" {
					formID = frame.ID
					assertStandardConfirmationSchema(t, frame.Params.Schema)
				}
			}
			if len(formID) == 0 {
				t.Fatal("original selection form has no native request identity")
			}
			if err := encoder.Encode(map[string]any{"id": formID, "result": map[string]any{"action": "accept", "content": map[string]any{}}}); err != nil {
				t.Fatal(err)
			}
			waitSelectionOutput(t, &out, `"id":6`)
		}
		send(3, "select_intake", map[string]any{"intake": position, "configuration": selection})
		waitSelectionOutput(t, &out, `"id":3`)
	} else {
		clickPanel()
		waitSelectionOutput(t, &out, "用户已选择配置「"+expectedConfiguration+"」")
		selectedStates, err := filepath.Glob(filepath.Join(root, app.EngineNamespace, "*", "state.json"))
		if err != nil || !reflect.DeepEqual(before, selectedStates) {
			t.Fatal("configuration selection alone started a run", selectedStates, err)
		}
		send(3, "select_intake", map[string]any{"intake": position, "configuration": selection})
		waitSelectionOutput(t, &out, `"id":3`)
	}
	// The original configure waiter receives the result before the last-window service exits.
	waitSelectionOutput(t, &out, `"id":2`)
	var result *string
	replyDecoder := json.NewDecoder(bytes.NewReader(out.Bytes()))
	for {
		var frame struct {
			ID     json.RawMessage `json:"id"`
			Result struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		if err := replyDecoder.Decode(&frame); err != nil {
			if err == io.EOF {
				break
			}
			t.Fatal(err)
		}
		if string(frame.ID) == "2" {
			if len(frame.Result.Content) != 1 {
				t.Fatal("configure result lacks its original answer", frame)
			}
			result = &frame.Result.Content[0].Text
			break
		}
	}
	if result == nil {
		t.Fatal("original configure waiter did not resolve", out.String())
	}
	if chosen := strings.Contains(*result, "用户已选择配置「"+expectedConfiguration+"」"); chosen == closesPanel {
		t.Fatalf("panel choice: %s", *result)
	}
	open, _, err := panelTestWindowStatus(ctx, service.Instance, window.ID)
	if err != nil {
		// The service stops once its last window closes, so this status read
		// can lose to that shutdown; only a stopped service with no shutdown
		// error proves the window closed, any other status failure still fails.
		select {
		case <-serviceStopped:
			if serviceErr != nil {
				t.Fatalf("last-window service shutdown: %v", serviceErr)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("conversation left its panel open: %v %v", open, err)
		}
	} else if open {
		t.Fatalf("conversation left its panel open: %v %v", open, err)
	}
	feed.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serve: %v %s %s", err, out.String(), stderr.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve did not finish")
	}
	after, err := filepath.Glob(filepath.Join(root, app.EngineNamespace, "*", "state.json"))
	if err != nil || len(after) != len(before)+1 {
		t.Fatalf("confirmed startup did not create exactly one run: before=%v after=%v err=%v", before, after, err)
	}
	select {
	case <-serviceStopped:
		if serviceErr != nil {
			t.Fatalf("last-window service shutdown: %v", serviceErr)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("last-window service did not stop after delivering selected")
	}
	decoder := json.NewDecoder(strings.NewReader(out.String()))
	var started string
	for decoder.More() {
		var frame struct {
			ID     any `json:"id"`
			Result struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
				IsError bool `json:"isError"`
			} `json:"result"`
		}
		if err := decoder.Decode(&frame); err != nil {
			t.Fatal(err)
		}
		if frame.ID == float64(3) {
			if frame.Result.IsError || len(frame.Result.Content) != 1 {
				t.Fatal("confirmed startup returned an error", frame)
			}
			started = repliedRun(t, frame.Result.Content[0].Text)
		}
	}
	var request app.StartRequest
	if err := readJSONFileInto(filepath.Join(root, app.EngineNamespace, started, "request.json"), &request); err != nil {
		t.Fatal(err)
	}
	forms := 0
	if closesPanel && form != "terminal" {
		forms = 1
	}
	if got := strings.Count(out.String(), `"method":"elicitation/create"`); got != forms {
		t.Fatalf("selection/start forms=%d want=%d", got, forms)
	}
	if request.IntakeConfirmationReceipt.Confirmation != "conversation" || request.IntakeConfirmationReceipt.Digest != preview.IntakeCandidate.Digest {
		t.Fatal("confirmed startup did not preserve its conversation source", started)
	}
}

// assertPanelSelection checks that the selection call returned the choice made
// in the panel without opening a form of its own.
func assertPanelSelection(t *testing.T, output, configuration string) {
	t.Helper()
	for _, line := range strings.Split(output, "\n") {
		var frame struct {
			ID     json.RawMessage `json:"id"`
			Result map[string]any  `json:"result"`
		}
		if json.Unmarshal([]byte(line), &frame) != nil || string(frame.ID) != "6" {
			continue
		}
		if text := replyText(t, frame.Result); frame.Result["isError"] == true || !strings.Contains(text, "用户选定配置「"+configuration+"」") {
			t.Fatalf("panel choice %q was not returned: %s", configuration, text)
		}
		return
	}
	t.Fatal("selection call did not return", output)
}
