package validate

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func init() {
	if os.Getenv("FORMAL_GATES_DSH_SUGGESTION_PEER") == "1" {
		dshSuggestionFormPeer()
		os.Exit(0)
	}
}

func TestDSHPluginSuggestionForms(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"normal", "missing", "disconnect", "sdk"} {
		t.Run(mode, func(t *testing.T) {
			home := t.TempDir()
			binary := filepath.Join(home, ".local", "bin", "formal-gates")
			if runtime.GOOS == "windows" {
				binary = filepath.Join(home, "AppData", "Local", "formal-gates", "bin", "formal-gates.exe")
			}
			if err := os.MkdirAll(filepath.Dir(binary), 0700); err != nil {
				t.Fatal(err)
			}
			content, err := os.ReadFile(executable)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(binary, content, 0700); err != nil {
				t.Fatal(err)
			}
			args := []string{filepath.Join("testdata", "dsh_suggestion_form.test.mjs"), mode}
			if mode == "sdk" {
				sdk := os.Getenv("FORMAL_GATES_DSH_SDK_ROOT")
				if sdk == "" {
					t.Skip("installed DSH SDK root not supplied")
				}
				args = []string{args[0], "normal", sdk}
			}
			command := exec.Command(node, args...)
			command.Env = append(os.Environ(), "FORMAL_GATES_DSH_SUGGESTION_PEER=1", "FORMAL_GATES_TEST_DSH_LAUNCHER="+binary, "HOME="+home, "USERPROFILE="+home, "LOCALAPPDATA="+filepath.Join(home, "AppData", "Local"))
			output, err := command.CombinedOutput()
			if err != nil {
				t.Fatalf("suggestion Form protocol failed: %v\n%s", err, output)
			}
			t.Log(string(output))
		})
	}
}

