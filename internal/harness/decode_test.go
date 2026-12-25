package harness

import (
	"encoding/json"
	"testing"
)

func TestStrictDecodePreservesTypedNumbersAndOriginalIdentity(t *testing.T) {
	var value struct {
		Ordinal int            `json:"ordinal"`
		Payload map[string]any `json:"payload"`
	}
	if err := StrictDecode([]byte(`{"ordinal":2,"payload":{"request":9007199254740993,"count":1.25}}`), &value); err != nil {
		t.Fatal(err)
	}
	if value.Ordinal != 2 || value.Payload["request"] != json.Number("9007199254740993") || value.Payload["count"] != json.Number("1.25") {
		t.Fatal(value)
	}
}

func TestStrictDecodeRejectsAmbiguousOrExtraFields(t *testing.T) {
	for _, body := range []string{`{"value":"x","extra":1}`, `{"value":"x","value":"y"}`, `{"value":"x"} {}`} {
		var result struct {
			Value string `json:"value"`
		}
		if err := StrictDecode([]byte(body), &result); err == nil {
			t.Fatalf("accepted %s", body)
		}
	}
}
