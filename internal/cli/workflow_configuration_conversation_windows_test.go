//go:build windows

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/app"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/harness/workertest"
	"formal-gates/internal/host"
	"formal-gates/internal/installation"
	"formal-gates/internal/panel"
	"formal-gates/internal/settings"
)

func TestBoundConfigurationRejectsInvalidRouteThroughPanelAndCLI(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	f, root, streams := workflowHostBoundaryFixture(t, false)
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, ".gates", "config.json")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"set", "--root", root, "--configuration", run.Configuration.Name, "--flow-node", "development", "--enabled", "false"}
	_, cliErr := runSettingsCommand(args, streams, func(app.ConfigurationChange) error {
		t.Fatal("an invalid route should not proceed to user approval")
		return nil
	}, nil)
	candidate := settings.CloneConfiguration(run.Configuration.Configuration)
	candidate.SetFlowNodeEnabled("development", false)
	backend := panel.Backend{Application: testDependencies(), Root: root, Home: os.Getenv("HOME")}
	_, panelErr := backend.Save("project", run.Configuration.Name, candidate, true, nil)
	after, err := os.ReadFile(path)
	if err != nil || cliErr == nil || panelErr == nil || cliErr.Error() != panelErr.Error() || !strings.Contains(cliErr.Error(), "with the development node disabled") || !bytes.Equal(before, after) {
		t.Fatal("the entry points did not preserve the saved route and return its engine constraint", cliErr, panelErr, err)
	}
}

