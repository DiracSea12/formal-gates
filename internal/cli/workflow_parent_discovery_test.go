package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/app"
)

func TestClaudeParentDiscoveryFollowsNativeRecord(t *testing.T) {
	const (
		controller = "native-parent"
		unrecorded = "native invocation has no observed input"
		mismatched = "Claude native conversation identity differs"
	)
	for _, test := range []struct {
		name, session, recorded string
		operation               string
		damaged                 bool
		runs                    int
		failure                 string
	}{
		{name: "new conversation without a record", session: "new-conversation", operation: "operations"},
		{name: "recorded conversation without runs", session: "new-conversation", recorded: "new-conversation", operation: "operations"},
		{name: "resumed controller", session: controller, recorded: controller, operation: "operations", runs: 1},
		{name: "controller of a damaged run", session: controller, recorded: controller, operation: "operations", damaged: true, runs: 1},
		{name: "unrecorded controller of a damaged run", session: controller, operation: "operations", damaged: true, runs: 1},
		{name: "controller without its record", session: controller, operation: "operations", failure: unrecorded},
		{name: "record of another conversation", session: "new-conversation", recorded: "another-conversation", operation: "operations", failure: mismatched},
		{name: "controller record of another conversation", session: controller, recorded: "another-conversation", operation: "operations", failure: mismatched},
		{name: "observation without a record", session: controller, operation: "observe", failure: unrecorded},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, root, _ := claudeConsumer(t)
			if test.recorded != "" {
				row := mustJSON(t, map[string]any{"type": "user", "sessionId": test.recorded, "cwd": root, "message": map[string]any{"content": "original request"}})
				mustWriteCLI(t, filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), "projects", "workspace", test.session+".jsonl"), string(row)+"\n")
			}
			before, err := f.Show()
			if err != nil {
				t.Fatal(err)
			}
			if test.damaged {
				if err := os.Remove(filepath.Join(root, app.EngineNamespace, "native-consumer", "request.json")); err != nil {
					t.Fatal(err)
				}
			}
			call, closeConnection := serveToolConnection(t, []string{"--root", root}, false, nil)
			defer closeConnection()
			arguments := map[string]any{"operation": test.operation, "root": root, "source": map[string]any{"session": test.session}}
			if test.operation == "operations" {
				arguments["parent"] = test.session
			} else {
				arguments["runId"] = "native-consumer"
			}
			reply := call("worker", arguments)
			payload := claudePayload(t, reply)
			if payload.Error != test.failure {
				t.Fatalf("discovery changed its original failure: %q", payload.Error)
			}
			var result workflowHostFacts
			if len(payload.Result) != 0 {
				if err := json.Unmarshal(payload.Result, &result); err != nil {
					t.Fatal(err)
				}
			}
			issued := test.runs
			if test.damaged {
				issued = 0
				if !strings.Contains(payload.Text, "流程停在下面的问题") {
					t.Fatal("discovery hid its damaged run", payload.Text)
				}
			}
			if len(result.Operations) != issued || len(result.Runs) != test.runs {
				t.Fatalf("discovery returned %d operations from %d runs: %s", len(result.Operations), len(result.Runs), payload.Text)
			}
			after, err := f.Show()
			if err != nil {
				t.Fatal(err)
			}
			if claimed := after.Revision != before.Revision; claimed != (issued != 0) {
				t.Fatal("discovery claimed work for an unproven controller or lost its own", claimed)
			}
		})
	}
}
