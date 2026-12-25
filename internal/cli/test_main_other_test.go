//go:build !windows

package cli

import (
	"formal-gates/internal/engine/testkit"
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	if os.Getenv("FORMAL_GATES_REPAIR_PROGRAM_PEER") == "1" {
		os.Exit(repairProgramPeer())
	}
	if os.Getenv("FORMAL_GATES_WORKFLOW_SUPERVISOR_PEER") == "1" {
		os.Exit(workflowSupervisorPeer())
	}
	testkit.IsolateHostEnvironment()
	os.Exit(testkit.RunWithIsolatedHome(m.Run))
}
