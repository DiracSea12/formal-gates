package harness

import (
	"encoding/json"
	"reflect"
	"testing"

	"formal-gates/internal/host"
)

// The runner reads the grant exactly as the engine signed it into the request
// binding and wrote it to native-request.json.
func TestRunnerReadsTheGrantTheEngineSigned(t *testing.T) {
	controller := host.Grant{Write: host.WriteAll, Read: host.ReadAll, Network: host.NetworkOff, Escalation: host.EscalationAsk}
	for _, signed := range []host.ExecutionGrant{
		{Method: host.GrantExecutor, Controller: controller, Executor: &host.ExecutorLevel{Sandbox: "read-only", Approval: "never", Grant: host.Grant{Write: host.WriteNone}}},
		{Method: host.GrantHandoff, Controller: controller, Handoff: &host.CommandHandoff{Provider: host.DeepSeek, Parent: "original-parent", Policy: "workspace", EditChecks: true}},
		{Method: host.GrantConfinement, Controller: controller, Confinement: &host.Confinement{Argv: []string{"codex.exe", "sandbox", "--sandbox-state-json", `{"permissionProfile":{"type":"managed"}}`, "--"}}},
		{Method: host.GrantInherit, Controller: controller, Confinement: &host.Confinement{Argv: []string{"DSH Desktop.exe", "runner.js", "--mode", "read-only", "--"}, Environment: map[string]string{"ELECTRON_RUN_AS_NODE": "1"}}},
	} {
		body, err := json.Marshal(map[string]any{"binding": map[string]any{"provider": "dsh", host.ExecutionGrantField: &signed}})
		if err != nil {
			t.Fatal(err)
		}
		var request any
		if err := json.Unmarshal(body, &request); err != nil {
			t.Fatal(err)
		}
		if read := signedGrant(request); !reflect.DeepEqual(read, signed) {
			t.Fatalf("the runner read %+v from the signed %+v", read, signed)
		}
	}
	if read := signedGrant(map[string]any{"binding": map[string]any{"provider": "dsh"}}); read.Method != "" {
		t.Fatalf("an unsigned request read a grant: %+v", read)
	}
}
