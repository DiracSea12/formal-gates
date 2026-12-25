package harness

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/host"
)

func TestZcodeTurnJournalUsesOnlyAcknowledgedReleasedInputs(t *testing.T) {
	directory := resolveNativePath(t.TempDir())
	const session = "original-session"
	const initial = "original-input"
	const oldTurn = "prior-job-turn"
	const reason = "Observed original fault"
	binding := map[string]any{"sessionId": session, "inputId": initial, "previousTurn": oldTurn}
	request := map[string]any{"provider": host.ZCode, "workspace": directory, "engine": map[string]any{"execution": "current"}}
	for name, value := range map[string]any{"native-source.json": binding, "native-request.json": request} {
		if err := writeAtomicJSON(filepath.Join(directory, name), value); err != nil {
			t.Fatal(err)
		}
	}
	var journal bytes.Buffer
	line := func(value any) {
		t.Helper()
		if err := json.NewEncoder(&journal).Encode(value); err != nil {
			t.Fatal(err)
		}
	}
	event := func(kind, input, turn string, seq, output int) map[string]any {
		payload := map[string]any{"inputId": input}
		if output > 0 {
			payload["resultType"] = "success"
			payload["usage"] = map[string]any{"source": "provider", "inputTokens": 11, "cacheReadTokens": 1, "outputTokens": output, "modelRequestCount": 1}
		}
		return map[string]any{"method": "session/event", "params": map[string]any{
			"sessionId": session, "turnId": turn, "seq": seq, "type": kind, "payload": payload,
		}}
	}
	line(event("turn.completed", "prior-job-input", oldTurn, 1, 79))
	turnIDs := []string{"first-turn", "second-turn", "third-turn"}
	for index, turn := range turnIDs {
		sequence := 4*index + 4
		input, prompt := initial, "Original task"
		if index > 0 {
			input = zcodeRetryInput(directory, turnIDs[index-1])
			prompt = nativeRetryPrompt("ZCode", turnIDs[index-1], reason)
		}
		line(map[string]any{"request": map[string]any{"id": index, "method": "session/send", "params": map[string]any{
			"sessionId": session, "inputId": input, "content": prompt,
		}}})
		line(map[string]any{"id": index, "result": map[string]any{"sessionId": session, "accepted": true, "stateRevision": sequence}})
		line(event("turn.started", input, turn, sequence, 0))
		if index == len(turnIDs)-1 {
			break
		}
		terminal := event("turn.completed", input, turn, sequence+1, []int{3, 7}[index])
		line(terminal)
		line(terminal)
		line(map[string]any{"method": "state.updated", "params": map[string]any{
			"scope": "session", "sessionId": session, "revision": sequence + 1, "reason": "prompt_completed",
		}})
	}
	path := filepath.Join(directory, "native-events.jsonl")
	store := func(data []byte) {
		t.Helper()
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	store(journal.Bytes())
	metadata := func(turn string) json.RawMessage {
		return mustJSON(t, map[string]any{"session_id": session, "turn_id": turn, "runtime_scope": "main", "workspace_path": directory, "workspace_key": directory})
	}
	if got, err := zcodeToolTurn(directory, metadata("first-turn"), ""); err == nil || got != "" {
		t.Fatal("a live tool accepted a historical turn", got, err)
	}
	if got, err := zcodeToolTurn(directory, metadata("first-turn"), "first-turn"); err != nil || got != "first-turn" {
		t.Fatal("an original historical tool receipt cannot be reread", got, err)
	}
	if got, err := zcodeToolTurn(directory, metadata("third-turn"), ""); err != nil || got != "third-turn" {
		t.Fatal("the original active tool lost its turn", got, err)
	}
	badMetadata := bytes.Replace(metadata("third-turn"), []byte(`"main"`), []byte(`"subagent"`), 1)
	if _, err := zcodeToolTurn(directory, badMetadata, ""); err == nil {
		t.Fatal("a child replaced the original authorized tool")
	}
	line(event("turn.completed", zcodeRetryInput(directory, "second-turn"), "third-turn", 13, 13))
	store(journal.Bytes())
	usagePath, err := zcodeUsageSource(directory, session, nil)
	if err != nil {
		t.Fatal(err)
	}
	descriptor, err := host.Lookup(host.ZCode)
	if err != nil {
		t.Fatal(err)
	}
	usage, err := descriptor.ReadUsage(strings.NewReader(readTestFile(t, usagePath)))
	if err != nil || usage != (host.Usage{InputCacheMissTokens: 30, InputCacheHitTokens: 3, OutputTokens: 23}) {
		t.Fatal("user's current job included old or duplicate metering or lost native turns", usage, err)
	}
	store(bytes.Replace(journal.Bytes(), []byte(`"reason":"prompt_completed"`), []byte(`"reason":"model_readiness"`), 1))
	if _, err := zcodeUsageSource(directory, session, nil); err == nil || !strings.Contains(err.Error(), "released turn") {
		t.Fatal("next input was attributed without original prior release", err)
	}
}
