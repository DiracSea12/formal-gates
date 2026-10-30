package facade

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"

	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

func writeHostWorkerRollout(t *testing.T, home, session, parent, turn, model, effort string) string {
	t.Helper()
	path := filepath.Join(home, "sessions", "2026", "10", "22", "rollout-local-"+session+".jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	records := []map[string]any{
		{"type": "session_meta", "payload": map[string]any{"id": session, "source": map[string]any{"subagent": map[string]any{"thread_spawn": map[string]any{"parent_thread_id": parent, "agent_path": "/root/original-worker"}}}}},
		{"type": "event_msg", "payload": map[string]any{"type": "task_started", "turn_id": turn}},
		{"type": "turn_context", "payload": map[string]any{"turn_id": turn, "model": model, "effort": effort}},
		{"type": "token_usage_record", "payload": map[string]any{"thread_id": session, "turn_id": turn, "response_id": "response-" + session, "usage": map[string]any{"input_tokens": 13, "cached_input_tokens": 5, "output_tokens": 3}, "thread_token_usage": map[string]any{"input_tokens": 13, "cached_input_tokens": 5, "output_tokens": 3}}},
	}
	var data bytes.Buffer
	for _, record := range records {
		body, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		data.Write(body)
		data.WriteByte('\n')
	}
	if err := os.WriteFile(path, data.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func appendHostWorkerTask(t *testing.T, path, turn, agentPath, prompt string, ids ...string) {
	t.Helper()
	parentPath := agentPath[:strings.LastIndex(agentPath, "/")]
	text := "Message Type: NEW_TASK\nTask name: " + agentPath + "\nSender: " + parentPath + "\nPayload:\n" + prompt
	id := "native-input-" + turn
	if len(ids) != 0 {
		id = ids[0]
	}
	appendHostWorkerRecord(t, path, "response_item", map[string]any{"type": "agent_message", "id": id, "author": parentPath, "recipient": agentPath, "content": []any{map[string]any{"type": "input_text", "text": text}}, "internal_chat_message_metadata_passthrough": map[string]any{"turn_id": turn}})
}

// recordedHostWorker writes a verified persisted native source for recovery tests.
// It does not represent a callable child-creation API.
func recordedHostWorker(t *testing.T, f *Facade, material WorkerMaterial, resume, session, home string) {
	t.Helper()
	request, _, directory, original, err := f.WorkerExecutionRequest(material, resume)
	if err != nil || original != material {
		t.Fatal("recorded execution material changed", err)
	}
	var prepared map[string]any
	if err := readCheckDocument(filepath.Join(directory, "native-request.json"), &prepared); err == nil && prepared["controller"] != nil {
		request["controller"] = prepared["controller"]
	}
	thread, err := host.FindCodexThread(home, session)
	if err != nil || !thread.SourceSubagent || len(thread.Turns) == 0 {
		t.Fatal("recorded source is not an original native child", err)
	}
	turn := thread.Turns[len(thread.Turns)-1].ID
	prompt := HostWorkerDispatchPrompt(material, resume)
	appendHostWorkerTask(t, thread.Path, turn, thread.AgentPath, prompt)
	ref := host.Invocation{Provider: host.Codex, Transcript: thread.Path, Session: thread.ID, Parent: thread.ParentThreadID, Turn: turn, InputDigest: fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(prompt)))}
	if resume != "" && len(thread.Turns) > 1 {
		ref.AfterTurn = thread.Turns[len(thread.Turns)-2].ID
	}
	request["host"] = ref
	issued, err := readWorkerMaterial(material)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.verifyHostWorker(request, issued); err != nil {
		t.Fatal("recorded child violates actual parent/model/turn binding", err)
	}
	body, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "native-request.json"), body, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestHostWorkerClaimCompetitionRetainsWinningOriginalSource(t *testing.T) {
	requireEndToEnd(t)
	const parent = "11111111-1111-4111-8111-111111111111"
	f, root, material := hostWorkerFacade(t, parent)
	nativeHome := t.TempDir()
	hostWorkerClaimCompetition(t, f, root, material, nativeHome, parent)
}

