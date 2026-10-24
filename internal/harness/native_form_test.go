package harness

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestNativeFormReceivesOnlyItsHostResponseContent(t *testing.T) {
	content := `{"choice":"DEFER","reason":"Keep the reported limitation visible.\nRevisit after verification."}`
	for _, test := range []struct {
		name, response, problem string
		accepted                bool
	}{
		{"structured acceptance", `{"id":"formal-gates-confirmation-1","result":{"action":"accept","content":` + content + `}}`, "", true},
		{"permission acceptance has no answer", `{"id":"formal-gates-confirmation-1","result":{"action":"accept"}}`, "requires structured content", false},
		{"null answer", `{"id":"formal-gates-confirmation-1","result":{"action":"accept","content":null}}`, "requires structured content", false},
		{"array answer", `{"id":"formal-gates-confirmation-1","result":{"action":"accept","content":[]}}`, "requires structured content", false},
		{"decline", `{"id":"formal-gates-confirmation-1","result":{"action":"decline","content":` + content + `}}`, "not executed", false},
		{"cancel", `{"id":"formal-gates-confirmation-1","result":{"action":"cancel","content":` + content + `}}`, "not executed", false},
		{"disconnect", "", "not received", false},
		{"wrong response owner", `{"id":"another-form","result":{"action":"accept","content":` + content + `}}`, "another request", false},
		{"original call cancelled", `{"method":"notifications/cancelled","params":{"requestId":2}}`, "not executed", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			schema := map[string]any{
				"type": "object",
				"properties": map[string]any{
					"choice": map[string]any{"type": "string", "enum": []string{"CONFIRM", "DISMISS", "DEFER"}},
					"reason": map[string]any{"type": "string", "minLength": 1},
				},
				"required": []string{"choice", "reason"},
			}
			form := &Form{Message: "Review finding: select a disposition and provide your reason.", RequestedSchema: schema, Content: json.RawMessage(`{"stale":true}`)}
			wire := `{"id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{"elicitation":{"form":{}}}}}` + "\n" +
				`{"id":2,"method":"tools/call","params":{"name":"review","arguments":{"result":"original-result"}}}` + "\n" + test.response + "\n"
			var out, stderr bytes.Buffer
			executed := false
			code := ServeTools(strings.NewReader(wire), &out, &stderr, nil, func(name string, arguments json.RawMessage, confirm func(any) error, _ json.RawMessage) (any, error) {
				if name != "review" || string(arguments) != `{"result":"original-result"}` {
					err := fmt.Errorf("original review call changed: %s %s", name, arguments)
					t.Error(err)
					return nil, err
				}
				if err := confirm(form); err != nil {
					return nil, err
				}
				executed = true
				return map[string]any{"answer": form.Content}, nil
			}, nil)
			if code != 0 || stderr.Len() != 0 || executed != test.accepted {
				t.Fatalf("code=%d executed=%v stderr=%s output=%s", code, executed, stderr.String(), out.String())
			}
			if test.accepted {
				if string(form.Content) != content {
					t.Fatalf("host response bytes changed: %s", form.Content)
				}
			} else if len(form.Content) != 0 || !strings.Contains(out.String(), test.problem) {
				t.Fatalf("rejected response leaked content or lost error: content=%s output=%s", form.Content, out.String())
			}
			requests := 0
			decoder := json.NewDecoder(&out)
			for decoder.More() {
				var frame map[string]any
				if err := decoder.Decode(&frame); err != nil {
					t.Fatal(err)
				}
				if frame["method"] != "elicitation/create" {
					continue
				}
				requests++
				params := objectOrEmpty(frame["params"])
				actualSchema, err := json.Marshal(params["requestedSchema"])
				if err != nil {
					t.Fatal(err)
				}
				originalSchema, err := json.Marshal(schema)
				if err != nil {
					t.Fatal(err)
				}
				if frame["id"] != "formal-gates-confirmation-1" || params["mode"] != "form" || params["message"] != form.Message || !bytes.Equal(actualSchema, originalSchema) {
					t.Fatalf("host did not receive the exact form: %v", frame)
				}
			}
			if requests != 1 {
				t.Fatalf("elicitation requests=%d", requests)
			}
		})
	}
}

func TestNativeFormLeavesBusinessValidationToItsCaller(t *testing.T) {
	wire := `{"id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{"elicitation":{"form":{}}}}}` + "\n" +
		`{"id":2,"method":"tools/call","params":{"name":"review","arguments":{}}}` + "\n" +
		`{"id":"formal-gates-confirmation-1","result":{"action":"accept","content":{}}}` + "\n"
	var out, stderr bytes.Buffer
	validated := false
	code := ServeTools(strings.NewReader(wire), &out, &stderr, nil, func(_ string, _ json.RawMessage, confirm func(any) error, _ json.RawMessage) (any, error) {
		form := &Form{Message: "Choose your review disposition.", RequestedSchema: map[string]any{"type": "object", "properties": map[string]any{"choice": map[string]any{"type": "string"}}, "required": []string{"choice"}}}
		if err := confirm(form); err != nil {
			return nil, err
		}
		if string(form.Content) != "{}" {
			err := fmt.Errorf("transport rewrote the original empty answer: %s", form.Content)
			t.Error(err)
			return nil, err
		}
		validated = true
		return nil, fmt.Errorf("the caller rejects a missing business choice")
	}, nil)
	if code != 0 || stderr.Len() != 0 || !validated || !strings.Contains(out.String(), "the caller rejects a missing business choice") {
		t.Fatalf("code=%d validation=%v stderr=%s output=%s", code, validated, stderr.String(), out.String())
	}
}
