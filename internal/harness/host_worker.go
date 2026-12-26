package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"formal-gates/internal/atomicfile"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
	"formal-gates/internal/mcp"
)

const hostWorkerSubmitOperation = worker.HostWorkerSubmitOperation
const hostWorkerInputOperation = "input"

type hostWorkerRead struct {
	caller        host.Call
	directory     string
	request       any
	requestDigest string
	reference     host.Invocation
	thread        host.InvocationThread
	turn          host.InvocationTurn
	nativeError   error
}

func hostWorkerReadFor(directory string, services ExecutionServices) *hostWorkerRead {
	read := services.hostWorker
	if read != nil && read.directory == directory {
		return read
	}
	return nil
}

// withHostWorkerRead lets the checks for one result use the same native read.
func withHostWorkerRead(read hostWorkerRead, services ExecutionServices) ExecutionServices {
	if hostWorkerReadFor(read.directory, services) == nil {
		services.hostWorker = &read
	}
	return services
}

func isHostExecution(directory string, services ExecutionServices) bool {
	if hostWorkerReadFor(directory, services) != nil {
		return true
	}
	if services.Reference == nil {
		return false
	}
	handle, err := services.Reference(directory)
	if err != nil {
		return false
	}
	ref, err := host.ReadChildInvocation(handle.Provider, handle.Payload)
	return err == nil && ref.Parent != ""
}

func readHostWorker(directory string, services ExecutionServices) (hostWorkerRead, error) {
	if read := hostWorkerReadFor(directory, services); read != nil {
		return *read, nil
	}
	var read hostWorkerRead
	if services.Reference == nil {
		return read, fmt.Errorf("original execution reference capability is unavailable")
	}
	handle, err := services.Reference(directory)
	if err != nil {
		return read, err
	}
	if handle.Empty() {
		return read, host.ErrUnregisteredWorkerExecution
	}
	ref, err := host.ReadChildInvocation(handle.Provider, handle.Payload)
	if err != nil {
		return read, err
	}
	err = read.load(directory, handle, ref)
	return read, err
}

func (read *hostWorkerRead) load(directory string, handle workflow.NativeHandle, ref host.Invocation) error {
	read.directory = directory
	var err error
	read.request, read.requestDigest, err = readSignedNativeRequest(directory)
	if err != nil {
		return err
	}
	read.thread, read.turn, err = observeHostWorker(handle, ref, read.request, read)
	read.reference = ref
	return err
}

func observeHostWorker(handle workflow.NativeHandle, ref host.Invocation, request any, sampled *hostWorkerRead) (host.InvocationThread, host.InvocationTurn, error) {
	descriptor, err := host.Lookup(handle.Provider)
	if err != nil || descriptor.ID != ref.Provider || ref.Parent == "" {
		return host.InvocationThread{}, host.InvocationTurn{}, fmt.Errorf("host worker original provider or parent differs from its native source")
	}
	var thread host.InvocationThread
	var turn host.InvocationTurn
	if sampled != nil && sampled.reference == ref {
		thread, turn, err = sampled.thread, sampled.turn, sampled.nativeError
	} else {
		thread, turn, err = ref.Observe()
	}
	if err == nil {
		err = checkNativeChildConfiguration(thread, turn, descriptor.ID, jsondoc.Text(jsondoc.Get(request, "workspace")), nativeSelectionString(jsondoc.Get(request, "model")), nativeSelectionString(jsondoc.Get(request, "reasoning_effort")))
	}
	return thread, turn, err
}

func checkNativeChildConfiguration(thread host.InvocationThread, turn host.InvocationTurn, provider, workspace, model, effort string) error {
	if descriptor, err := host.Lookup(provider); err == nil && descriptor.Children != nil && descriptor.Children.ReportsWorkspace {
		if !filepath.IsAbs(thread.Workspace) || !vcs.SamePath(thread.Workspace, workspace) {
			return fmt.Errorf("native child workspace differs from its original request")
		}
	}
	return turn.CheckSelection(provider, model, effort)
}

func hostWorkerInvocation(directory string, services ExecutionServices) (host.Invocation, host.InvocationTurn, error) {
	read, err := readHostWorker(directory, services)
	return read.reference, read.turn, err
}

