package harness

import (
	"context"
	"fmt"
	"io"

	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

// ExecutionServices explicitly carries the engine-owned execution boundary.
// Native adapters receive the same services during ordinary turns and recovery.
type ExecutionServices struct {
	hostWorker *hostWorkerRead
	// HostProcess is the native host this service works for. A successor keeps
	// the host of the service that starts it. Zero means no host is connected.
	HostProcess     int
	ResolveWorker   func(context.Context, string, string, host.Call) (workflow.ExecutionOperation, error)
	Observed        func(context.Context, string, ...string) error
	TurnBoundary    func(context.Context, string, workflow.ExecutionObservation) (workflow.ExecutionTurnClaim, error)
	Reference       func(string) (workflow.NativeHandle, error)
	Context         func(string) (workflow.WorkerInput, error)
	WorkspacePaths  func(map[string]any) ([]string, error)
	RecordWrites    func(string, map[string]any, []string) error
	RecordToolWrite func(string, map[string]any, map[string]any) error
	AdmitWorkspace  func(string, map[string]any) (worker.WorkspaceAccess, error)
	ClaimMessage    func(string, string, bool) (*workflow.TaskMessage, error)
	ReceiptMessage  func(string, string, workflow.TaskMessageDelivery) error
	Messages        func(string, string, int) ([]workflow.TaskMessage, error)
	ReadMessage     func(string, string, string, string) error
	EvidenceWindow  func(directory, requestDigest string, project bool) (worker.WorkspaceAccess, error)
	Payload         func(string, string, workflow.TaskMessage) ([]byte, error)
}

func admitExecution(directory string, request map[string]any, services ExecutionServices) (func(), error) {
	access, err := admitWorkspace(directory, request, services)
	return access.Release, err
}

func admitWorkspace(directory string, request map[string]any, services ExecutionServices) (worker.WorkspaceAccess, error) {
	if services.AdmitWorkspace != nil {
		return services.AdmitWorkspace(directory, request)
	}
	if _, managed := request["engine"]; managed {
		return worker.WorkspaceAccess{}, fmt.Errorf("UNSUPPORTED_EXECUTION: engine admission is unavailable")
	}
	return worker.WorkspaceAccess{}, nil
}

// RunCommand serves the engine’s native subprocess and tool boundaries.
func RunCommand(args []string, in io.Reader, out, errout io.Writer, services ExecutionServices) int {
	if len(args) == 2 && args[0] == "native-interaction" {
		if err := forwardNativeInteraction(args[1], in, out); err != nil {
			fmt.Fprintln(errout, err)
			return 1
		}
		return 0
	}
	if len(args) == 2 && args[0] == "native-write" {
		return NativeWrite(args[1], in, out, errout, services)
	}
	if len(args) > 0 && args[0] == "native-tools" {
		if len(args) != 2 {
			fmt.Fprintln(errout, "harness native-tools requires the original job directory")
			return 2
		}
		return NativeTools(args[1], in, out, errout, services)
	}
	if len(args) > 0 && args[0] == "supervise" {
		if len(args) < 2 {
			fmt.Fprintln(errout, "harness supervise requires a job directory")
			return 2
		}
		return Supervise(args[1], services)
	}
	if len(args) > 0 && args[0] == "native" {
		// One native job, one process.
		// The entry's own argument check mirrors supervise's: exit 2 with a
		// note on stderr and no native-error.json.
		if len(args) < 2 {
			fmt.Fprintln(errout, "harness native requires a job directory")
			return 2
		}
		return RunNative(args[1], errout, services)
	}
	if len(args) > 0 {
		if command, found := findPlatformCommand(args[0]); found {
			if len(args)-1 != command.arguments {
				fmt.Fprintln(errout, command.usage)
				return 2
			}
			return command.run(args[1:], in, out, errout, services)
		}
	}
	fmt.Fprintln(errout, unknownNativeCommand)
	return 2
}

const unknownNativeCommand = "unknown native command"

// platformCommand is a subcommand only one platform's hooks or tools call.
// Installed hooks hold its name and arguments.
type platformCommand struct {
	name      string
	arguments int
	usage     string // the answer to any other number of arguments
	run       func(args []string, in io.Reader, out, errout io.Writer, services ExecutionServices) int
}

func findPlatformCommand(name string) (platformCommand, bool) {
	for _, entry := range host.RegisteredAdapters() {
		capability, ok := entry.(nativeCapability)
		if !ok {
			continue
		}
		for _, command := range capability.nativeBoundary().commands {
			if command.name == name {
				return command, true
			}
		}
	}
	return platformCommand{}, false
}
