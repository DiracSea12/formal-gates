package harness

import (
	"encoding/json"
	"strings"
	"testing"

	"formal-gates/internal/engine/worker"
)

func TestHostWorkerOffersReadOnlySupplementaryMessagePages(t *testing.T) {
	body, err := json.Marshal(nativeWorkspaceToolSchema(true, &worker.Material{}))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), `"const":"message"`) {
		t.Fatal("the original host worker cannot select its supplementary text through managed workspace tools")
	}
}