func TestConfigurationConversationPublicWindowRequiresExplicitChoice(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	_, root, _ := workflowHostBoundaryFixture(t, true)
	caller, presentationRun := projectConfirmationFixture(t, root)
	path := filepath.Join(root, ".gates", "config.json")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	input, feed := io.Pipe()
	output, writer := io.Pipe()
	t.Cleanup(func() { _ = feed.Close(); _ = input.Close(); _ = output.Close(); _ = writer.Close() })
	var diagnostics bytes.Buffer
	served := make(chan int, 1)
	go func() {
		code, err := runWorkflowServe([]string{"--root", root}, IO{Application: testDependencies(), Services: testExecutionServices(), Context: ctx, Stdin: input, Stdout: writer, Stderr: &diagnostics})
		if err != nil {
			fmt.Fprintln(&diagnostics, err)
		}
		served <- code
	}()
	encoder, decoder := json.NewEncoder(feed), json.NewDecoder(output)
	send := func(value any) {
		t.Helper()
		if err := encoder.Encode(value); err != nil {
			t.Fatal(err)
		}
	}
	read := func() map[string]any {
		t.Helper()
		var value map[string]any
		if err := decoder.Decode(&value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	send(map[string]any{"id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"elicitation": map[string]any{"form": map[string]any{}}}}})
	read()
	send(map[string]any{"id": 20, "method": "tools/list"})
	if list := mustJSON(t, read()); bytes.Contains(list, []byte(workflowConfirmationURI)) ||
		bytes.Contains(list, []byte(workflowConfirmationReceiptTool)) {
		t.Fatal("a connection without MCP Apps advertised a display resource or callback")
	}
	arguments := map[string]any{"configuration": "parallel", "flowNode": "qa", "enabled": false}
	call := func(id int) {
		metadata := map[string]any{"x-codex-turn-metadata": map[string]string{"thread_id": caller.Session, "turn_id": caller.Turn}}
		send(map[string]any{"id": id, "method": "tools/call", "params": map[string]any{"name": "configure_conversation", "arguments": arguments, "_meta": metadata}})
	}
	arguments["choice"] = "confirm"
	call(3)
	if refused := read(); refused["method"] != nil || refused["result"].(map[string]any)["isError"] != true {
		t.Fatal("model-supplied confirmation became a user window response", refused)
	}
	delete(arguments, "choice")
	var view string
	for id := 4; id < 6; id++ {
		call(id)
		frame := read()
		result, _ := frame["result"].(map[string]any)
		if frame["method"] != nil || result["isError"] != false {
			t.Fatal("a choice the user has not seen opened a form", frame)
		}
		if view = replyText(t, result); !strings.Contains(quotedText(view), "关闭后续节点") {
			t.Fatal("configuration lost the original proposed consequence", view)
		}
	}
	recordConfirmationProof(t, presentationRun, *caller, "configure_conversation", view)
	for index, answer := range []map[string]any{
		{"action": "decline", "content": map[string]any{"reason": "先不改"}},
		{"action": "cancel"},
		{"action": "accept", "content": map[string]any{"choice": "confirm"}},
		{"action": "accept", "content": map[string]any{"approval": true}},
		{"action": "accept", "content": map[string]any{}},
	} {
		call(index + 6)
		window := read()
		if window["method"] != "elicitation/create" {
			t.Fatal("configuration did not use the real user form", window)
		}
		params := window["params"].(map[string]any)
		message := params["message"].(string)
		if !strings.Contains(message, "parallel") || !strings.Contains(message, "后续职责") || strings.Contains(message, root) || strings.Contains(message, "qa-blackbox") {
			t.Fatal("configuration window lost its concise operation or included original chat details", message)
		}
		schema := params["requestedSchema"].(map[string]any)
		properties := schema["properties"].(map[string]any)
		if _, ok := properties["reason"]; !ok {
			t.Fatal("configuration window lost its optional note", schema)
		}
		assertStandardConfirmationSchema(t, schema)
		send(map[string]any{"id": window["id"], "result": answer})
		response := read()
		if response["method"] != nil {
			t.Fatal("configuration response opened another native question", response)
		}
		after, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if index < 4 && !bytes.Equal(before, after) {
			t.Fatal("a declined, cancelled or invalid user response changed the configuration", answer)
		}
		if index == 4 {
			result, ok := response["result"].(map[string]any)
			if !ok || result["isError"] == true || replyText(t, result) != "配置已修改并保存。" || bytes.Equal(before, after) {
				t.Fatal("explicit native confirmation did not apply the original choice", response)
			}
		}
	}
	_ = feed.Close()
	if code := <-served; code != 0 || diagnostics.Len() != 0 {
		t.Fatal("configuration server failed", code, diagnostics.String())
	}
}

func TestConfigurationConversationUsesDesktopDisplayOnce(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	_, root, _ := workflowHostBoundaryFixture(t, true)
	caller, _ := projectConfirmationFixture(t, root)
	path := filepath.Join(root, ".gates", "config.json")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	request, read, send, finish := desktopConfirmationWire(t, root, "")
	request(2, "tools/list", nil)
	tools := read()["result"].(map[string]any)["tools"].([]any)
	if len(tools) != len(confirmationTools())+1 {
		t.Fatal("desktop negotiation changed the ordinary tool list", len(tools))
	}
	var callback bool
	for _, entry := range tools {
		tool := entry.(map[string]any)
		name := tool["name"].(string)
		meta, _ := tool["_meta"].(map[string]any)
		ui, _ := meta["ui"].(map[string]any)
		mode, _ := meta["openai/ui"].(map[string]any)
		switch {
		case name == workflowConfirmationReceiptTool:
			callback = reflect.DeepEqual(ui["visibility"], []any{"app"}) && ui["resourceUri"] == nil
		case host.WorkflowPresentationTool(name):
			if ui["resourceUri"] != workflowConfirmationURI || mode["preferredModelDisplayMode"] != "inline" {
				t.Fatal("desktop negotiation omitted the inline confirmation resource", name, meta)
			}
		default:
			if ui["resourceUri"] != nil || mode["preferredModelDisplayMode"] != nil {
				t.Fatal("a tool outside the presentation path advertised a confirmation resource", name, meta)
			}
		}
	}
	if !callback {
		t.Fatal("desktop negotiation omitted the app-only display callback")
	}
	request(3, "resources/read", map[string]any{"uri": workflowConfirmationURI})
	if resource := read(); !bytes.Contains(mustJSON(t, resource), []byte("ui/notifications/tool-result")) {
		t.Fatal("desktop resource omitted the standard tool result receiver")
	}
	arguments := map[string]any{"configuration": "parallel", "flowNode": "qa", "enabled": false}
	original := map[string]any{"x-codex-turn-metadata": map[string]string{"thread_id": caller.Session, "turn_id": caller.Turn}}
	call := func(id int, tool string, args, meta map[string]any) {
		request(id, "tools/call", map[string]any{"name": tool, "arguments": args, "_meta": meta})
	}
	prepare := func(id int) string {
		t.Helper()
		call(id, "configure_conversation", arguments, original)
		frame := read()
		if frame["id"] != float64(id) || frame["method"] != nil {
			t.Fatal("the short form preceded the presentation", frame)
		}
		result := frame["result"].(map[string]any)
		metadata := result["_meta"].(map[string]any)
		if metadata["ui"].(map[string]any)["resourceUri"] != workflowConfirmationURI {
			t.Fatal("the prepared candidate did not request its card", metadata)
		}
		private := metadata[workflowConfirmationMetadata].(map[string]any)
		body, token := private["body"].(string), private["receipt"].(string)
		if !strings.Contains(body, "关闭后续节点") || token == "" {
			t.Fatal("the original candidate did not reach the card", private)
		}
		public := replyText(t, result)
		if strings.Contains(public, body) || strings.Contains(public, token) || result["structuredContent"] != nil || !strings.Contains(public, "原决定仍待处理") {
			t.Fatal("the model-facing result exposed the private display or lost the pending boundary", result)
		}
		return token
	}
	token := prepare(5)
	receipt := map[string]any{"receipt": token}
	call(6, workflowConfirmationReceiptTool, receipt, map[string]any{"threadId": "other-session"})
	if refused := read(); refused["method"] != nil || refused["result"].(map[string]any)["isError"] != true {
		t.Fatal("another conversation opened the original form", refused)
	}
	desktop := map[string]any{"threadId": caller.Session}
	call(7, workflowConfirmationReceiptTool, receipt, desktop)
	window := read()
	if window["method"] != "elicitation/create" {
		t.Fatal("the original display did not open the native form", window)
	}
	params := window["params"].(map[string]any)
	assertStandardConfirmationSchema(t, params["requestedSchema"].(map[string]any))
	send(map[string]any{"id": window["id"], "result": map[string]any{"action": "cancel"}})
	if response := read(); response["id"] != float64(7) || response["method"] != nil {
		t.Fatal("cancellation triggered another form", response)
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("a cancelled display callback changed the saved configuration", err)
	}
	call(8, workflowConfirmationReceiptTool, receipt, desktop)
	if duplicate := read(); duplicate["method"] != nil || !inactiveDisplayReply(duplicate) {
		t.Fatal("a replay reopened the form or reported a live failure", duplicate)
	}
	finish()
}

func inactiveDisplayReply(frame map[string]any) bool {
	result, _ := frame["result"].(map[string]any)
	metadata, _ := result["_meta"].(map[string]any)
	display, _ := metadata[workflowConfirmationMetadata].(map[string]any)
	return result["isError"] == false && len(display) == 1 && display["status"] == "inactive"
}

func TestDriveUsesDesktopDisplayForOriginalCandidate(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root, home := testkit.ShortRoot(t), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
	owner := startAdmittedEngineRunWithProviders(t, root, []string{"codex"})
	caller, _ := projectConfirmationFixture(t, root)
	workflowTopologyFixture(t, owner, root, &developmentplan.TopologyDecision{Decision: "no-split", Note: "Review the original plan before continuing"})
	admission, err := installation.ResolveEngineAdmission(root, "")
	if err != nil {
		t.Fatal(err)
	}
	request, read, send, finish := desktopConfirmationWire(t, root, admission.Target)
	call := func(id int, tool string, args, meta map[string]any) {
		request(id, "tools/call", map[string]any{"name": tool, "arguments": args, "_meta": meta})
	}
	if _, err := owner.RequestWorkflowChoice(); err != nil {
		t.Fatal(err)
	}
	pending, err := owner.Show()
	if err != nil || len(pending.PendingAsks) == 0 {
		t.Fatal("the isolated workflow has no original plan decision", err)
	}
	session := caller.Session
	driveMeta := map[string]any{"x-codex-turn-metadata": map[string]string{
		"thread_id": session, "turn_id": caller.Turn,
	}}
	drive := map[string]any{"run": 1, "source": map[string]string{"transport": "codex-code-mode"}}
	call(9, "drive", drive, driveMeta)
	driveFrame := read()
	driveResult := driveFrame["result"].(map[string]any)
	driveMetadata, _ := driveResult["_meta"].(map[string]any)
	driveDisplay, _ := driveMetadata[workflowConfirmationMetadata].(map[string]any)
	driveToken, _ := driveDisplay["receipt"].(string)
	body, _ := driveDisplay["body"].(string)
	if driveToken == "" || !strings.Contains(body, "开发计划") {
		t.Fatalf("drive did not present the original plan decision: %s\n%s", replyText(t, driveResult), body)
	}
	prepared, err := owner.Show()
	var originalRequests, presentedRequests []string
	for _, ask := range pending.PendingAsks {
		originalRequests = append(originalRequests, ask.RequestID)
	}
	for _, ask := range prepared.PendingAsks {
		presentedRequests = append(presentedRequests, ask.RequestID)
	}
	if err != nil || !reflect.DeepEqual(originalRequests, presentedRequests) {
		t.Fatal("preparing the card changed the original plan decision", err, originalRequests, presentedRequests)
	}
	call(10, workflowConfirmationReceiptTool, map[string]any{"receipt": driveToken}, map[string]any{"threadId": session})
	planForm := read()
	planParams := planForm["params"].(map[string]any)
	if planForm["method"] != "elicitation/create" ||
		!strings.HasPrefix(planParams["message"].(string), "确认开发计划改动") ||
		!bytes.Contains(mustJSON(t, planParams["requestedSchema"]), []byte("第1项：开发计划改动")) {
		t.Fatal("the drive callback did not open the original group form", planForm)
	}
	send(map[string]any{"id": planForm["id"], "result": map[string]any{"action": "cancel"}})
	response := read()
	if result, ok := response["result"].(map[string]any); response["id"] != float64(10) ||
		response["method"] != nil || !ok || result["_meta"] != nil {
		t.Fatal("the cancelled plan form produced another display or lost its callback")
	}
	current, err := owner.Show()
	if err != nil || current.Revision != prepared.Revision || !reflect.DeepEqual(current.PendingAsks, prepared.PendingAsks) {
		t.Fatalf("cancelling the grouped form changed the original state: revision %d/%d, %v", current.Revision, prepared.Revision, err)
	}
	finish()
}

func desktopConfirmationWire(t *testing.T, root, packageRoot string) (func(int, string, map[string]any), func() map[string]any, func(any), func()) {
	t.Helper()
	return workflowConfirmationWire(t, root, packageRoot, map[string]any{
		"clientInfo": map[string]string{"name": "codex-mcp-client"}, "protocolVersion": "2025-11-25",
		"capabilities": map[string]any{
			"extensions":  map[string]any{"io.modelcontextprotocol/ui": map[string]any{"mimeTypes": []string{"text/html;profile=mcp-app"}}},
			"elicitation": map[string]any{"form": map[string]any{}},
		},
	})
}

func TestConfigurationConversationRequiresOriginalUserForm(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	f, root, _ := workflowHostBoundaryFixture(t, true)
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	beforeValue := func() settings.Configuration {
		t.Helper()
		_, options, err := settings.LoadConfigurations(root, os.Getenv("HOME"))
		if err != nil {
			t.Fatal(err)
		}
		selected, err := settings.SelectConfiguration(options, "parallel")
		if err != nil {
			t.Fatal(err)
		}
		return selected.Configuration
	}
	before := beforeValue()
	no := false
	choice := workflowConfigurationChoice{Root: root, Scope: "project", Configuration: "parallel", FlowNode: "qa", Enabled: &no}
	forms := 0
	streams := IO{Application: testDependencies(), Services: testExecutionServices(), Context: context.Background(), nativeForm: func(any) error { forms++; return fmt.Errorf("unexpected form") }}
	streams.nativeForm = func(value any) error {
		forms++
		form := value.(*harness.Form)
		if !strings.Contains(form.Message, choice.Configuration) || strings.Contains(form.Message, root) || strings.Contains(form.Message, run.RunID) {
			return fmt.Errorf("unexpected configuration form: %s", form.Message)
		}
		form.Action, form.UnacceptedContent = "decline", []byte(`{"reason":"先不改"}`)
		return fmt.Errorf("native confirmation decline; operation was not executed")
	}
	shown := displayConfigurationFixture(t, &streams, choice)
	if forms != 0 || !strings.Contains(shown, "流程："+run.RunID) || !strings.Contains(shown, "关闭后续节点") || !reflect.DeepEqual(before, beforeValue()) {
		t.Fatalf("the change opened a form or was saved before the user saw which run it affects: forms=%d\n%s", forms, shown)
	}
	cancelled, err := configurationReply(streams, choice)
	if err != nil || cancelled != "用户没有同意这次修改，配置保持不变。\n用户说明：先不改" || forms != 1 || !reflect.DeepEqual(before, beforeValue()) {
		t.Fatalf("cancel changed the original configuration: %s forms=%d err=%v", cancelled, forms, err)
	}
	streams.nativeForm = func(value any) error {
		forms++
		form := value.(*harness.Form)
		form.Action, form.Content = "accept", []byte(`{}`)
		return nil
	}
	accepted, err := configurationReply(streams, choice)
	if err != nil || accepted != "配置已修改并保存。" || forms != 2 || beforeValue().QAModeEnabled("blackbox") {
		t.Fatalf("confirmed configuration did not apply exactly once: %s forms=%d err=%v", accepted, forms, err)
	}
}

func TestClaudeRepeatedCallReplaysConfigurationChange(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	f, root, _ := workflowHostBoundaryFixture(t, true)
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	forms := 0
	configure := claudeDisplayCalls(t, root, run, func(id any, _ map[string]any) (any, map[string]any) {
		forms++
		return id, map[string]any{"action": "cancel"}
	})
	first, repeated := configure("configure_conversation", "toolu_configure", map[string]any{"scope": "project", "configuration": "parallel",
		"flowNode": "qa", "enabled": false})
	if first.facts.FeedbackDeliveries[0].ResumeRunID != "" {
		t.Fatal("a configuration change must be opened by its original call", first.facts.FeedbackDeliveries[0])
	}
	if forms != 1 || !strings.Contains(repeated.text, "用户没有同意这次修改") {
		t.Fatal("the repeated call did not open the displayed change", forms, repeated.text)
	}
}

func TestConfigurationConversationRejectsStaleForm(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	_, root, _ := workflowHostBoundaryFixture(t, true)
	no := false
	choice := workflowConfigurationChoice{Root: root, Scope: "project", Configuration: "parallel", FlowNode: "qa", Enabled: &no}
	streams := IO{Application: testDependencies(), Services: testExecutionServices(), Context: context.Background(), nativeForm: func(value any) error {
		if _, err := settings.EditConfiguration(root, os.Getenv("HOME"), "project", "parallel", nil, func(c *settings.Configuration) error {
			c.SetQAMode("whitebox", true)
			return nil
		}); err != nil {
			return err
		}
		form := value.(*harness.Form)
		form.Action, form.Content = "accept", []byte(`{}`)
		return nil
	}}
	displayConfigurationFixture(t, &streams, choice)
	if _, err := configurationReply(streams, choice); err == nil {
		t.Fatal("a stale confirmation applied the changed configuration")
	}
	_, options, err := settings.LoadConfigurations(root, os.Getenv("HOME"))
	if err != nil {
		t.Fatal(err)
	}
	current, err := settings.SelectConfiguration(options, "parallel")
	if err != nil || !current.Configuration.QAModeEnabled("blackbox") {
		t.Fatal("stale confirmation disabled the original selected QA group", err)
	}
}

func TestSettingsClosesClaimedReviewAfterItsOriginalResult(t *testing.T) {
	f, root, streams := codexConsumer(t)
	streams.Stderr, streams.Stdout = io.Discard, io.Discard
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	const node = "product-review"
	const name = "仅评审"
	if _, err := settings.EditConfiguration(root, home, "project", name, nil, func(candidate *settings.Configuration) error {
		candidate.SetFlowNodeEnabled("start-readiness", true)
		candidate.SetFlowNodeEnabled("development", true)
		return nil
	}, streams.Application.ConfigurationWriteGuard(root, nil)); err != nil {
		t.Fatal(err)
	}
	view, err := consumeWorkflow(streams, f, root, "native-consumer")
	if err != nil {
		t.Fatal(err)
	}
	original := nativeConsumerOperation(t, view)
	if original.Kind != workflow.ExecutionStart || original.Choice.Model != "worker-model" || original.Choice.ReasoningEffort != "high" {
		t.Fatal("product review lost its original execution choice", original)
	}
	const turn = "original-product-review"
	ref := nativeConsumerSource(t, original, "01900000-0000-7000-8000-000000000087", turn)
	running := nativeConsumerObserve(t, streams, root, original, nativeConsumerFact(t, original, ref, workflow.ExecutionRunning, ""))
	product := func(run app.Run) workflow.ExecutionNodeState {
		i := slices.IndexFunc(run.NodeStates, func(state workflow.ExecutionNodeState) bool { return state.Node == node })
		if i < 0 {
			t.Fatal("product review was missing from the execution nodes")
		}
		return run.NodeStates[i]
	}
	issued := currentRun(t, f)
	if current := product(issued); running.Acceptance != "ACCEPTED" || !current.Enabled || !current.Running || current.Editable {
		t.Fatal("fixture must hold a running native product review", current, running.Acceptance)
	}
	path := filepath.Join(root, ".gates", "config.json")
	before := readNativeConsumerFile(t, path)
	args := []string{"set", "--root", root, "--configuration", name, "--flow-node", node, "--enabled", "false"}
	if _, err := runSettings(args, streams); err == nil || !strings.Contains(err.Error(), "USER_CONTROL_REQUIRED") || !bytes.Equal(before, readNativeConsumerFile(t, path)) {
		t.Fatal("the CLI must require a real approval before saving the closure", err)
	}
	changed := settings.CloneConfiguration(issued.Configuration.Configuration)
	changed.SetFlowNodeEnabled(node, false)
	changed.RoundLimits = map[string]int{node: 12}
	backend := panel.Backend{Application: streams.Application, Root: root, Home: home}
	if _, err := backend.Save("project", name, changed, true, nil); err == nil || !strings.Contains(err.Error(), "already completed, claimed, or bypassed") || !bytes.Equal(before, readNativeConsumerFile(t, path)) {
		t.Fatal("closing from the panel must not also change locked review settings", err)
	}

	disabled := false
	choice := workflowConfigurationChoice{Root: root, Configuration: name, FlowNode: node, Enabled: &disabled}
	forms := 0
	streams.nativeForm = func(value any) error {
		forms++
		if !bytes.Equal(before, readNativeConsumerFile(t, path)) {
			t.Fatal("the library changed before the original response")
		}
		form := value.(*harness.Form)
		var schema map[string]any
		if err := json.Unmarshal(mustJSON(t, form.RequestedSchema), &schema); err != nil {
			t.Fatal(err)
		}
		assertStandardConfirmationSchema(t, schema)
		form.Action, form.Content = "accept", []byte(`{}`)
		return nil
	}
	parent := streams.nativeCall
	if shown := displayConfigurationFixture(t, &streams, choice); !strings.Contains(shown, "流程："+original.Ref.RunID+"\n关闭后续节点："+node+"\n") {
		t.Fatal("the decision did not identify the original run and review", shown)
	}
	accepted, err := configurationReply(streams, choice)
	if err != nil || accepted != "配置已修改并保存。" || forms != 1 || bytes.Equal(before, readNativeConsumerFile(t, path)) {
		t.Fatal("the single native approval did not save the closure", accepted, err)
	}
	if _, err := runSettings(args, streams); err != nil {
		t.Fatal("saving the exact closure again requested a new response", err)
	}
	// The configuration was decided in its own conversation; the claimed review reports to its parent.
	streams.nativeCall = parent
	f, err = streams.Application.Open(root, original.Ref.RunID)
	if err != nil {
		t.Fatal(err)
	}
	closing, err := f.Drive()
	state := nativeConsumerState(t, f)
	entry := state.AppliedConfigurations[len(state.AppliedConfigurations)-1]
	if current := product(closing); err != nil || !current.Running || !current.Closing || current.Editable || !state.FlowNodeEnabled(node) || !slices.Equal(entry.PendingNodes, []string{node}) || entry.Effect.AppliedRevision != 0 {
		t.Fatal("saving closed the review before its native call returned", current, entry, err)
	}
	observe, err := f.ExecutionOperation(original.Ref)
	if err != nil || observe.Kind != workflow.ExecutionObserve || observe.Ref != original.Ref || !observe.Choice.Equal(original.Choice) || observe.RequestDigest != original.RequestDigest {
		t.Fatal("reopening lost the original claimed execution or selection", observe, err)
	}
	if _, err := workertest.Tool(original.Directory, "submit", ref.Session, json.RawMessage(`{"findings":[]}`), streams.Services); err != nil {
		t.Fatal(err)
	}
	nativeConsumerRecord(t, ref.Transcript, map[string]any{"type": "event_msg", "payload": map[string]string{"type": "task_complete", "turn_id": turn}})
	nativeConsumerObserve(t, streams, root, original, nativeConsumerFact(t, original, ref, workflow.ExecutionEnded, workflow.ExecutionCompleted))
	completed := currentRun(t, f)
	state = nativeConsumerState(t, f)
	entry = state.AppliedConfigurations[len(state.AppliedConfigurations)-1]
	result := state.Results[original.Material.ActionID]
	if current := product(completed); current.Running || current.Closing || current.Enabled || state.FlowNodeEnabled(node) || len(entry.PendingNodes) != 0 || entry.Effect.AppliedRevision == 0 || result.Execution != original.Ref || result.Review == nil || result.Review.Status != "PASS" {
		t.Fatal("the original PASS did not settle before the review closed", current, entry, result)
	}
	for _, pending := range completed.PendingActions {
		if pending.ReviewSeries == review.ProductReview {
			t.Fatal("the closed review was dispatched again", pending)
		}
	}
	for _, successor := range []string{"start-readiness", "development"} {
		if !slices.ContainsFunc(completed.NodeStates, func(state workflow.ExecutionNodeState) bool {
			return state.Node == successor && state.Enabled && state.Owed && state.Dispatchable
		}) {
			t.Fatalf("the enabled successor %s could not continue", successor)
		}
	}
	if len(completed.ReviewVerifications) != 1 || completed.ReviewVerifications[0].ActionID != original.Material.ActionID {
		t.Fatal("the completed review lost its original independent verification", completed.ReviewVerifications)
	}
	var checks []string
	for _, check := range review.RequiredVerificationChecks() {
		checks = append(checks, "The independent fixture checked "+check+" against the original intake and empty review report")
	}
	verification, err := f.PrepareControl(app.ControlInput{ReviewVerification: &app.ReviewVerificationInput{Digest: completed.ReviewVerifications[0].Digest, Verification: checks}})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.SubmitControl(host.Call{}, verification, nil); err != nil {
		t.Fatal(err)
	}
	next, err := consumeWorkflow(streams, f, root, original.Ref.RunID)
	if err != nil {
		t.Fatal(err)
	}
	technical := false
	for _, action := range next.Run.PendingActions {
		technical = technical || action.ReviewSeries == review.StartReadiness
	}
	if !technical {
		t.Fatal("the original workflow could not dispatch technical review", next.Run.PendingActions, err)
	}
}

// configurationReply is what a change says once it is settled.
func configurationReply(streams IO, choice workflowConfigurationChoice) (string, error) {
	var reply bytes.Buffer
	streams.Stdout = &reply
	_, err := runConfigurationChoice(streams, choice)
	return strings.TrimSpace(reply.String()), err
}

// displayConfigurationFixture shows the user the change and returns its text.
func displayConfigurationFixture(t *testing.T, streams *IO, choice workflowConfigurationChoice) string {
	t.Helper()
	caller, presentationRun := projectConfirmationFixture(t, choice.Root)
	streams.nativeCall = caller
	reply, err := configurationReply(*streams, choice)
	var pending *workflowControlFeedbackRequired
	if !errors.As(err, &pending) {
		t.Fatal("configuration did not return its original pending presentation", reply, err)
	}
	recordConfirmationProof(t, presentationRun, *caller, "configure_conversation", preparedReply(pending))
	return pending.feedback
}