func dshSuggestionFormPeer() {
	send := func(value any) { body, _ := json.Marshal(value); fmt.Println(string(body)) }
	request := func(id, method string) {
		if id == "grouped" || id == "group-cancel" {
			fields := map[string]any{}
			for i, suffix := range []string{"first", "second"} {
				key := id + "-" + suffix
				fields[key] = map[string]any{"type": "array", "title": fmt.Sprintf("第 %d/2 条：短标题", i+1), "description": fmt.Sprintf("第 %d 条完整原说明🙂", i+1), "minItems": 1, "maxItems": 2, "items": map[string]any{"type": "string", "x-openai-suggestions": []any{map[string]any{"const": key + "-accept", "title": "采纳", "description": "原采纳说明"}, map[string]any{"const": key + "-decline", "title": "不采纳", "description": "原不采纳说明"}}}}
			}
			send(map[string]any{"id": id, "method": method, "params": map[string]any{"mode": "form", "message": "处置本次审查意见", "requestedSchema": map[string]any{"type": "object", "properties": fields, "required": []string{id + "-first", id + "-second"}}}})
			return
		}
		if id == "standard-options" {
			fields := map[string]any{"text": map[string]any{"type": "string", "title": "Answer"}}
			for i, label := range []string{"Keep", "Apply", "Inspect", "Retain"} {
				fields[fmt.Sprintf("option_%d", i+1)] = map[string]any{"type": "boolean", "title": label}
			}
			send(map[string]any{"id": id, "method": method, "params": map[string]any{"mode": "form", "message": "Original generic multiple question", "requestedSchema": map[string]any{"type": "object", "properties": fields, "required": []string{}}}})
			return
		}
		field := map[string]any{"type": "array", "description": "Original field detail", "minItems": 1, "maxItems": 2, "items": map[string]any{"type": "string", "x-openai-suggestions": []any{map[string]any{"const": id + "-one", "title": "Same label", "description": "  First option detail\n🙂  "}, map[string]any{"const": id + "-two", "title": "Same label", "description": "Second option detail"}}}}
		if id == "scalar" {
			field = map[string]any{"type": "string", "description": "Original field detail", "oneOf": []any{map[string]any{"const": "unchanged", "title": "Original scalar option", "description": "Scalar option detail"}}}
		}
		if id == "invalid-schema" {
			field["items"] = map[string]any{"type": "string", "x-openai-suggestions": []any{map[string]any{"const": 17, "title": "invalid"}}}
		}
		send(map[string]any{"id": id, "method": method, "params": map[string]any{"mode": "form", "message": "Original complete question <text>\n\n" + strings.Repeat("长正文🙂 ", 300), "requestedSchema": map[string]any{"type": "object", "title": "Original short title", "properties": map[string]any{id: field}, "required": []string{id}}}})
	}
	stages := []string{"disposition", "different-id", "two-choices", "over-limit", "text-only", "empty-text", "cancelled", "sibling", "user-cancel", "unknown", "wrong-id", "wrong-text", "invalid-schema", "scalar", "standard-options", "grouped", "group-cancel"}
	var call json.RawMessage
	mode, available := "", false
	missingCount := 0
	next := 0
	advance := func() {
		if next == len(stages) {
			go func() {
				time.Sleep(30 * time.Millisecond)
				send(map[string]any{"id": call, "result": map[string]any{"content": []any{map[string]any{"type": "text", "text": "suggestion forms complete"}}}})
			}()
			return
		}
		id := stages[next]
		next++
		method := "openai/elicitation/create"
		if id == "scalar" || id == "standard-options" {
			method = "elicitation/create"
		}
		request(id, method)
		if id == "cancelled" {
			send(map[string]any{"method": "notifications/cancelled", "params": map[string]any{"requestId": id}})
			request("sibling", method)
			next++
		}
	}
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		var frame struct {
			ID     json.RawMessage
			Method string
			Params json.RawMessage
			Result json.RawMessage
			Error  json.RawMessage
		}
		if json.Unmarshal(scanner.Bytes(), &frame) != nil {
			continue
		}
		switch frame.Method {
		case "initialize":
			var params struct {
				Capabilities struct {
					Elicitation map[string]json.RawMessage
					Extensions  map[string]struct{ Form json.RawMessage }
				}
			}
			_ = json.Unmarshal(frame.Params, &params)
			form := params.Capabilities.Extensions["openai/elicitation"].Form
			available = string(form) == "{}" && params.Capabilities.Elicitation["form"] != nil
			if len(form) > 0 && !available {
				panic("modern form capability has the wrong shape")
			}
			send(map[string]any{"id": frame.ID, "result": map[string]any{"protocolVersion": "2025-06-18", "serverInfo": map[string]any{"name": "suggestion-form-peer", "version": "1"}, "capabilities": map[string]any{}}})
		case "tools/list":
			send(map[string]any{"id": frame.ID, "result": map[string]any{"tools": []any{map[string]any{"name": "drive", "inputSchema": map[string]any{"type": "object"}}}}})
		case "tools/call":
			call = frame.ID
			var params struct {
				Arguments struct{ Mode string }
				Meta      struct {
					CallID string                   `json:"formal-gates/call-id"`
					Owner  struct{ Session string } `json:"formal-gates/owner"`
				} `json:"_meta"`
			}
			_ = json.Unmarshal(frame.Params, &params)
			mode = params.Arguments.Mode
			if params.Meta.CallID != "original-drive" || params.Meta.Owner.Session != "original-root" || available == (mode == "missing") {
				panic("original context or connected-service capability changed")
			}
			if mode == "disconnect" {
				request("disconnect", "openai/elicitation/create")
				return
			}
			advance()
		case "":
			var id string
			_ = json.Unmarshal(frame.ID, &id)
			if mode == "missing" {
				var err struct{ Code int }
				missingCount++
				if json.Unmarshal(frame.Error, &err) != nil || err.Code != -32601 || missingCount == 1 && id != "disposition" || missingCount == 2 && id != "scalar" || missingCount > 2 {
					panic("missing service was replaced by a reply")
				}
				if missingCount == 1 {
					request("scalar", "elicitation/create")
					continue
				}
				next = len(stages)
				advance()
				continue
			}
			if id != stages[next-1] || id == "cancelled" {
				panic("answer changed its original request identity")
			}
			var result struct {
				Action  string
				Content map[string]json.RawMessage
			}
			_ = json.Unmarshal(frame.Result, &result)
			expected := map[string]any{
				"disposition": []string{"disposition-two", "  原文\n😀  "}, "different-id": []string{"different-id-one"},
				"two-choices": []string{"two-choices-one", "two-choices-two"}, "text-only": []string{"raw alternative"},
				"over-limit": []string{"over-limit-one", "over-limit-two", "raw excess"},
				"empty-text": []string{"empty-text-one", ""}, "sibling": []string{"sibling-one"}, "scalar": "unchanged",
			}
			if value, ok := expected[id]; ok {
				body, _ := json.Marshal(value)
				if result.Action != "accept" || string(result.Content[id]) != string(body) || len(frame.Error) != 0 {
					panic("submitted original values or action changed: " + id + "; " + string(frame.Error))
				}
			} else if id == "standard-options" {
				want, _ := json.Marshal(map[string]any{"option_1": true, "option_2": true, "option_3": false, "option_4": true, "text": "  raw standard\n🙂  "})
				got, _ := json.Marshal(result.Content)
				if result.Action != "accept" || string(got) != string(want) || len(frame.Error) > 0 {
					panic("standard multiple primitive fields changed: " + string(got))
				}
			} else if id == "grouped" {
				want, _ := json.Marshal(map[string]any{"grouped-first": []string{"grouped-first-accept", "  第一条说明\n🙂  "}, "grouped-second": []string{"grouped-second-decline", "  第二条说明  "}})
				got, _ := json.Marshal(result.Content)
				if result.Action != "accept" || string(got) != string(want) || len(frame.Error) != 0 {
					panic("grouped questions changed original per-question values: " + string(got))
				}
			} else if id == "user-cancel" || id == "group-cancel" {
				if result.Action != "cancel" || len(result.Content) != 0 {
					panic("native cancellation became an answer")
				}
			} else if len(frame.Error) == 0 {
				panic("invalid native input was silently accepted: " + id)
			}
			advance()
		}
	}
}