// OpenHostWorker binds a single call to the application's verified request.
// The application resolves the operation from its registered caller; the live
// native turn and selection are checked before any child tool is used.
func OpenHostWorker(operation workflow.ExecutionOperation, caller host.Call) (*hostWorkerRead, error) {
	handle := operation.Reference
	ref, err := host.ReadChildInvocation(handle.Provider, handle.Payload)
	if err != nil {
		return nil, err
	}
	request, err := jsondoc.Decode(operation.Request)
	if err != nil {
		return nil, err
	}
	read := &hostWorkerRead{caller: caller, directory: operation.Directory, reference: ref, request: request, requestDigest: operation.RequestDigest}
	read.thread, read.turn, err = observeHostWorker(handle, ref, request, nil)
	if err != nil {
		return nil, err
	}
	if caller.Workspace != "" && !vcs.SamePath(read.turn.Workspace, caller.Workspace) {
		return nil, fmt.Errorf("host worker differs from its signed request or workspace")
	}
	if read.turn.State != "running" || caller.Turn != "" && read.turn.ID != caller.Turn {
		return nil, fmt.Errorf("host worker tool requires its original running native child")
	}
	return read, nil
}

// IsHostWorkerOperation identifies requests resolved against the registered worker.
func IsHostWorkerOperation(operation string) bool {
	switch operation {
	case hostWorkerInputOperation, nativeWorkspaceTool, hostWorkerSubmitOperation:
		return true
	}
	return false
}

func (read *hostWorkerRead) InvokeTool(ctx context.Context, operation string, arguments json.RawMessage, services ExecutionServices) (any, error) {
	caller := read.caller
	tools, _, err := openNativeWorkspaceTools(read.directory, withHostWorkerRead(*read, services))
	if err != nil {
		return nil, err
	}
	defer tools.leaveExecutionWindow()
	tools.callID = caller.CallID
	var value any
	var callErr error
	switch operation {
	case hostWorkerSubmitOperation:
		value, callErr = tools.invokeCall(ctx, nativeSemanticTool, arguments)
	case nativeWorkspaceTool:
		value, callErr = tools.invokeCall(ctx, nativeWorkspaceTool, arguments)
	case nativeCommandTool:
		if caller.CallID == "" || caller.Turn == "" {
			return nil, fmt.Errorf("worker command requires its original native turn and call")
		}
		value, callErr = tools.invokeNativeCommand(ctx, true, arguments)
	default:
		return nil, fmt.Errorf("unknown host worker operation %s", operation)
	}
	// Commands and edit checks can release the window to wait on another process.
	if tools.access.Release == nil {
		tools.services = services
	}
	if callErr == nil && services.Messages != nil {
		if result, ok := value.(map[string]any); ok && result["messages"] == nil {
			messages, err := tools.supplementaryMessages(caller.Session)
			if err != nil {
				result["supplementary"] = map[string]any{"error": err.Error()}
			} else if len(messages) != 0 {
				result["supplementary"] = map[string]any{"messages": tools.messageEntries(messages)}
			}
		}
	}
	return value, recordHostWorkerCall(tools, operation, caller, arguments, value, callErr, nil)
}

func recordHostWorkerCall(tools *nativeWorkspaceTools, operation string, caller host.Call, arguments json.RawMessage, value any, callErr error, form *mcp.Form) error {
	request, err := json.Marshal(map[string]any{"method": "workflow/worker", "params": map[string]any{"operation": operation, "session": caller.Session, "caller": caller, "execution": tools.execution, "arguments": arguments}})
	if err != nil {
		return err
	}
	result := map[string]any{"isError": callErr != nil, "value": value}
	if callErr != nil {
		result["error"] = callErr.Error()
	}
	if form != nil {
		result["form"] = form
	}
	if err := tools.recordCall(request, result); err != nil {
		return err
	}
	return callErr
}

// StoppingChildReply answers the hook a host runs before its child stops. A
// granted continuation keeps the child working; an empty reply lets it stop.
func StoppingChildReply(provider string, directive workflow.ExecutionTurnDirective) (map[string]any, error) {
	descriptor, err := host.Lookup(provider)
	if err != nil || directive.Disposition != workflow.ExecutionTurnResume {
		return map[string]any{}, err
	}
	return host.ContinueTurn(nativeRetryPrompt(descriptor.ManifestName, directive.RetryOf, directive.Reason)), nil
}

