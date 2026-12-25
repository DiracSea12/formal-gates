package host

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestNativeCallPreservesScopeAndManagedConnectionQualification(t *testing.T) {
	for _, test := range []struct {
		name, metadata string
		source         *CallSource
		want           Call
	}{
		{"empty", "", nil, Call{}},
		{"generic-thread", `{"thread_id":"thread","threadId":"other","callId":"call"}`, nil, Call{Session: "thread"}},
		{"generic-camel-thread", `{"threadId":"thread"}`, nil, Call{Session: "thread"}},
		{"codex-object", `{"callId":"call","x-codex-turn-metadata":{"thread_id":"child","turn_id":"turn"}}`, nil, Call{Provider: Codex, Session: "child", Turn: "turn", CallID: "call", ManagedChild: true}},
		{"codex-string", `{"callId":"call","x-codex-turn-metadata":"{\"thread_id\":\"child\",\"turn_id\":\"turn\"}"}`, nil, Call{Provider: Codex, Session: "child", Turn: "turn", CallID: "call", ManagedChild: true}},
		{"codex-child-parent", `{"callId":"call","x-codex-turn-metadata":{"thread_id":"child","turn_id":"turn","parent_thread_id":"parent"}}`, nil, Call{Provider: Codex, Session: "child", Parent: "parent", Turn: "turn", CallID: "call", ManagedChild: true}},
		{"codex-generic-priority", `{"threadId":"actual","x-codex-turn-metadata":{"thread_id":"embedded","turn_id":"turn"}}`, nil, Call{Provider: Codex, Session: "actual", Turn: "turn"}},
		{"codex-incomplete-native-scope", `{"thread_id":"thread","callId":"call","x-codex-turn-metadata":{"turn_id":"turn"}}`, nil, Call{Provider: Codex, Session: "thread", Turn: "turn", CallID: "call"}},
		{"claude-child", `{"claudecode/toolUseId":"tool"}`, &CallSource{Session: "parent", Agent: "child"}, Call{Provider: Claude, Session: "child", Parent: "parent", Agent: "child", CallID: "tool", ManagedChild: true}},
		{"claude-parent", `{"claudecode/toolUseId":"tool"}`, &CallSource{Session: "parent", Resumes: "displayed-run"}, Call{Provider: Claude, Session: "parent", CallID: "tool"}},
		{"claude-source-only", "", &CallSource{Session: "parent", Agent: "child"}, Call{Provider: Claude, Session: "parent", Agent: "child"}},
		{"claude-generic-priority", `{"threadId":"metadata"}`, &CallSource{Session: "source"}, Call{Provider: Claude, Session: "metadata"}},
		{"workbuddy", `{"workbuddy.ai/conversationId":"workbuddy","thread_id":"generic"}`, nil, Call{Provider: WorkBuddy, Session: "workbuddy"}},
		{"zcode", `{"com.zcode/request-context":{"session_id":"zcode","turn_id":"turn"},"threadId":"generic"}`, nil, Call{Provider: ZCode, Session: "zcode", Turn: "turn"}},
		{"dsh-owner", `{"formal-gates/owner":{"Provider":"deepseek-harness","Session":"child","Transcript":"original.jsonl"},"formal-gates/call-id":"call"}`, nil, Call{Provider: DeepSeek, Session: "child", CallID: "call", Owner: CallOwner{Session: "child", Transcript: "original.jsonl", Provider: DeepSeek}}},
		{"dsh-child", `{"formal-gates/owner":{"provider":"deepseek-harness","session":"child","parent":"parent"},"formal-gates/call-id":"call"}`, nil, Call{Provider: DeepSeek, Session: "child", Parent: "parent", CallID: "call", ManagedChild: true, Owner: CallOwner{Session: "child", Provider: DeepSeek}}},
		{"generic-before-owner", `{"threadId":"metadata","formal-gates/owner":{"Provider":"deepseek-harness","Session":"owner"}}`, nil, Call{Provider: DeepSeek, Session: "metadata", Owner: CallOwner{Session: "owner", Provider: DeepSeek}}},
		{"codex-feedback-correlation-only", `{"itemId":"item","callId":"call"}`, nil, Call{CodeModeCorrelation: true}},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := ReadCall(json.RawMessage(test.metadata), test.source)
			want := test.want
			if test.source != nil {
				want.Source = *test.source
			}
			if err != nil || got != want {
				t.Fatalf("call=%+v error=%v; want %+v", got, err, want)
			}
		})
	}
}

func TestCodexCodeModeSourceKeepsActualChildSession(t *testing.T) {
	metadata := json.RawMessage(`{"itemId":"item","callId":"call","x-codex-turn-metadata":{"thread_id":"child","turn_id":"turn","parent_thread_id":"parent"}}`)
	call, err := ReadCall(metadata, &CallSource{Session: "parent", Transport: CodexCodeModeTransport})
	if err != nil || call.Session != "child" || call.Parent != "parent" || call.Source.Session != "child" || call.Source.Transport != CodexCodeModeTransport || !call.CodeModeCorrelation {
		t.Fatal("Code Mode source did not preserve the original caller independently from its parent", call, err)
	}
}

func TestNativeCallRetainsMetadataErrors(t *testing.T) {
	for _, raw := range []string{`{`, `{"thread_id":12}`, `{"x-codex-turn-metadata":"invalid-json"}`, `{"claudecode/toolUseId":42}`} {
		if _, err := ReadCall(json.RawMessage(raw), nil); err == nil {
			t.Fatalf("invalid native metadata accepted: %s", raw)
		}
	}
}

func TestRegisteredToolVerificationPreservesOriginalCall(t *testing.T) {
	const provider = "original-tool-peer"
	reference := json.RawMessage(`{"nativeHandle":"child-one"}`)
	original := json.RawMessage(`{"operation":"workspace","execution":"exact-original"}`)
	rejected := errors.New("original native tool call differs")
	calls := 0
	descriptor := &Descriptor{ID: provider, VerifyTool: func(actual json.RawMessage, callID, name string, arguments json.RawMessage) error {
		calls++
		if string(actual) != string(reference) || callID != "original-call" || name != "worker" || string(arguments) != string(original) {
			return rejected
		}
		return nil
	}}
	if err := Register(descriptor); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		callID, name string
		arguments    json.RawMessage
		wantError    bool
	}{
		{"original-call", "worker", original, false},
		{"other-call", "worker", original, true},
		{"original-call", "other-tool", original, true},
		{"original-call", "worker", json.RawMessage(`{"operation":"workspace"}`), true},
	} {
		err := VerifyTool(t.Context(), Call{Provider: provider, CallID: test.callID}, reference, test.name, test.arguments)
		if errors.Is(err, rejected) != test.wantError || !test.wantError && err != nil {
			t.Fatal("registered codec lost original call", test.callID, test.name, err)
		}
	}
	if calls != 4 {
		t.Fatal("registered codec was bypassed", calls)
	}
	if err := VerifyTool(t.Context(), Call{Provider: Codex}, reference, "worker", original); err != nil {
		t.Fatal("undeclared tool proof changed existing host behavior", err)
	}
}
