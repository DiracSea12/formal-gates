package harness

import (
	"bytes"
	"encoding/json"
	"reflect"
	"testing"

	"formal-gates/internal/jsondoc"
	"formal-gates/internal/mcp"
)

func TestNativeStandardPresentationKeepsSupportedSchemaAndOriginalHeader(t *testing.T) {
	for _, freeText := range []bool{false, true} {
		record := map[string]any{"method": "item/tool/requestUserInput", "questions": []any{map[string]any{"id": "original-question", "header": "原短标题", "question": "完整原问题\n\n保留正文🙂", "isOther": freeText, "options": []any{
			map[string]any{"label": "同名", "description": "第一项原说明"}, map[string]any{"label": "同名", "description": "第二项原说明"},
		}}}}
		raw := `{"choice":"2"}`
		if freeText {
			raw = `{"choice":"2","choice-text":"原备注🙂"}`
		}
		initialize := `{"id":1,"method":"initialize","params":{"capabilities":{"elicitation":{"form":{}}}}}`
		request := `{"id":2,"method":"tools/call","params":{"name":"original","arguments":{"identity":"original-call"}}}`
		reply := `{"id":"formal-gates-confirmation-1","result":{"action":"accept","content":` + raw + `}}`
		var output, diagnostics bytes.Buffer
		var selection nativeSelection
		var callErr error
		code := nativeFormRequestPeer(t, initialize, request, &output, &diagnostics, func(name string, arguments json.RawMessage, confirm func(any) error, _ json.RawMessage) (any, error) {
			if name != "original" || string(arguments) != `{"identity":"original-call"}` {
				t.Fatal("presentation changed its original operation", name, string(arguments))
			}
			selection, callErr = readNativeInteraction(record, registeredNativeImplementation(t, "codex").projectInteraction(record), func(value any) error {
				form := value.(*mcp.Form)
				original, _ := json.Marshal(form.RequestedSchema)
				err := confirm(form)
				after, _ := json.Marshal(form.RequestedSchema)
				if !bytes.Equal(original, after) || form.Message != "完整原问题\n\n保留正文🙂" {
					t.Fatal("standard transport changed the original presentation", form)
				}
				return err
			})
			return nil, callErr
		}, func(frame map[string]any) string {
			params := jsondoc.Object(frame["params"])
			schema := jsondoc.Object(params["requestedSchema"])
			field := jsondoc.Object(jsondoc.Get(schema["properties"], "choice"))
			if frame["method"] != "elicitation/create" || params["message"] != "原短标题\n\n完整原问题\n\n保留正文🙂" || len(schema) != 3 || schema["type"] != "object" || schema["title"] != nil {
				t.Fatal("standard form must retain the header through its supported message", frame)
			}
			if field["type"] != "string" || field["title"] != "原短标题" || field["oneOf"] != nil || !reflect.DeepEqual(field["enum"], []any{"1", "2"}) || !reflect.DeepEqual(field["enumNames"], []any{"同名", "同名"}) || field["description"] != "同名\n第一项原说明\n\n同名\n第二项原说明" {
				t.Fatal("standard enum lost original metadata or gained unsupported option members", field)
			}
			if note := jsondoc.Object(jsondoc.Get(schema["properties"], "choice-text")); freeText && note["title"] != "其他说明（选填）" {
				t.Fatal("the optional note does not say what it is", note)
			}
			return reply
		})
		if code != 0 || diagnostics.Len() != 0 || callErr != nil || len(selection.Responses) != 1 || !reflect.DeepEqual(selection.Responses[0].Choices, []int{2}) || freeText && selection.Responses[0].Text != "原备注🙂" {
			t.Fatal("standard presentation changed the original answer", code, diagnostics.String(), callErr, selection)
		}
	}
}