// HostWorkerResultSource captures stopped original child facts and managed
// evidence. It never creates process, exit or app-server acknowledgements.
func HostWorkerResultSource(directory string, services ExecutionServices) (map[string]any, error) {
	read, err := readHostWorker(directory, services)
	if err != nil {
		return nil, err
	}
	ref, turn := read.reference, read.turn
	if !hostStoppedTurn(turn) {
		return nil, fmt.Errorf("host worker original turn is %s", turn.State)
	}
	descriptor, err := host.Lookup(ref.Platform())
	if err != nil {
		return nil, err
	}
	provider := descriptor.InstallName
	services = withHostWorkerRead(read, services)
	if value, err := readJSONFile(filepath.Join(directory, "source.json")); err == nil {
		source := jsondoc.Object(value)
		_, err := hostWorkerSubmission(provider, directory, source, services)
		return source, err
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	submission, err := submittedToolFacts(directory, "", services)
	if err != nil {
		return nil, err
	}
	facts, err := nativePathEvidence(directory, string(submission.fact().Content), true, services)
	if err != nil {
		return nil, err
	}
	toolFiles, err := nativeToolEvidenceFiles(directory, submission.facts)
	if err != nil {
		return nil, err
	}
	names := append(hostWorkerEvidence(descriptor.Children), toolFiles...)
	if facts != nil {
		names = append(names, nativePathsFile)
	}
	files, err := nativeFileProofs(directory, names)
	if err != nil {
		return nil, err
	}
	source := map[string]any{"source": "host", "provider": provider, "identity": ref.Session, "host": ref, "turn": turn, "transcript": ref.Transcript, "files": files}
	if facts != nil {
		source["effects"] = facts
	}
	body, err := jsondoc.CanonicalBody(source)
	if err != nil {
		return nil, err
	}
	plain, err := jsondoc.Decode(body)
	if err != nil {
		return nil, err
	}
	source = jsondoc.Object(plain)
	if err := atomicfile.Publish(filepath.Join(directory, "source.json"), body, 0600, false); err != nil {
		return nil, err
	}
	return source, nil
}

// The host supplies the request, any captured session and usage events
// for hosts that keep none in their own record.
func hostWorkerEvidence(children *host.ChildWorkers) []string {
	names := []string{"native-request.json"}
	if children.CapturedSession {
		names = append(names, "native-session.jsonl")
	}
	if !children.UsageInHostRecord {
		names = append(names, "native-events.jsonl")
	}
	return names
}

func hostWorkerSource(provider, directory string, source map[string]any, services ExecutionServices) (hostWorkerRead, error) {
	read, err := readHostWorker(directory, services)
	if err != nil {
		return hostWorkerRead{}, err
	}
	ref, turn := read.reference, read.turn
	raw, err := json.Marshal(source["turn"])
	var captured host.InvocationTurn
	if err != nil || json.Unmarshal(raw, &captured) != nil || len(captured.Tools) > len(turn.Tools) {
		return hostWorkerRead{}, fmt.Errorf("host result differs from original native child facts")
	}
	// Native history can append facts after a turn stops; captured facts must remain an exact prefix.
	observed := turn
	observed.Tools = turn.Tools[:len(captured.Tools)]
	if len(captured.Tools) == 0 {
		observed.Tools = captured.Tools
	}
	descriptor, err := host.Lookup(provider)
	if err != nil || descriptor.ID != ref.Platform() || source["provider"] != provider || source["source"] != "host" || source["identity"] != ref.Session || !hostStoppedTurn(turn) || !hostEvidenceEqual(source["host"], ref) || !hostEvidenceEqual(source["turn"], observed) {
		return hostWorkerRead{}, fmt.Errorf("host result differs from original native child facts")
	}
	for name, expected := range jsondoc.Object(source["files"]) {
		proof, err := fileProofOf(filepath.Join(directory, name))
		if err != nil || !jsondoc.ValuesEqual(proof, expected) {
			return hostWorkerRead{}, fmt.Errorf("host worker original %s evidence differs", name)
		}
	}
	for _, name := range append(hostWorkerEvidence(descriptor.Children), nativeToolRecords...) {
		if jsondoc.Get(source["files"], name) == nil {
			return hostWorkerRead{}, fmt.Errorf("host worker original %s proof is missing", name)
		}
	}
	return read, nil
}

func hostWorkerSubmission(provider, directory string, source map[string]any, services ExecutionServices) (*nativeSubmission, error) {
	read, err := hostWorkerSource(provider, directory, source, services)
	if err != nil {
		return nil, err
	}
	services = withHostWorkerRead(read, services)
	submission, err := submittedToolFacts(directory, "", services)
	if err != nil {
		return nil, err
	}
	paths, err := nativePathEvidence(directory, string(submission.fact().Content), false, services)
	if err != nil {
		return nil, err
	}
	if paths != nil && !hostEvidenceEqual(source["effects"], paths) {
		return nil, fmt.Errorf("host worker original terminal paths differ")
	}
	if paths != nil && jsondoc.Get(source["files"], nativePathsFile) == nil {
		return nil, fmt.Errorf("host worker original terminal paths proof is missing")
	}
	return submission, nil
}

func hostEvidenceEqual(a, b any) bool {
	left, err := jsondoc.CanonicalBody(a)
	if err != nil {
		return false
	}
	right, err := jsondoc.CanonicalBody(b)
	return err == nil && bytes.Equal(left, right)
}

func hostStoppedTurn(turn host.InvocationTurn) bool {
	switch turn.State {
	case "completed", "failed", "aborted", "interrupted", "forked":
		return true
	default:
		return false
	}
}