func hostWorkerFacade(t *testing.T, parent string) (*Facade, string, WorkerMaterial) {
	t.Helper()
	isolatedHome := t.TempDir()
	t.Setenv("HOME", isolatedHome)
	t.Setenv("USERPROFILE", isolatedHome)
	f, root := workerMaterialHostFacade(t, "codex", OwnerBinding{Session: parent})
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := settings.EditConfiguration(root, home, "project", run.Configuration.Name, nil, func(c *settings.Configuration) error {
		c.Execution = map[string]settings.ExecutionChoice{"product-review": {Provider: "codex", Model: "worker-model", ReasoningEffort: "high"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	run, err = f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	var material WorkerMaterial
	for _, value := range run.WorkerMaterials {
		material = value
	}
	if material.Path == "" {
		t.Fatal("no original product worker")
	}
	return f, root, material
}

func hostWorkerClaimCompetition(t *testing.T, f *Facade, root string, material WorkerMaterial, nativeHome, parent string) {
	t.Helper()
	for _, test := range []struct{ name, session, parent, model, effort string }{
		{"different-parent", "66666666-6666-4666-8666-666666666666", "99999999-9999-4999-8999-999999999999", "worker-model", "high"},
		{"different-model", "77777777-7777-4777-8777-777777777777", parent, "other-model", "high"},
		{"different-effort", "88888888-8888-4888-8888-888888888888", parent, "worker-model", "low"},
	} {
		t.Run(test.name, func(t *testing.T) {
			writeHostWorkerRollout(t, nativeHome, test.session, test.parent, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", test.model, test.effort)
			if _, err := f.ClaimHostWorker(material, "", test.session, nativeHome, ""); err == nil {
				t.Fatal("unrelated native facts claimed original work")
			}
			if _, err := os.Stat(filepath.Join(WorkerExecutionDirectory(material, ""), "native-request.json")); !os.IsNotExist(err) {
				t.Fatal("rejected child persisted an invocation", err)
			}
		})
	}
	oldChild := "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	oldTurn := "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	oldPath := writeHostWorkerRollout(t, nativeHome, oldChild, parent, oldTurn, "worker-model", "high")
	oldData, err := os.ReadFile(oldPath)
	if err != nil {
		t.Fatal(err)
	}
	newline := bytes.IndexByte(oldData, '\n') + 1
	prefix, _ := json.Marshal(map[string]any{"type": "session_meta", "payload": map[string]any{"id": parent, "source": "vscode"}})
	withHistory := append(append(append([]byte{}, oldData[:newline]...), append(prefix, '\n')...), oldData[newline:]...)
	if err := os.WriteFile(oldPath, withHistory, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.ClaimHostWorker(material, "", oldChild, nativeHome, ""); err == nil {
		t.Fatal("forked parent history became a fresh worker")
	}
	oldPath = writeHostWorkerRollout(t, nativeHome, oldChild, parent, oldTurn, "worker-model", "high")
	appendHostWorkerRecord(t, oldPath, "event_msg", map[string]any{"type": "task_complete", "turn_id": oldTurn})
	appendHostWorkerRecord(t, oldPath, "event_msg", map[string]any{"type": "task_started", "turn_id": "dddddddd-dddd-4ddd-8ddd-dddddddddddd"})
	appendHostWorkerRecord(t, oldPath, "turn_context", map[string]any{"turn_id": "dddddddd-dddd-4ddd-8ddd-dddddddddddd", "model": "worker-model", "effort": "high"})
	if _, err := f.ClaimHostWorker(material, "", oldChild, nativeHome, ""); err == nil {
		t.Fatal("previous unrelated local work became a fresh worker")
	}
	children := []string{"22222222-2222-4222-8222-222222222222", "33333333-3333-4333-8333-333333333333"}
	turns := []string{"44444444-4444-4444-8444-444444444444", "55555555-5555-4555-8555-555555555555"}
	paths := make([]string, 2)
	for i := range children {
		paths[i] = writeHostWorkerRollout(t, nativeHome, children[i], parent, turns[i], "worker-model", "high")
	}
	for _, session := range children {
		if _, err := f.ClaimHostWorker(material, "", session, nativeHome, ""); err == nil || !strings.Contains(err.Error(), "HOST_SUBAGENT_UNAVAILABLE") {
			t.Fatal("unissued child claim bypassed missing program capability", err)
		}
	}
	if _, err := os.Stat(filepath.Join(WorkerExecutionDirectory(material, ""), "native-request.json")); !os.IsNotExist(err) {
		t.Fatal("refused claims wrote execution ownership", err)
	}
	recordedHostWorker(t, f, material, "", children[0], nativeHome)
	start := make(chan struct{})
	type claim struct {
		session, directory string
		err                error
	}
	results := make(chan claim, 2)
	var group sync.WaitGroup
	for _, session := range children {
		group.Add(1)
		go func(session string) {
			defer group.Done()
			<-start
			directory, err := f.ClaimHostWorker(material, "", session, nativeHome, "")
			results <- claim{session, directory, err}
		}(session)
	}
	close(start)
	group.Wait()
	close(results)
	var winner claim
	failed := 0
	for result := range results {
		if result.err == nil {
			if winner.session != "" {
				t.Fatal("two children claimed one original action")
			}
			winner = result
		} else {
			failed++
		}
	}
	if winner.session == "" || failed != 1 {
		t.Fatalf("claim competition did not preserve one execution: winner=%+v failed=%d", winner, failed)
	}
	original, err := os.ReadFile(filepath.Join(winner.directory, "native-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	issued, err := readWorkerMaterial(material)
	if err != nil {
		t.Fatal(err)
	}
	prompt, tools, err := harness.HostWorkerPromptAndToolSchemas(winner.directory)
	if err != nil || prompt != issued.Prompt || len(tools) == 0 {
		t.Fatal("claim did not publish the original signed prompt and managed tools", err)
	}
	var originalRequest map[string]any
	if err := json.Unmarshal(original, &originalRequest); err != nil || originalRequest["prompt"] != prompt {
		t.Fatal("claimed prompt differs from its original native request", err)
	}
	for _, session := range children {
		if session != winner.session {
			if _, err := f.ClaimHostWorker(material, "", session, nativeHome, ""); err == nil {
				t.Fatal("different child replaced original winner")
			}
		}
	}
	after, err := os.ReadFile(filepath.Join(winner.directory, "native-request.json"))
	if err != nil || !bytes.Equal(original, after) {
		t.Fatal("loser changed winning original request", err)
	}
	var pointer struct {
		Job string `json:"job"`
	}
	pointerPath := filepath.Join(root, ".gates", "host-workers", winner.session+".json")
	data, err := os.ReadFile(pointerPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &pointer); err != nil || pointer.Job != winner.directory {
		t.Fatal("hook reference does not locate original job", err)
	}
	if _, err := harness.InvokeHostWorkerTool(winner.directory, "workspace", winner.session, json.RawMessage(`{"action":"requirement"}`), harness.ExecutionServices{Admit: AdmitExecution}); err != nil {
		t.Fatal("initial published requirement read", err)
	}
	reopened, err := Open(root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	if directory, err := reopened.ClaimHostWorker(material, "", winner.session, nativeHome, ""); err != nil || directory != winner.directory {
		t.Fatal("same-child recovery did not reuse original execution", directory, err)
	}
	if after, err := os.ReadFile(filepath.Join(winner.directory, "native-request.json")); err != nil || !bytes.Equal(original, after) {
		t.Fatal("same-child recovery changed the original request bytes bound to published facts", err)
	}
	if repeatedPrompt, repeatedTools, err := harness.HostWorkerPromptAndToolSchemas(winner.directory); err != nil || repeatedPrompt != prompt || !reflect.DeepEqual(repeatedTools, tools) {
		t.Fatal("same-child recovery changed the original prompt or tools", err)
	}
	if _, err := harness.InvokeHostWorkerTool(winner.directory, "workspace", winner.session, json.RawMessage(`{"action":"requirement"}`), harness.ExecutionServices{Admit: AdmitExecution}); err != nil {
		t.Fatal("same-child recovery invalidated the original published facts", err)
	}
	if _, err := harness.InvokeHostWorkerTool(winner.directory, "submit", winner.session, json.RawMessage(`{"findings":[]}`), harness.ExecutionServices{Admit: AdmitExecution}); err != nil {
		t.Fatal(err)
	}
	var winningPath, winningTurn string
	for i, session := range children {
		if session == winner.session {
			winningPath, winningTurn = paths[i], turns[i]
		}
	}
	file, err := os.OpenFile(winningPath, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	complete, _ := json.Marshal(map[string]any{"type": "event_msg", "payload": map[string]any{"type": "task_complete", "turn_id": winningTurn}})
	if _, err := file.Write(append(complete, '\n')); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if err := reopened.ObserveWorkerStart(material, winner.directory, reopened.HostWorkerStartEvidence); err != nil {
		t.Fatal(err)
	}
	source, err := harness.HostWorkerResultSource(winner.directory)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		acceptance, _, err := reopened.SubmitWorkerResult(WorkerResultEventID(material, ""), material, winner.directory, source, harness.NativeWorkerResultEvidence)
		if err != nil {
			t.Fatal(err)
		}
		if acceptance.Status != "ACCEPTED" && acceptance.Status != "DUPLICATE" && acceptance.Status != protocol.StatusCostPending {
			t.Fatalf("original host result not admitted: %+v", acceptance)
		}
	}
	for _, name := range []string{"owner", "process.json", "exit.json", "identity.json", "native-source.json"} {
		if _, err := os.Stat(filepath.Join(winner.directory, name)); !os.IsNotExist(err) {
			t.Fatal("host execution fabricated independent source", name, err)
		}
	}
	resolved := CostSourceBridge(root, f.runID, harness.NativeResultEvidence)(protocol.CostSourceRef{RunID: f.runID, ActionID: material.ActionID, Provider: "codex"})
	if resolved.State != protocol.CostSourceReady || resolved.Usage.InputCacheHitTokens != 5 || resolved.Usage.InputCacheMissTokens != 8 || resolved.Usage.OutputTokens != 3 {
		t.Fatalf("actual child metering changed: %+v", resolved)
	}
}

func appendHostWorkerRecord(t *testing.T, path, kind string, payload any) {
	t.Helper()
	body, err := json.Marshal(map[string]any{"type": kind, "payload": payload})
	if err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = file.Write(append(body, '\n'))
	closeErr := file.Close()
	if err != nil || closeErr != nil {
		t.Fatal(err, closeErr)
	}
}

func TestHostWorkerRecordedControllerPreservesEmptyOwnerAndCLIInlineArguments(t *testing.T) {
	requireEndToEnd(t)
	f, _, material := hostWorkerFacade(t, "")
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	nativeHome := run.Settings.Values.Native["codexConfigRoot"]
	const parent = "aaaaaaaa-1111-4111-8111-aaaaaaaaaaaa"
	const child = "bbbbbbbb-2222-4222-8222-bbbbbbbbbbbb"
	const controllerTurn = "cccccccc-3333-4333-8333-cccccccccccc"
	const childTurn = "dddddddd-4444-4444-8444-dddddddddddd"
	controllerPath := writeHostWorkerRollout(t, nativeHome, parent, "eeeeeeee-5555-4555-8555-eeeeeeeeeeee", controllerTurn, "controller-model", "medium")
	body, err := os.ReadFile(controllerPath)
	if err != nil {
		t.Fatal(err)
	}
	end := bytes.IndexByte(body, '\n')
	rootMeta, _ := json.Marshal(map[string]any{"type": "session_meta", "payload": map[string]any{"id": parent, "source": "vscode"}})
	if err := os.WriteFile(controllerPath, append(append(rootMeta, '\n'), body[end+1:]...), 0600); err != nil {
		t.Fatal(err)
	}
	request, _, directory, _, err := f.WorkerExecutionRequest(material, "")
	if err != nil {
		t.Fatal(err)
	}
	controller := host.Invocation{Transcript: controllerPath, Session: parent, Turn: controllerTurn}
	if _, _, err := controller.Observe(); err != nil {
		t.Fatal(err)
	}
	request["controller"] = controller
	prepared, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "native-request.json"), prepared, 0600); err != nil {
		t.Fatal(err)
	}
	childPath := writeHostWorkerRollout(t, nativeHome, child, parent, childTurn, "worker-model", "high")
	opened, stable, err := OpenWorkerMaterial(material.Path)
	if err != nil || stable != material || opened.runID != f.runID {
		t.Fatal("stable original material lost scope", stable, err)
	}
	recordedHostWorker(t, opened, stable, "", child, nativeHome)
	directory, err = opened.ClaimHostWorker(stable, "", child, nativeHome, "")
	if err != nil {
		t.Fatal(err)
	}
	message := "first \"quoted\" line\nsecond 'single' | pipe"
	arguments, _ := json.Marshal(map[string]any{"findings": []any{}, "message": message})
	name := "formal-gates"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	sourceRoot, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	mainSource, err := os.ReadFile(filepath.Join(sourceRoot, "cmd", "formal-gates", "main.go"))
	if err != nil {
		t.Fatal(err)
	}
	// The fixture registry is synthetic; retain the real CLI entrypoint and its
	// native services while using the same fixture admission as this process.
	importLine := []byte("\t\"formal-gates/internal/validate\"\n")
	resolverLine := []byte("\tfacade.ResolveInstallation = validate.ResolveRunInstallation\n")
	if bytes.Count(mainSource, importLine) != 1 || bytes.Count(mainSource, resolverLine) != 1 {
		t.Fatal("production CLI assembly changed")
	}
	mainSource = bytes.Replace(mainSource, importLine, nil, 1)
	mainSource = bytes.Replace(mainSource, resolverLine, nil, 1)
	buildRoot := t.TempDir()
	mainPath := filepath.Join(buildRoot, "main.go")
	if err := os.WriteFile(mainPath, mainSource, 0600); err != nil {
		t.Fatal(err)
	}
	virtual := filepath.Join(sourceRoot, "cmd", "formal-gates", "worker-cli.go")
	overlay, err := json.Marshal(map[string]any{"Replace": map[string]string{virtual: mainPath}})
	if err != nil {
		t.Fatal(err)
	}
	overlayPath := filepath.Join(buildRoot, "overlay.json")
	if err := os.WriteFile(overlayPath, overlay, 0600); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(buildRoot, name)
	build := exec.Command("go", "build", "-overlay", overlayPath, "-o", binary, virtual)
	build.Dir = sourceRoot
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("CLI fixture build failed: %v %s", err, output)
	}
	command := exec.Command(binary, "workflow", "worker", "--material", material.Path, "--operation", "submit", "--arguments", string(arguments))
	command.Env = append(os.Environ(), "CODEX_THREAD_ID="+child, "CODEX_HOME="+nativeHome)
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("actual CLI inline request failed: %v %s", err, output)
	}
	lines := bytes.Split(bytes.TrimSpace(readWorkerFile(t, filepath.Join(directory, "native-tool-calls.jsonl"))), []byte("\n"))
	if len(lines) != 1 {
		t.Fatalf("CLI emitted %d native tool calls, want one", len(lines))
	}
	var call struct {
		Request struct {
			Method string `json:"method"`
			Params struct {
				Operation string          `json:"operation"`
				Session   string          `json:"session"`
				Arguments json.RawMessage `json:"arguments"`
			} `json:"params"`
		} `json:"request"`
	}
	if err := json.Unmarshal(lines[0], &call); err != nil || call.Request.Method != "workflow/worker" || call.Request.Params.Operation != "submit" || call.Request.Params.Session != child || !bytes.Equal(call.Request.Params.Arguments, arguments) {
		t.Fatalf("CLI changed the original native operation or arguments: %+v %v", call.Request, err)
	}
	appendHostWorkerRecord(t, childPath, "event_msg", map[string]any{"type": "task_complete", "turn_id": childTurn})
	if err := opened.ObserveWorkerStart(material, directory, opened.HostWorkerStartEvidence); err != nil {
		t.Fatal(err)
	}
	source, err := harness.HostWorkerResultSource(directory)
	if err != nil {
		t.Fatal(err)
	}
	evidence, err := harness.NativeWorkerResultEvidence("codex", directory, source)
	if err != nil {
		t.Fatal(err)
	}
	var actual struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(evidence.Answer, &actual); err != nil || actual.Message != message {
		t.Fatalf("CLI changed original quotes/newline: %q %v", actual.Message, err)
	}
	state, err := opened.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if state.State.OwnerSession != "" {
		t.Fatal("current controller rewrote historical owner scope")
	}
	originalRequest := readWorkerFile(t, filepath.Join(directory, "native-request.json"))
	if !bytes.Contains(originalRequest, []byte(`"controller"`)) {
		t.Fatal("prepared original controller was not retained")
	}
	var original struct {
		Controller host.Invocation `json:"controller"`
		Host       host.Invocation `json:"host"`
	}
	if err := json.Unmarshal(originalRequest, &original); err != nil || original.Controller != controller || original.Host.Session != child || original.Host.Parent != parent || original.Host.Turn != childTurn {
		t.Fatalf("native controller or child binding changed: %+v %v", original, err)
	}
}

func TestHostWorkerInterruptionUsesOriginalRecoveryAndIdentity(t *testing.T) {
	requireEndToEnd(t)
	const parent = "11111111-aaaa-4111-8111-111111111111"
	const child = "22222222-bbbb-4222-8222-222222222222"
	const firstTurn = "33333333-cccc-4333-8333-333333333333"
	const resumedTurn = "44444444-dddd-4444-8444-444444444444"
	const otherParent = "55555555-eeee-4555-8555-555555555555"
	f, root, material := hostWorkerFacade(t, parent)
	_, otherMetadata := writeCodexController(t, f, otherParent, "other-parent-turn")
	home := t.TempDir()
	path := writeHostWorkerRollout(t, home, child, parent, firstTurn, "worker-model", "high")
	recordedHostWorker(t, f, material, "", child, home)
	if _, err := f.ClaimHostWorker(material, "", child, home, ""); err != nil {
		t.Fatal(err)
	}
	if observed, err := f.PrepareHostWorker(material, "", parent, nil); err != nil || observed.Identity != child || observed.Operation != "" {
		t.Fatal("existing Codex reservation lost its original source on reentry", observed, err)
	}
	appendHostWorkerRecord(t, path, "event_msg", map[string]any{"type": "turn_aborted", "turn_id": firstTurn, "reason": "interrupted"})
	run, err := f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	position := askPosition(t, run, protocol.ControlRecovery)
	candidate, err := f.PrepareControl(ControlInput{Ask: position, Choice: "resume", Reason: "Continue the original interrupted native child"})
	if err != nil {
		t.Fatal(err)
	}
	_, run, err = submitControlWithHost(t, f, candidate)
	if err != nil {
		t.Fatal(err)
	}
	var resume string
	for _, intent := range run.AdapterIntents {
		if intent.Resume != nil && intent.Resume.Identity == child {
			resume = intent.ActionID
		}
	}
	if resume == "" {
		t.Fatal("original recovery did not issue same-child resume")
	}
	message, err := f.QueueWorkerMessage(1, "Original supplementary text")
	if err != nil {
		t.Fatal(err)
	}
	inFlight, err := f.QueueWorkerMessage(1, "Original in-flight text")
	if err != nil {
		t.Fatal(err)
	}
	claimedMessage, err := f.engine.ClaimTaskMessage(material.ActionID, material.AttemptID, child, protocol.Observation{}, false, inFlight.ID)
	if err != nil || claimedMessage == nil || claimedMessage.Status != "SENDING" {
		t.Fatal("original native delivery was not claimed", err)
	}
	statePath := filepath.Join(root, EngineNamespace, f.runID, "state.json")
	before, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.PrepareHostWorker(material, resume, otherParent, otherMetadata); err == nil || !strings.Contains(err.Error(), "original native child cannot be continued") {
		t.Fatal("another conversation replaced the original signed resume", err)
	}
	after, err := os.ReadFile(statePath)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("unavailable continuation changed the original decision or pending message", err)
	}
	snapshot, err := f.engine.Load()
	if err != nil || snapshot.State.TaskMessages[message.ID] != message || snapshot.State.TaskMessages[inFlight.ID] != *claimedMessage {
		t.Fatal("original pending or in-flight message was lost or falsely acknowledged", err)
	}
	claimedMessage.Status = "ACCEPTED"
	if err := f.engine.RecordTaskMessage(*claimedMessage, protocol.Observation{}); err != nil {
		t.Fatal("original in-flight acknowledgement no longer belongs to its native source", err)
	}
	appendHostWorkerRecord(t, path, "event_msg", map[string]any{"type": "task_started", "turn_id": resumedTurn})
	appendHostWorkerRecord(t, path, "turn_context", map[string]any{"turn_id": resumedTurn, "model": "worker-model", "effort": "high"})
	_, _, directory, ref, err := f.WorkerExecutionRequest(material, resume)
	if err != nil {
		t.Fatal(err)
	}
	recordedHostWorker(t, f, ref, resume, child, home)
	claimed, err := f.ClaimHostWorker(ref, resume, child, home, "")
	if err != nil || claimed != directory {
		t.Fatal("same-child resume changed source", claimed, err)
	}
	selected, selectedTurn, err := f.HostWorkerExecution(ref, child, false)
	if err != nil || selected != directory || selectedTurn.ID != resumedTurn {
		t.Fatal("normal tools did not select original signed resume", selected, selectedTurn, err)
	}
	if _, err := harness.InvokeHostWorkerTool(directory, "submit", child, json.RawMessage(`{"findings":[]}`), harness.ExecutionServices{Admit: AdmitExecution}); err != nil {
		t.Fatal(err)
	}
	appendHostWorkerRecord(t, path, "event_msg", map[string]any{"type": "task_complete", "turn_id": resumedTurn})
	if observed, err := f.PrepareHostWorker(ref, resume, otherParent, otherMetadata); err != nil || observed.Identity != child || observed.Operation != "" {
		t.Fatal("another conversation could not observe the completed original resume", err)
	}
	if completed, err := f.ProjectHostWorker(ref, resume); err != nil || completed.Identity != child || completed.State != "completed" {
		t.Fatal("completed original result lost its native observation path", err)
	}
	if _, err := f.Drive(); err != nil {
		t.Fatal("normal reentry could not observe original/resumed sources", err)
	}
	reader, err := Open(root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	if err := reader.ObserveWorkerStart(ref, directory, reader.HostWorkerStartEvidence); err != nil {
		t.Fatal(err)
	}
	source, err := harness.HostWorkerResultSource(directory)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := reader.SubmitWorkerResult(WorkerResultEventID(ref, resume), ref, directory, source, harness.NativeWorkerResultEvidence); err != nil {
		t.Fatal(err)
	}
}

func TestHostWorkerTerminationRequiresNativeTerminalFact(t *testing.T) {
	requireEndToEnd(t)
	const parent = "11111111-aaaa-4111-8111-111111111111"
	const child = "22222222-bbbb-4222-8222-222222222222"
	const turn = "33333333-cccc-4333-8333-333333333333"
	f, _, material := hostWorkerFacade(t, parent)
	home := t.TempDir()
	path := writeHostWorkerRollout(t, home, child, parent, turn, "worker-model", "high")
	recordedHostWorker(t, f, material, "", child, home)
	if _, err := f.ClaimHostWorker(material, "", child, home, ""); err != nil {
		t.Fatal(err)
	}
	request, err := f.PrepareControl(ControlInput{Request: protocol.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	_, run, err := submitControlWithHost(t, f, request)
	if err != nil {
		t.Fatal(err)
	}
	decision, err := f.PrepareControl(ControlInput{Ask: askPosition(t, run, protocol.ControlAbort), Choice: "abort", Reason: "Stop original native child"})
	if err != nil {
		t.Fatal(err)
	}
	_, run, err = submitControlWithHost(t, f, decision)
	if err != nil {
		t.Fatal(err)
	}
	var termination protocol.HostActionIntent
	for _, intent := range run.AdapterIntents {
		if intent.Terminate != nil {
			termination = intent
		}
	}
	if termination.ActionID == "" {
		t.Fatal("abort did not issue original termination")
	}
	if handled, stopped, err := f.HostWorkerTermination(termination); err != nil || !handled || stopped {
		t.Fatal("running native child was treated as stopped", handled, stopped, err)
	}
	appendHostWorkerRecord(t, path, "event_msg", map[string]any{"type": "turn_aborted", "turn_id": turn, "reason": "interrupted"})
	if handled, stopped, err := f.HostWorkerTermination(termination); err != nil || !handled || !stopped {
		t.Fatal("actual native stop was not admitted", handled, stopped, err)
	}
	snap, err := f.engine.Load()
	if err != nil || snap.State.HostActionReceipts[termination.ActionID].Status != protocol.HostActionStatusExecuted {
		t.Fatal("actual stop did not follow original termination admission", err)
	}
	run, err = f.Drive()
	if err != nil || run.Status != "ABORTED" {
		t.Fatal("native termination did not finish original abort", run.Status, err)
	}
}

func TestHostWorkerMaterialKeepsParallelTaskAfterPeerCompletion(t *testing.T) {
	requireEndToEnd(t)
	isolated := t.TempDir()
	t.Setenv("HOME", isolated)
	t.Setenv("USERPROFILE", isolated)
	plan := commandPlan()
	independent := commandPlan().Batches[0]
	independent.ID, independent.Artifacts = "independent", []string{"independent.go"}
	independent.Subtasks = []protocol.DevelopmentSubtask{{ID: "utility", Description: "Deliver the independent utility"}}
	plan.Batches = append(plan.Batches, independent)
	d := nativeMasterDriver(t)
	passPreDevelopmentReviews(t, d, plan)
	d.control(protocol.ControlConfirmTopology, "no-split", protocol.ReviewDecisionPayload{Topology: &protocol.TopologyDecision{Decision: "no-split", Note: "Independent command and utility"}})
	d.confirmRoute(routeDecisionForGates([]string{"quality"}))
	d.drive()
	first, input := planBatchAction(d, "command")
	second, _ := planBatchAction(d, "independent")
	firstRef, secondRef := d.run.WorkerMaterials[first], d.run.WorkerMaterials[second]
	if firstRef.Path == secondRef.Path || firstRef.ActionID == secondRef.ActionID {
		t.Fatal("parallel tasks did not retain distinct original materials")
	}
	if err := os.WriteFile(filepath.Join(input.Workspace.Path, "app.go"), []byte("package main\nfunc main() { println(\"ready\") }\n"), 0600); err != nil {
		t.Fatal(err)
	}
	d.business(first, protocol.ValidationResult{Binding: input.Binding, Status: "PASS", Development: batchEvidence(input)})
	d.drive()
	reader, ref, err := OpenWorkerMaterial(secondRef.Path)
	if err != nil || ref != secondRef {
		t.Fatal("peer completion changed the late original material", ref, err)
	}
	request, _, _, original, err := reader.WorkerExecutionRequest(ref, "")
	if err != nil || original != secondRef {
		t.Fatal("late worker did not retain its exact issued task", original, err)
	}
	var binding struct {
		Engine struct {
			WorkerMaterial WorkerMaterial `json:"workerMaterial"`
		} `json:"engine"`
	}
	body, _ := json.Marshal(request)
	if err := json.Unmarshal(body, &binding); err != nil || binding.Engine.WorkerMaterial != secondRef {
		t.Fatal("stable path selected another parallel task", err)
	}
}

func TestHostWorkerContinuesAcceptedPreparationInOriginalChild(t *testing.T) {
	requireEndToEnd(t)
	originalVerifier := NativeSourceVerifier
	NativeSourceVerifier = func(provider, directory string, source map[string]any) ([]byte, string, string, error) {
		if source["source"] == "host" {
			return harness.NativeResultEvidence(provider, directory, source)
		}
		return originalVerifier(provider, directory, source)
	}
	t.Cleanup(func() { NativeSourceVerifier = originalVerifier })
	const parent = "11111111-1111-4111-8111-111111111111"
	const child = "22222222-2222-4222-8222-222222222222"
	const first = "33333333-3333-4333-8333-333333333333"
	const next = "44444444-4444-4444-8444-444444444444"
	f, root, product := hostWorkerFacade(t, parent)
	original, err := readWorkerMaterial(product)
	if err != nil {
		t.Fatal(err)
	}
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	d := &validationDriver{t: t, f: f, run: run, revision: original.Input.RequirementDocument.ContentDigest, provider: "codex", git: vcs.New(root, nil)}
	plan := commandPlan()
	commands := []string{}
	for i := range plan.Batches[0].Checks {
		check := &plan.Batches[0].Checks[i]
		commands = append(commands, check.Command)
		check.Goal = check.Command
		check.Command = ""
	}
	passPreDevelopmentReviews(t, d, plan)
	d.control(protocol.ControlConfirmTopology, "no-split", protocol.ReviewDecisionPayload{Topology: &protocol.TopologyDecision{Decision: "no-split", Note: "one command"}})
	d.confirmRoute(routeDecisionForGates(nil))
	d.drive()
	action, _ := d.action("engine.development.batch.v6")
	material := d.run.WorkerMaterials[action]
	home := d.run.Settings.Values.Native["codexConfigRoot"]
	parentPath := writeHostWorkerRollout(t, home, parent, "88888888-8888-4888-8888-888888888888", "99999999-9999-4999-8999-999999999999", "controller-model", "high")
	appendHostWorkerRecord(t, parentPath, "response_item", map[string]any{"type": "custom_tool_call", "id": "ctc-parent", "call_id": "call-parent", "name": "exec", "input": "original driver cell", "internal_chat_message_metadata_passthrough": map[string]any{"turn_id": "99999999-9999-4999-8999-999999999999"}})
	value, err := readWorkerMaterial(material)
	if err != nil {
		t.Fatal(err)
	}
	choice := value.Input.Execution
	model, effort := choice.Model, choice.ReasoningEffort
	if model == "" {
		model = "worker-model"
	}
	if effort == "" {
		effort = "high"
	}
	path := writeHostWorkerRollout(t, home, child, parent, first, model, effort)
	if _, err := f.ProjectHostWorker(material, ""); !strings.Contains(fmt.Sprint(err), "HOST_SUBAGENT_UNAVAILABLE") {
		t.Fatal("unbound work was not blocked by missing native dispatch capability", err)
	}
	if _, err := os.Stat(filepath.Join(WorkerExecutionDirectory(material, ""), "native-request.json")); !os.IsNotExist(err) {
		t.Fatal("capability failure prepared a new native request", err)
	}
	recordedHostWorker(t, f, material, "", child, home)
	directory, err := f.ClaimHostWorker(material, "", child, home, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := harness.InvokeHostWorkerTool(directory, "submit", child, func() json.RawMessage {
		data, _ := json.Marshal(map[string]any{"summary": "Prepared checks", "commands": commands, "remainingWork": "Implement the command"})
		return data
	}(), harness.ExecutionServices{Admit: AdmitExecution}); err != nil {
		t.Fatal(err)
	}
	appendHostWorkerRecord(t, path, "event_msg", map[string]any{"type": "task_complete", "turn_id": first})
	if err := f.ObserveWorkerStart(material, directory, f.HostWorkerStartEvidence); err != nil {
		t.Fatal(err)
	}
	source, err := harness.HostWorkerResultSource(directory)
	if err != nil {
		t.Fatal(err)
	}
	accepted, _, err := f.SubmitWorkerResult(WorkerResultEventID(material, ""), material, directory, source, harness.NativeWorkerResultEvidence)
	if err != nil || accepted.Status != "ACCEPTED" {
		snap, _ := f.engine.Load()
		t.Logf("rejection: %+v", snap.State.RejectedResults[material.ActionID])
		t.Fatal(accepted, err, CostSourceBridge(root, f.runID, harness.NativeResultEvidence)(protocol.CostSourceRef{RunID: f.runID, ActionID: material.ActionID, Provider: "codex"}))
	}
	_, _, nextDirectory, current, err := f.WorkerExecutionRequest(material, "")
	if err != nil {
		t.Fatal(err)
	}
	if current == material || current.ActionID != material.ActionID || current.AttemptID != material.AttemptID {
		t.Fatal("normal preparation changed action/attempt or did not advance")
	}
	if _, err := f.ClaimHostWorker(current, "", child, home, ""); err == nil {
		t.Fatal("accepted prior turn was reused as another invocation")
	}
	const other = "55555555-5555-4555-8555-555555555555"
	writeHostWorkerRollout(t, home, other, parent, "66666666-6666-4666-8666-666666666666", model, effort)
	if _, err := f.ClaimHostWorker(current, "", other, home, ""); err == nil {
		t.Fatal("another child claimed a continuation")
	}
	identity, err := f.HostWorkerContinuation(current)
	if err != nil || identity != child {
		t.Fatal("continuation projection lost original identity", identity, err)
	}

	staleRequest, _, _, staleMaterial, err := f.WorkerExecutionRequest(current, "")
	if err != nil || staleRequest["host"] != nil || staleMaterial != current {
		t.Fatal("projection fixture must begin before the current claim", staleRequest, staleMaterial, err)
	}
	if _, err := f.ProjectHostWorker(current, ""); err == nil || !strings.Contains(err.Error(), "HOST_SUBAGENT_UNAVAILABLE") {
		t.Fatal("new continuation was delegated without a native program API", err)
	}
	reserved, err := f.PrepareHostWorker(current, "", parent, nil)
	if err != nil || reserved.Identity != child || reserved.Operation != "start" {
		t.Fatal("continuation did not retain the original child", reserved, err)
	}
	continuedRef, err := hostInvocation(reserved.Request)
	if err != nil || continuedRef.AfterTurn != first || continuedRef.Turn != "" {
		t.Fatal("continuation lost its original turn boundary", continuedRef, err)
	}
	input, _ := json.Marshal(map[string]any{"target": "/root/original-worker", "message": HostWorkerDispatchPrompt(current, "")})
	report := HostWorkerDispatchError{Material: current, AfterTurn: first, Operation: "followup_task", Input: input, Error: "original followup error"}
	metadata := json.RawMessage(`{"itemId":"ctc-parent","callId":"exec-native-report","x-codex-turn-metadata":{"thread_id":"` + parent + `","turn_id":"99999999-9999-4999-8999-999999999999"}}`)
	beforeError, err := os.ReadFile(filepath.Join(root, EngineNamespace, f.runID, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := f.RecordHostWorkerDispatchError(root, report, metadata); err != nil {
			t.Fatal("actual continuation error was not retained", err)
		}
	}
	if afterError, err := os.ReadFile(filepath.Join(root, EngineNamespace, f.runID, "state.json")); err != nil || !bytes.Equal(beforeError, afterError) {
		t.Fatal("unknown followup error changed state or business budget", err)
	}
	reader, err := Open(root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	if pending, err := reader.ProjectHostWorker(current, ""); err == nil || !strings.Contains(err.Error(), report.Error) || pending.Identity != child || pending.State != "pending" {
		t.Fatal("followup error obscured its original child/boundary", pending, err)
	}
	appendHostWorkerRecord(t, path, "event_msg", map[string]any{"type": "task_started", "turn_id": next})
	appendHostWorkerRecord(t, path, "turn_context", map[string]any{"turn_id": next, "model": model, "effort": effort})
	appendHostWorkerTask(t, path, next, "/root/original-worker", HostWorkerDispatchPrompt(current, ""))
	if late, err := reader.ProjectHostWorker(current, ""); err != nil || late.Identity != child || late.State != "running" {
		t.Fatal("late actual turn did not take precedence over unknown error", late, err)
	}
	var waits sync.WaitGroup
	startProjection := make(chan struct{})
	failures := make(chan error, 5)
	for range 4 {
		waits.Add(1)
		go func() {
			defer waits.Done()
			<-startProjection
			projection, err := f.ProjectHostWorker(staleMaterial, "")
			if err == nil && (projection.Material != current || projection.Identity != child || projection.State != "" && projection.State != "running") {
				err = fmt.Errorf("concurrent host projection changed original invocation: %+v", projection)
			}
			failures <- err
		}()
	}
	waits.Add(1)
	go func() {
		defer waits.Done()
		<-startProjection
		claimed, err := f.ClaimHostWorker(current, "", child, home, "")
		if err == nil && claimed != nextDirectory {
			err = fmt.Errorf("claim changed original job: %s", claimed)
		}
		failures <- err
	}()
	close(startProjection)
	waits.Wait()
	close(failures)
	for err := range failures {
		if err != nil {
			t.Fatal(err)
		}
	}
	claimed := nextDirectory
	for _, observer := range []string{"current", "reopened"} {
		reader := f
		if observer == "reopened" {
			reader, err = Open(root, f.runID)
			if err != nil {
				t.Fatal(err)
			}
		}
		projection, err := reader.ProjectHostWorker(staleMaterial, "")
		if err != nil || projection.Material != current || projection.Identity != child || projection.State != "running" {
			t.Fatalf("%s projection after concurrent claim lost its original invocation: %+v err=%v", observer, projection, err)
		}
		identity, err := reader.HostWorkerContinuation(current)
		if err != nil || identity != child {
			t.Fatalf("%s observation after claim lost its original child: identity=%q err=%v", observer, identity, err)
		}
		for range 16 {
			selected, err := reader.HostWorkerMaterial(child)
			if err != nil || selected != current {
				t.Fatalf("%s automatic selection lost the current continuation: material=%+v err=%v", observer, selected, err)
			}
			directory, turn, err := reader.HostWorkerExecution(selected, child, false)
			if err != nil || directory != nextDirectory || turn.ID != next {
				t.Fatal("automatic selection did not locate the current execution", directory, turn, err)
			}
		}
	}
	selected, turn, err := f.HostWorkerExecution(current, child, false)
	if err != nil || selected != nextDirectory || turn.ID != next {
		t.Fatal("tools did not bind current invocation", selected, turn, err)
	}
	if repeated, err := f.ClaimHostWorker(current, "", child, home, ""); err != nil || repeated != claimed {
		t.Fatal("duplicate current claim changed invocation", repeated, err)
	}
	if _, err := harness.InvokeHostWorkerTool(claimed, "submit", child, json.RawMessage(`{"summary":"Continued implementation","remainingWork":"Complete the command"}`), harness.ExecutionServices{Admit: AdmitExecution}); err != nil {
		t.Fatal(err)
	}
	appendHostWorkerRecord(t, path, "token_usage_record", map[string]any{"thread_id": child, "turn_id": next, "response_id": "response-continued", "usage": map[string]any{"input_tokens": 13, "cached_input_tokens": 5, "output_tokens": 3}})
	appendHostWorkerRecord(t, path, "event_msg", map[string]any{"type": "task_complete", "turn_id": next})
	completed, err := f.ProjectHostWorker(current, "")
	if err != nil || completed.Material != current || completed.Directory != claimed || completed.Identity != child || completed.State != "completed" {
		t.Fatal("completed original host observation required a new caller", completed.Identity, completed.State, err)
	}
	if err := f.ObserveWorkerStart(current, claimed, f.HostWorkerStartEvidence); err != nil {
		t.Fatal(err)
	}
	source, err = harness.HostWorkerResultSource(claimed)
	if err != nil {
		t.Fatal(err)
	}
	accepted, _, err = f.SubmitWorkerResult(WorkerResultEventID(current, ""), current, claimed, source, harness.NativeWorkerResultEvidence)
	if err != nil || accepted.Status != "ACCEPTED" {
		t.Fatal("continued result", accepted, err)
	}
	_, _, lastDirectory, last, err := f.WorkerExecutionRequest(current, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.ProjectHostWorker(current, ""); !strings.Contains(fmt.Sprint(err), "HOST_SUBAGENT_UNAVAILABLE") {
		t.Fatal("accepted source advanced to new preparation without the current native caller", err)
	}
	if _, err := os.Stat(filepath.Join(lastDirectory, "native-request.json")); !os.IsNotExist(err) {
		t.Fatal("missing caller wrote a request after result acceptance", err)
	}
	if _, err := f.ProjectHostWorker(current, ""); err == nil || !strings.Contains(err.Error(), "HOST_SUBAGENT_UNAVAILABLE") {
		t.Fatal("fresh continuation bypassed program capability refusal", err)
	}
	invocations, err := claimedWorkerInvocations(root, f.runID, current.ActionID, current.AttemptID)
	if err != nil || len(invocations) != 2 {
		t.Fatal("projection created another original invocation", len(invocations), err)
	}
	const lastTurn = "77777777-7777-4777-8777-777777777777"
	appendHostWorkerRecord(t, path, "event_msg", map[string]any{"type": "task_started", "turn_id": lastTurn})
	appendHostWorkerRecord(t, path, "turn_context", map[string]any{"turn_id": lastTurn, "model": model, "effort": effort})
	recordedHostWorker(t, f, last, "", child, home)
	if repeated, err := f.ClaimHostWorker(last, "", child, home, ""); err != nil || repeated != lastDirectory {
		t.Fatal("second normal continuation", repeated, err)
	}

}

func TestHostWorkerRejectsUnsupportedOptionsBeforeNativeClaim(t *testing.T) {
	requireEndToEnd(t)
	f, root, original := hostWorkerFacade(t, "controller-session")
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := settings.EditConfiguration(root, home, "project", run.Configuration.Name, nil, func(configuration *settings.Configuration) error {
		choice := configuration.Execution["product-review"]
		choice.Options = map[string]string{"service_tier": "fast"}
		configuration.Execution["product-review"] = choice
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err = f.Drive(); err != nil {
		t.Fatal(err)
	}
	request, _, directory, material, err := f.WorkerExecutionRequest(original, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(nativeRequestOptions(request)) != 1 {
		t.Fatal("fixture did not issue configured native options")
	}
	if _, err = f.ProjectHostWorker(material, ""); err == nil || !strings.Contains(err.Error(), "HOST_OPTIONS_UNAVAILABLE") {
		t.Fatal("same-host route discarded unsupported model options", err)
	}
	if _, err = os.Stat(filepath.Join(directory, "native-request.json")); !os.IsNotExist(err) {
		t.Fatal("unsupported options prepared a native child")
	}
	if _, err = os.Stat(filepath.Join(directory, "owner")); !os.IsNotExist(err) {
		t.Fatal("unsupported options claimed a native child")
	}
}
