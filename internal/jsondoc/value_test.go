package jsondoc

import (
	"encoding/json"
	"testing"
)

// TestText pins how a host-controlled value is rendered inside an error
// text: strings verbatim, every other value as canonical JSON.
func TestText(t *testing.T) {
	cases := []struct {
		v    any
		want string
	}{
		{nil, "null"},
		{true, "true"},
		{"raw", "raw"},
		{json.Number("5"), "5"},
		{json.Number("1e2"), "100.0"},
		{map[string]any{"kind": "errored"}, `{"kind":"errored"}`},
		{[]any{nil, "s"}, `[null,"s"]`},
	}
	for _, tc := range cases {
		if got := Text(tc.v); got != tc.want {
			t.Fatalf("Text(%v) = %q, want %q", tc.v, got, tc.want)
		}
	}
}
