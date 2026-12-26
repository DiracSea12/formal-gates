package harness

import (
	"encoding/json"
	"fmt"

	"formal-gates/internal/engine/worker"
)

// DeclaredArguments leaves out the blank fields of a tool call that its input
// schema does not declare, and refuses the others.
func DeclaredArguments(raw json.RawMessage, schema map[string]any) (json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	properties, received := schema["properties"].(map[string]any), len(fields)
	for name, field := range fields {
		if properties[name] != nil {
			continue
		}
		var value any
		if err := json.Unmarshal(field, &value); err != nil {
			return nil, err
		}
		if worker.Blank(value) {
			delete(fields, name)
		} else if properties["arguments"] != nil {
			return nil, fmt.Errorf("unknown field %q; put it in arguments", name)
		} else {
			return nil, fmt.Errorf("unknown field %q", name)
		}
	}
	if len(fields) == received {
		return raw, nil
	}
	return json.Marshal(fields)
}
