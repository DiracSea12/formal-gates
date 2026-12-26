package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
	"formal-gates/internal/settings"
)

// nativeImplementation is the execution boundary for one native provider.
type nativeImplementation struct {
	nativePaths
	options           []nativeOptionRule
	commands          []platformCommand
	login             nativeLogin
	recordEvidence    func(operation workflow.ExecutionOperation, record NativeEvidenceRecord, hostProcess int) (map[string]any, error)
	observeChild      func(workflow.ExecutionOperation, workflow.ExecutionObservation, host.Invocation, *hostWorkerRead, []byte) (workflow.ExecutionObservation, error)
	recordedMessage   func(workflow.ExecutionOperation) (workflow.ExecutionObservation, []byte, error)
	startDeferral     func(workflow.ExecutionOperation, string, *host.Call, host.Descriptor) (bool, error)
	readInterruption  func(string, map[string]any) (turn, reason string)
	verifyFrozenWrite func(directory, workspace string, receipt nativeToolFact) bool
	readTurn          func(workflow.ExecutionOperation, workflow.ExecutionObservation, ExecutionServices) (workflow.ExecutionObservation, error)
	toolTurn          func(ctx context.Context, directory, tool string, metadata json.RawMessage, expectedTurn string) (string, error)
	controllerInput   *nativeControllerToolInput
	configRoot        nativeSetting
	cleanup           func(string) error
	verifySource      func(directory string, source any, services ExecutionServices) (*nativeSubmission, error)
	continuation      func(directory, identity string) (workflow.NativeHandle, error)
	verifyStart       func(request, acknowledgement any, identity string) error
	readCalls         func(directory, identity string) ([]host.InvocationToolCall, error)
	inputFailures     func(directory, identity string) ([]nativeInputFailure, error)
	interactionSpec   func(method string, record map[string]any) *nativeInteractionSpec
	usageSource       func(directory, identity string, request any) (string, error)
	executionUsage    func(directory string, transcript []byte, sample func(string) ([]byte, error)) (host.Usage, error)
	messageReceipts   func(workflow.ExecutionOperation, ExecutionServices) error
	// execute answers a probe with its findings. An execution returns once the
	// host is done and leaves its evidence in directory for observe.
	execute func(request any, directory string, probe bool, services ExecutionServices) (map[string]any, error)
	// observe reads the completed execution's result from that evidence alone.
	observe func(directory string, services ExecutionServices) (map[string]any, error)
}

type nativeControllerToolInput struct {
	hookField string
	bind      func(context.Context, string, string, json.RawMessage, json.RawMessage) (json.RawMessage, string, string, error)
}

func semanticToolTurn(read func(string, json.RawMessage, string) (string, error)) func(context.Context, string, string, json.RawMessage, string) (string, error) {
	return func(_ context.Context, directory, tool string, metadata json.RawMessage, expectedTurn string) (string, error) {
		if tool != nativeSemanticTool && tool != nativeCommandTool {
			return "", nil
		}
		return read(directory, metadata, expectedTurn)
	}
}

// nativePlatforms lists every built-in platform; each declaration is in the
// platform's own file.
var nativePlatforms = []nativeImplementation{
	dshNative,
	zcodeNative,
	claudeNative,
	codexNative,
	workbuddyNative,
	cursorNative,
	devinNative,
}

// Builtin composition extends the original host objects with native transport.
func init() {
	for _, implementation := range nativePlatforms {
		base, err := host.LookupAdapter(implementation.provider)
		if err != nil {
			panic(err)
		}
		descriptor := base.HostDescriptor()
		descriptor.ReadExecutionUsage = implementation.executionUsage
		if err := registerNativePlatform(descriptor, implementation); err != nil {
			panic(err)
		}
	}
}

type nativePlatform struct {
	*host.Descriptor
	implementation nativeImplementation
}

func (p *nativePlatform) nativeBoundary() nativeImplementation {
	return p.implementation
}

func (p *nativePlatform) ResolveNativePaths(native, sources map[string]string) error {
	return p.implementation.resolve(native, sources)
}

type nativeCapability interface {
	host.Adapter
	nativeBoundary() nativeImplementation
}

func registerNativePlatform(descriptor *host.Descriptor, implementation nativeImplementation) error {
	if implementation.verifySource == nil {
		implementation.verifySource = func(directory string, source any, services ExecutionServices) (*nativeSubmission, error) {
			return verifyNativeSource(directory, source, implementation.provider, services)
		}
	}
	return host.Register(&nativePlatform{descriptor, implementation})
}

