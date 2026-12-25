package acceptance_test

import (
	"formal-gates/internal/app"
	"formal-gates/internal/harness"
	"formal-gates/internal/installation"

	"os"
	"testing"

	"formal-gates/internal/engine/testkit"
)

func TestMain(m *testing.M) {
	os.Exit(testkit.RunWithIsolatedHome(m.Run))
}

// Bound concurrent full installations and native peers to avoid disk contention.
var installedSlots = make(chan struct{}, 4)

// applicationDependencies wires the installed program's native lookups that
// in-process fixture calls use, including the controller's configuration root.
func applicationDependencies() app.Dependencies {
	return app.Dependencies{ResolveInstallation: installation.ResolveRunInstallation, NativeExecutionBinding: harness.NativeBinding, NativeConfigRoot: harness.NativeConfigRoot, NativeUsageSource: harness.NativeUsageSource, WorkerTools: harness.WorkerToolDeclarations}
}
