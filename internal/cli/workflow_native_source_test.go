package cli

import (
	"bytes"
	"encoding/json"
	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCodeModeStartPreservesSessionAndSelectedIntake(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	installConfirmationHost(t, root, host.Codex)
	saveReviewOnlyConfiguration(t, root)
	mustWriteCLI(t, filepath.Join(root, "requirements.md"), cliStructuredRequirement("Keep the selected intake and original calling session."))
	cliStartRepo(t, root)
	preview, err := prepareCLIIntakeChoice(t, root, "requirements.md", "", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	intake, position, err := app.SaveOriginalPayload(workflowPayloadDirectory(root, "", "intake"), mustJSON(t, preview.IntakeCandidate))
	if err != nil {
		t.Fatal(err)
	}
	intakeBytes, err := os.ReadFile(intake)
	if err != nil {
		t.Fatal(err)
	}
	const session = "77777777-7777-4777-8777-777777777777"
	metadata := map[string]any{"x-codex-turn-metadata": map[string]string{"thread_id": session, "turn_id": "original-turn"}}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	// Startup binds the controlling conversation proved by its own Codex record.
	writeStartControllerRollout(t, filepath.Join(home, ".codex"), host.Call{Provider: host.Codex, Session: session, Turn: "original-turn"})
	for _, owner := range []app.OwnerBinding{
		{Session: session, Provider: host.Codex},
		{Session: session, Transcript: filepath.Join(root, "owner.jsonl")},
	} {
		rejected := confirmationCall(t, "select_intake", map[string]any{"root": root, "intake": position, "configuration": "仅评审"}, true, "accept", func(map[string]any) {
			t.Fatal("incomplete metering requested a decision")
		}, map[string]any{"formal-gates/owner": owner})
		if rejected["isError"] != true || !strings.Contains(string(mustJSON(t, rejected)), "owner binding requires both transcript and provider") {
			t.Fatal("startup accepted an incomplete metering source", rejected)
		}
		if _, err := os.Stat(filepath.Join(root, app.EngineNamespace)); !os.IsNotExist(err) {
			t.Fatal("rejected owner created workflow state", err)
		}
	}
	arguments := map[string]any{"root": root, "intake": position, "configuration": "仅评审", "source": map[string]string{"transport": codexCodeModeTransport}}
	result := confirmationCall(t, "select_intake", arguments, true, "accept", func(map[string]any) {
		t.Fatal("the selected intake requested another confirmation")
	}, metadata)
	runID := startedToolRunID(t, result)
	f, err := testDependencies().Open(root, runID)
	if err != nil {
		t.Fatal(err)
	}
	run, err := f.Show()
	if err != nil || run.RunID != runID || run.Status != "ACTIVE" {
		t.Fatal("startup did not survive reopening", run, err)
	}
	var state struct{ Content workflow.State }
	stateBytes, err := os.ReadFile(filepath.Join(root, app.EngineNamespace, runID, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(stateBytes, &state); err != nil {
		t.Fatal(err)
	}
	if state.Content.OwnerSession != session || state.Content.OwnerProvider != "" || state.Content.OwnerTranscript != "" || state.Content.OwnerBaseline != nil || state.Content.OwnerStartedAt != "" {
		t.Fatal("calling scope fabricated an owner metering source", state.Content.OwnerSession, state.Content.OwnerProvider, state.Content.OwnerTranscript, state.Content.OwnerBaseline, state.Content.OwnerStartedAt)
	}
	var request app.StartRequest
	if err := readJSONFileInto(filepath.Join(root, app.EngineNamespace, runID, "request.json"), &request); err != nil || request.Provider != host.Codex || request.IntakeConfirmationReceipt.IntakeID != preview.IntakeCandidate.IntakeID || request.IntakeConfirmationReceipt.Digest != preview.IntakeCandidate.Digest {
		t.Fatal("startup changed the admitted host or selected intake", request, err)
	}
	after, err := os.ReadFile(intake)
	if err != nil || !bytes.Equal(intakeBytes, after) {
		t.Fatal("startup rewrote the original intake", err)
	}
	before := snapshotEngineRunTree(t, root, runID)
	replay := confirmationCall(t, "select_intake", arguments, true, "accept", func(map[string]any) {
		t.Fatal("repeated startup requested a new decision")
	}, metadata)
	if text := replyText(t, replay); replay["isError"] != false || !strings.Contains(text, "这份受理已经启动，没有另建 run") || repliedRun(t, text) != runID {
		t.Fatal("the consumed intake did not lead back to its run", replay)
	}
	if actual := snapshotEngineRunTree(t, root, runID); !bytes.Equal(mustJSON(t, before), mustJSON(t, actual)) {
		t.Fatal("rejected duplicate startup changed the original run")
	}
}

func TestWorkflowCallerUsesOriginalMetadataOrDeclaredSessionEnvironment(t *testing.T) {
	for _, descriptor := range host.All() {
		for _, key := range descriptor.EnvironmentKeys {
			t.Setenv(key, "")
		}
	}
	t.Setenv("CODEX_HOME", "a-config-directory-is-not-a-calling-host")
	call, err := workflowCaller(IO{owner: &app.OwnerBinding{Session: "generic"}})
	if err != nil || call.Provider != "" || call.Session != "" {
		t.Fatal("configuration or a saved owner guessed the calling identity", call, err)
	}
	t.Setenv("CODEX_THREAD_ID", "actual-environment-child")
	call, err = workflowCaller(IO{})
	if err != nil || call.Provider != host.Codex || call.Session != "actual-environment-child" || call.Turn != "" {
		t.Fatal("declared native session was not carried into the CLI call", call, err)
	}
	for _, streams := range []IO{
		{nativeCall: &host.Call{Provider: host.DeepSeek, Session: "original-tool-child"}},
		{nativeMetadata: json.RawMessage(`{"formal-gates/owner":{"provider":"` + host.DeepSeek + `","session":"original-tool-child"}}`)},
	} {
		call, err = workflowCaller(streams)
		if err != nil || call.Provider != host.DeepSeek || call.Session != "original-tool-child" {
			t.Fatal("process environment replaced the original tool caller", call, err)
		}
	}
	call, err = workflowCaller(IO{nativeCall: &host.Call{}})
	if err != nil || call.Session != "" {
		t.Fatal("empty original MCP call acquired the server's process identity", call, err)
	}
}
