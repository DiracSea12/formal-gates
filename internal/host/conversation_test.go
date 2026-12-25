package host

import (
	"encoding/json"
	"testing"
)

func TestConversationUsesWorkBuddyNativeSessionMetadata(t *testing.T) {
	metadata := json.RawMessage(`{"workbuddy.ai/conversationId":"session","workbuddy.ai/requestId":"request","workbuddy.ai/messageId":"message"}`)
	call, err := ReadCall(metadata, nil)
	if err != nil || call.Provider != WorkBuddy || call.Session != "session" {
		t.Fatal(call, err)
	}
}
