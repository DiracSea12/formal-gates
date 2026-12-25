package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"formal-gates/internal/host"
)

// A field beside arguments says where it belongs unless it says nothing.
func TestSubmissionTakesABlankFieldBesideItsArguments(t *testing.T) {
	for _, provider := range []string{host.Claude, host.DeepSeek} {
		t.Run(provider, func(t *testing.T) {
			f, root, streams, op, ref := workerBindingFixture(t, provider)
			submit := func(id, arguments string) (any, error) {
				raw := json.RawMessage(arguments)
				return callConfirmationTool("worker", raw, workerBindingCall(t, streams, op, ref, id, raw), nil, root, "")
			}
			before := mustJSON(t, nativeConsumerState(t, f))
			if _, err := submit("misplaced", `{"operation":"submit","arguments":{"findings":[]},"basis":["目标列表可见"]}`); err == nil || !strings.Contains(err.Error(), `"basis"; put it in arguments`) {
				t.Fatal("content beside arguments was not sent into them", err)
			}
			if !bytes.Equal(before, mustJSON(t, nativeConsumerState(t, f))) {
				t.Fatal("a refused call changed the run")
			}
			reply, err := submit("blank", `{"operation":"submit","arguments":{"findings":[]},"basis":[]}`)
			if fields, _ := reply.(map[string]any); err != nil || fields["submitted"] != true {
				t.Fatal("a blank field beside arguments held the submission", reply, err)
			}
		})
	}
}

// Every tool reads its arguments under the same rule.
func TestToolsIgnoreOnlyBlankUndeclaredArguments(t *testing.T) {
	for _, entry := range confirmationTools() {
		name := entry.(map[string]any)["name"].(string)
		for _, blank := range []string{`null`, `""`, `[]`, `{}`} {
			if _, raw, err := newToolCall(name, json.RawMessage(`{"source":{},"extra":`+blank+`}`), IO{}, nil, "", ""); err != nil || string(raw) != `{"source":{}}` {
				t.Fatal("a blank undeclared field held the call", name, blank, string(raw), err)
			}
		}
		if _, _, err := newToolCall(name, json.RawMessage(`{"extra":"content"}`), IO{}, nil, "", ""); err == nil || !strings.Contains(err.Error(), `unknown field "extra"`) {
			t.Fatal("undeclared content disappeared from the call", name, err)
		}
	}
}

// The host's stop hook runs in the parent's call and names the child that is
// about to end.
func TestStoppingChildHookContinuesTheCallersUnsubmittedChild(t *testing.T) {
	for _, provider := range []string{host.Claude, host.DeepSeek} {
		t.Run(provider, func(t *testing.T) {
			f, root, streams, op, ref := workerBindingFixture(t, provider)
			stop := func(from IO) (map[string]any, error) {
				t.Helper()
				value, err := callConfirmationTool("worker", mustJSON(t, map[string]any{
					"operation": "hook", "hook_event_name": "SubagentStop", "root": root, "agent_id": ref.Session,
				}), from, nil, root, "")
				reply, _ := value.(map[string]any)
				return reply, err
			}
			other := streams
			caller := *streams.nativeCall
			caller.Session = "another-parent"
			other.nativeCall = &caller
			before := mustJSON(t, nativeConsumerState(t, f))
			if reply, err := stop(other); err == nil || !bytes.Equal(before, mustJSON(t, nativeConsumerState(t, f))) {
				t.Fatal("another session continued a child it does not own", reply, err)
			}
			reply, err := stop(streams)
			if err != nil || len(reply) != 2 || reply["decision"] != "block" || !strings.Contains(fmt.Sprint(reply["reason"]), "worker submit") {
				t.Fatal("a child without an accepted submission was let go", reply, err)
			}
			raw := json.RawMessage(`{"operation":"submit","arguments":{"findings":[]}}`)
			if _, err := callConfirmationTool("worker", raw, workerBindingCall(t, streams, op, ref, "submission", raw), nil, root, ""); err != nil {
				t.Fatal(err)
			}
			if reply, err := stop(streams); err != nil || reply == nil || len(reply) != 0 {
				t.Fatal("a child with an accepted submission was held", reply, err)
			}
		})
	}
}
