package harness

import "testing"

func TestStreamToolSubjectsIgnoreOrdinaryMessageContent(t *testing.T) {
	frames := []any{}
	for _, content := range []any{"ordinary user text", nil, []any{}, []any{map[string]any{"type": "text", "text": "ordinary assistant text"}, map[string]any{"type": "thinking", "thinking": "private reasoning"}}} {
		frames = append(frames, map[string]any{"type": "user", "session_id": "original", "message": map[string]any{"content": content}})
	}
	source := nativeCallSourceFixture(t, "workbuddy", "original", map[string]any{"sessionId": "original"}, frames)
	implementation, err := nativeImplementationFor("workbuddy")
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		calls, err := implementation.readCalls(source.Directory, "original")
		if err != nil || len(calls) != 0 {
			t.Fatal("ordinary stream messages became public tool subjects", calls, err)
		}
	}
}
