package harness

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	proofcodec "formal-gates/internal/harness/proof"
	"formal-gates/internal/host"
)

func TestDSHContinuationRequiresTheOriginalResumeAndFreshClaim(t *testing.T) {
	const session = "original-native-session"
	const prompt = "Finish the original remaining work."
	workspace := resolveNativePath(t.TempDir())
	selection := map[string]any{"model": "native-model", "reasoning_effort": "low"}
	options := []any{
		map[string]any{"id": "model", "currentValue": selection["model"]},
		map[string]any{"id": "reasoning_effort", "currentValue": selection["reasoning_effort"]},
	}
	current := map[string]any{"provider": "dsh", "workspace": workspace, "prompt": prompt, "engine": map[string]any{"runId": "issued-run"}}
	acknowledgement := map[string]any{"sessionId": session, "configOptions": options}
	writeTurn := func(directory, input, ackID string, number int, acknowledgement any) {
		t.Helper()
		content := acpPromptParams(session, prompt)
		source := map[string]any{"sessionId": session, "inputId": input, "turn": number, "content": content["prompt"]}
		if err := writeAtomicJSON(filepath.Join(directory, "native-source.json"), source); err != nil {
			t.Fatal(err)
		}
		records := []string{
			peerEvent(session, dshClaimEvent, map[string]any{"inputId": input, "turn": number, "content": content["prompt"]}),
			peerEvent(session, "turn/end", map[string]any{"turn": number, "reason": map[string]any{"kind": "completed"}}),
		}
		if err := os.WriteFile(filepath.Join(directory, nativeSessionEventsFile), []byte(strings.Join(records, "\n")+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		var frames []any
		if getOf(acknowledgement, "sessionId") == nil {
			frames = append(frames, map[string]any{"request": map[string]any{"id": "open", "method": acpResumeMethod, "params": acpResumeParams(session, workspace, []any{})}})
		}
		frames = append(frames,
			map[string]any{"id": ackID, "result": acknowledgement},
			map[string]any{"request": map[string]any{"id": "prompt", "method": "session/prompt", "params": content}},
			map[string]any{"id": "prompt", "result": map[string]any{"stopReason": "end_turn"}},
		)
		var journal strings.Builder
		for _, frame := range frames {
			journal.Write(mustJSON(t, frame))
			journal.WriteByte('\n')
		}
		if err := os.WriteFile(filepath.Join(directory, "native-events.jsonl"), []byte(journal.String()), 0600); err != nil {
			t.Fatal(err)
		}
	}
	first := t.TempDir()
	writeTurn(first, "original-input", "create", 1, acknowledgement)
	if err := writeAtomicJSON(filepath.Join(first, "native-request.json"), current); err != nil {
		t.Fatal(err)
	}
	if err := writeAtomicJSON(filepath.Join(first, "identity.json"), map[string]any{"identity": session, "workspace": workspace, "selection": selection, "acknowledgement": acknowledgement}); err != nil {
		t.Fatal(err)
	}
	handle, err := dshContinuationEvidence(first, session)
	if err != nil || handle.Provider != host.DeepSeek {
		t.Fatalf("issued continuation = %+v, %v", handle, err)
	}
	for _, test := range []struct {
		name     string
		readOnly bool
		signed   bool
		unlock   bool
	}{
		{name: "legacy preparation", readOnly: true},
		{name: "signed preparation", readOnly: true, signed: true, unlock: true},
		{name: "signed writable role", signed: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			directory := t.TempDir()
			writeTurn(directory, "original-input", "create", 1, acknowledgement)
			if err := writeAtomicJSON(filepath.Join(directory, "identity.json"), map[string]any{
				"identity": session, "workspace": workspace, "selection": selection, "acknowledgement": acknowledgement,
			}); err != nil {
				t.Fatal(err)
			}
			request := map[string]any{"provider": "dsh", "workspace": workspace, "prompt": prompt, "engine": current["engine"], "read_only": test.readOnly}
			if test.signed {
				level := "danger-full-access"
				if test.readOnly {
					level = "read-only"
				}
				request["binding"] = map[string]any{"execution_grant": signedTestLevel(level)}
			}
			if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
				t.Fatal(err)
			}
			original, err := dshContinuationEvidence(directory, session)
			if err != nil {
				t.Fatal(err)
			}
			request["continuation"] = decodeTestJSON(t, string(mustJSON(t, original)))
			request["binding"] = map[string]any{"execution_grant": signedTestLevel("danger-full-access")}
			request["read_only"] = false
			resume, err := dshContinuationBinding(request)
			if err != nil {
				t.Fatal(err)
			}
			applied, err := dshRequestedPermissions(request, resume)
			if err != nil || applied == nil || !applied.Resume || applied.UnlockRole != test.unlock {
				t.Fatalf("resume permissions = %+v, %v", applied, err)
			}
		})
	}
	current["continuation"] = decodeTestJSON(t, string(mustJSON(t, handle)))
	rawResumeAck := decodeTestJSON(t, string(mustJSON(t, map[string]any{"configOptions": options})))
	for _, tc := range []struct {
		name, input, ackID, errorText string
		number                        int
	}{
		{name: "resumed", input: "next-input", ackID: "open", number: 2},
		{name: "unrelated response", input: "next-input", ackID: "other", number: 2, errorText: "no available acknowledged session"},
		{name: "old input", input: "original-input", ackID: "open", number: 2, errorText: "does not follow"},
		{name: "old turn", input: "next-input", ackID: "open", number: 1, errorText: "does not follow"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			directory := t.TempDir()
			writeTurn(directory, tc.input, tc.ackID, tc.number, rawResumeAck)
			turns, err := dshTurns(directory, session, current, rawResumeAck)
			if tc.errorText != "" {
				if err == nil || !strings.Contains(err.Error(), tc.errorText) {
					t.Fatalf("turn validation = %v, %v", turns, err)
				}
				return
			}
			if err != nil || len(turns) != 1 || turns[0].inputID != tc.input || !proofcodec.ValuesEqual(turns[0].number, 2) {
				t.Fatalf("resumed turn = %v, %v", turns, err)
			}
		})
	}
}