func nativeImplementationFor(provider string) (nativeImplementation, error) {
	if entry, err := host.LookupAdapter(provider); err == nil {
		if capability, ok := entry.(nativeCapability); ok && capability.HostDescriptor().InstallName == provider {
			return capability.nativeBoundary(), nil
		}
	}
	names := []string{}
	for _, entry := range host.RegisteredAdapters() {
		if capability, ok := entry.(nativeCapability); ok {
			names = append(names, capability.HostDescriptor().InstallName)
		}
	}
	return nativeImplementation{}, &blockedError{message: fmt.Sprintf("UNSUPPORTED_NATIVE_HOST: %s; execution adapters: %s", provider, strings.Join(names, ", "))}
}
func nativeInitAcknowledgement(_ any, acknowledgement any, identity string) error {
	if jsondoc.Get(acknowledgement, "type") != "system" || jsondoc.Get(acknowledgement, "subtype") != "init" || jsondoc.Get(acknowledgement, "session_id") != identity {
		return fmt.Errorf("native init acknowledgement differs")
	}
	return nil
}

// NativeBinding uses the existing host registry's capture and proof validation.
func NativeBinding(provider string, config settings.Values) (map[string]any, error) {
	impl, err := nativeImplementationFor(provider)
	if err != nil {
		return nil, err
	}
	binding, err := impl.binding(config)
	if err != nil {
		return nil, err
	}
	if err := impl.validateBinding(binding); err != nil {
		return nil, err
	}
	return binding, nil
}

// NativeConfigRoot resolves the provider's own configuration directory.
// Platforms without a configuration-directory capability return an empty path.
func NativeConfigRoot(provider string, values settings.Values) (string, error) {
	adapter, err := host.LookupAdapter(provider)
	if err != nil {
		return "", err
	}
	capability, ok := adapter.(nativeCapability)
	if !ok || capability.nativeBoundary().configRoot.name == "" {
		return "", nil
	}
	implementation := capability.nativeBoundary()
	chosenHome := values.Native[implementation.provider+"Home"]
	home, _, err := nativeUserHome(chosenHome)
	if err != nil {
		return "", err
	}
	setting := implementation.configRoot
	root, _ := setting.inHome(implementation.provider, values.Native[setting.name], home, chosenHome != "")
	return root, nil
}

// CallSourceTranscript resolves the original parent with the selected
// adapter's transcript contract and native configuration root.
func CallSourceTranscript(call host.Call) (string, error) {
	descriptor, err := host.Lookup(call.Provider)
	if err != nil {
		return "", err
	}
	policy := descriptor.CallSource
	if policy == nil || policy.Transcript == nil {
		return "", nil
	}
	root, err := NativeConfigRoot(call.Provider, settings.Values{})
	if err != nil {
		return "", err
	}
	return policy.Transcript(root, call.Source.Session)
}

// VerifyController reads the host's original caller source; an undeclared
// capability supplies no controller evidence.
func VerifyController(call host.Call, values settings.Values) (bool, error) {
	_, controller, err := controllerConfig(call, values)
	return controller, err
}

// BindControllerConfig freezes the proved conversation's record directory in
// the settings used for its native children and controller operations.
func BindControllerConfig(call host.Call, source settings.Values, target *settings.Effective) error {
	root, controller, err := controllerConfig(call, source)
	if err != nil {
		return fmt.Errorf("HOST_CONTEXT_UNAVAILABLE: cannot verify the original controlling conversation: %w", err)
	}
	if !controller || root == "" {
		return fmt.Errorf("HOST_CONTEXT_UNAVAILABLE: the original controlling conversation was not found in its native configuration")
	}
	field := call.Provider + "ConfigRoot"
	target.Values.Native[field], target.Sources[field] = root, "original controlling conversation"
	return nil
}

func controllerConfig(call host.Call, values settings.Values) (string, bool, error) {
	descriptor, err := host.Lookup(call.Provider)
	if err != nil {
		return "", false, err
	}
	if descriptor.VerifyController == nil {
		return "", false, nil
	}
	root, err := NativeConfigRoot(call.Provider, values)
	if err != nil {
		return "", false, err
	}
	controller, err := descriptor.VerifyController(call, root)
	return root, controller, err
}
