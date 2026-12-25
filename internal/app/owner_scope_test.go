package app

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

func TestSameOwnerIdentity(t *testing.T) {
	for _, tc := range []struct {
		name                string
		owners              []ownerIdentity
		payloadT, payloadS  string
		wantKnown, wantSame bool
	}{
		{"transcript match", []ownerIdentity{{"t1", "s1"}}, "t1", "s1", true, true},
		{"transcript differ", []ownerIdentity{{"t1", "s1"}}, "t2", "s1", true, false},
		{"session match no transcript", []ownerIdentity{{"", "s1"}}, "", "s1", true, true},
		{"session differ no transcript", []ownerIdentity{{"", "s1"}}, "", "s2", true, false},
		{"owner unknown", []ownerIdentity{{"", ""}}, "t2", "s2", false, false},
		{"session fallback when payload transcript missing", []ownerIdentity{{"t1", "s1"}}, "", "s1", true, true},
		{"multi-owner any match", []ownerIdentity{{"t1", "s1"}, {"t2", "s2"}}, "t2", "s2", true, true},
		{"multi-owner none match", []ownerIdentity{{"t1", "s1"}, {"t2", "s2"}}, "t3", "s3", true, false},
		{"mixed known and unknown owner conservative", []ownerIdentity{{"t1", "s1"}, {"", ""}}, "t9", "s9", false, false},
	} {
		known, same := sameOwnerIdentity(tc.owners, tc.payloadT, tc.payloadS)
		if known != tc.wantKnown || same != tc.wantSame {
			t.Errorf("%s: got known=%v same=%v, want known=%v same=%v", tc.name, known, same, tc.wantKnown, tc.wantSame)
		}
	}
}

func TestHookOwnerIdentity(t *testing.T) {
	var payload map[string]any
	if err := json.Unmarshal([]byte(`{"transcript_path":"/t/x.jsonl","session_id":"s1"}`), &payload); err != nil {
		t.Fatal(err)
	}
	tr, se := hookOwnerIdentity(payload)
	if tr != "/t/x.jsonl" || se != "s1" {
		t.Fatalf("claude identity: got (%q,%q)", tr, se)
	}
	payload = nil
	if err := json.Unmarshal([]byte(`{"conversation_id":"c1"}`), &payload); err != nil {
		t.Fatal(err)
	}
	_, se = hookOwnerIdentity(payload)
	if se != "c1" {
		t.Fatalf("cursor conversation_id fallback: got %q", se)
	}
}

// writeOwnerRunState 写一个进入开发阶段（dev-worker PREPARED）且带 owner 的活动 run 状态。
func writeOwnerRunState(t *testing.T, root, transcript, session string) {
	writeCurrentHookFixture(t, root, "owner-test", true, true, transcript, session)
}

// TestWriteBlockOwnerScope verifies the write-wall blocks the conversation that
// started the run and allows an unrelated one.
func TestWriteBlockOwnerScope(t *testing.T) {
	root := t.TempDir()
	codePath := filepath.ToSlash(filepath.Join(root, "internal", "code.go"))
	writeOwnerRunState(t, root, "/t/owner.jsonl", "owner-session")

	for _, tc := range []struct {
		name           string
		transcript     string
		session        string
		wantPermission string
	}{
		{"different conversation allowed", "/t/other.jsonl", "other-session", "allow"},
		{"owner conversation blocked", "/t/owner.jsonl", "owner-session", "deny"},
	} {
		payload := fmt.Sprintf(`{"cwd":%q,"tool_name":"Write","tool_input":{"file_path":%q},"transcript_path":%q,"session_id":%q}`, root, codePath, tc.transcript, tc.session)
		decision, err := Hook(testDependencies(), []byte(payload))
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if decision.PermissionDecision != tc.wantPermission {
			t.Fatalf("%s: got %q, want %q", tc.name, decision.PermissionDecision, tc.wantPermission)
		}
	}
}

// TestWriteBlockCoversDispatchingConversations verifies the write-wall also blocks
// a conversation that dispatches the run's work on the run's own platform. The
// managed parent of another platform's execution does not control the run.
func TestWriteBlockCoversDispatchingConversations(t *testing.T) {
	root := t.TempDir()
	codePath := filepath.ToSlash(filepath.Join(root, "internal", "code.go"))
	state := hookFixtureState(t, "owner-test", true, true, "/t/starting-session.jsonl", "starting-session")
	state.RunProvider = host.Claude
	for _, dispatch := range []struct{ handler, provider, parent string }{
		{definition.HandlerDevelopmentBatch, host.Claude, "succeeding-session"},
		{definition.HandlerQADesign, host.Codex, "managed-parent"},
	} {
		ref := hookExecutionFixture(t, state, dispatch.handler, "child-of-"+dispatch.parent, dispatch.handler, dispatch.provider)
		attempt := state.Attempts[ref.AttemptID]
		attempt.Choice = &workflow.ExecutionChoice{Provider: dispatch.provider}
		attempt.Executions[0].Parent = dispatch.parent
		state.Attempts[ref.AttemptID] = attempt
	}
	saveHookFixture(t, root, state, 0)
	for session, want := range map[string]string{
		"starting-session":   "deny",
		"succeeding-session": "deny",
		"managed-parent":     "allow",
		"unrelated-session":  "allow",
	} {
		payload := fmt.Sprintf(`{"cwd":%q,"tool_name":"Write","tool_input":{"file_path":%q},"transcript_path":%q,"session_id":%q}`, root, codePath, "/t/"+session+".jsonl", session)
		decision, err := Hook(testDependencies(), []byte(payload))
		if err != nil {
			t.Fatalf("%s: %v", session, err)
		}
		if decision.PermissionDecision != want {
			t.Errorf("%s: got %q, want %q", session, decision.PermissionDecision, want)
		}
	}
}

// TestWriteBlockOwnerUnknownConservative verifies an owner-less current run still
// blocks the main thread (no regression of existing protection).
func TestWriteBlockOwnerUnknownConservative(t *testing.T) {
	root := t.TempDir()
	codePath := filepath.ToSlash(filepath.Join(root, "internal", "code.go"))
	writeOwnerRunState(t, root, "", "")
	payload := fmt.Sprintf(`{"cwd":%q,"tool_name":"Write","tool_input":{"file_path":%q},"transcript_path":"/t/whatever.jsonl","session_id":"whatever"}`, root, codePath)
	decision, err := Hook(testDependencies(), []byte(payload))
	if err != nil {
		t.Fatal(err)
	}
	if decision.PermissionDecision != "deny" {
		t.Fatalf("owner-less run should stay conservative: got %q", decision.PermissionDecision)
	}
}
