package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"

	"formal-gates/internal/engine/testkit"
)

func TestServeNativeMetadataErrorRetainsOriginalToolResponse(t *testing.T) {
	var called atomic.Bool
	fixture := startServeFixture(t, func(context.Context, string, json.RawMessage, func(any) error, json.RawMessage) (any, error) {
		called.Store(true)
		return "unexpected", nil
	})
	fixture.send(`{"id":"invalid-native-call","method":"tools/call","params":{"name":"worker","arguments":{},"_meta":{"thread_id":42}}}`)
	testkit.WaitOutput(t, &fixture.out, `"id":"invalid-native-call",`)
	output := fixture.out.String()
	if called.Load() || !strings.Contains(output, `"isError":true`) || !strings.Contains(output, "cannot unmarshal number") {
		t.Fatal("native decoding changed the original tool error contract", output)
	}
}
