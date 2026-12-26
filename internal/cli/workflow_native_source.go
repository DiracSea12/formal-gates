package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/installation"
	"formal-gates/internal/mcp"
	"formal-gates/internal/settings"
)

// Project discovery and activation can fail reading the registry before
// installation admission supplies its own error identity.
type workflowInstallationError struct{ error }

func (e workflowInstallationError) Unwrap() error { return e.error }

func hostDataDenied(err error) bool {
	if !errors.Is(err, os.ErrPermission) {
		return false
	}
	var registry workflowInstallationError
	if errors.Is(err, installation.ErrUnregisteredInstall) || errors.As(err, &registry) {
		return true
	}
	var denied *os.PathError
	home, homeErr := os.UserHomeDir()
	if homeErr != nil || !errors.As(err, &denied) {
		return false
	}
	relative, pathErr := filepath.Rel(filepath.Dir(settings.UserPath(home)), denied.Path)
	return pathErr == nil && filepath.IsLocal(relative)
}

// A sandboxed shell can lose access to the user's configuration or registry
// before the workflow can even read the controlling session's grant.
func shellAccessError(args []string, streams IO, err error) error {
	if len(args) == 0 || !hostDataDenied(err) {
		return err
	}
	caller, _ := workflowCaller(streams)
	descriptor, _ := host.Lookup(caller.Provider)
	if !caller.Shell || !descriptor.LendsSandbox {
		return err
	}
	var entry string
	switch args[0] {
	case "config":
		if !hasFlagArgument(args, "serve") {
			entry = "configure for the same project"
		}
	case "settings":
		if hasFlagArgument(args, "home") {
			return err
		}
		switch {
		case len(args) == 1 || strings.HasPrefix(args[1], "-") || args[1] == "show":
			entry = `settings with operation="show" and the same configuration and gates choices`
		case args[1] == "execution-options":
			entry = `settings with operation="execution-options" and the same configuration and executionNode selection`
		}
	case "workflow":
		if len(args) < 2 {
			return err
		}
		switch args[1] {
		case "start", "select":
			entry = "select_intake for the original intake"
			if hasFlagArgument(args, "precheck") {
				entry = "precheck_intake"
			}
		case "next", "show", "status":
			entry = "workflow_next for the same project and displayed run number, with any semantic choices as ordered fields"
		case "drive":
			entry = "drive for the original project and run selection"
		case "submit":
			if !hasFlagArgument(args, "worker-material") {
				entry = "workflow_next to check what is still pending before using confirm_control or confirm_conversation for the original candidate"
			}
		}
	}
	if entry == "" {
		return err
	}
	return fmt.Errorf("HOST_SANDBOX_CONFINED: %w. In the original parent session use the MCP tool %s", err, entry)
}

func workflowCaller(streams IO) (host.Call, error) {
	if streams.nativeCall != nil {
		return *streams.nativeCall, nil
	}
	source := streams.nativeSource
	if len(streams.nativeMetadata) == 0 && source == nil {
		if provider, ok := host.FromEnvironment(); ok {
			if descriptor, err := host.Lookup(provider); err == nil {
				if session := descriptor.CurrentSession(); session != "" {
					return host.Call{Provider: provider, Session: session, Shell: true}, nil
				}
			}
		}
	}
	return host.ReadCall(streams.nativeMetadata, source)
}

func workflowFeedbackSourceKey(source map[string]string) string {
	body, _ := json.Marshal(source)
	return string(body)
}

// workflowPresentation is what a repeated call says about the text the earlier
// call returned.
type workflowPresentation struct {
	// Shown is the mark of the text the user has seen.
	Shown string `json:"shown"`
	// Fixes states the changes that text was missing, in its order.
	Fixes []string `json:"fixes"`
}

type workflowNativeSource = host.CallSource

func workflowRequestSource(ctx context.Context, name string, raw, metadata json.RawMessage) (json.RawMessage, *workflowNativeSource, *app.OwnerBinding, error) {
	caller, _ := mcp.NativeCall(ctx)
	return workflowRequestSourceForCaller(name, raw, metadata, caller)
}

func workflowRequestSourceForCaller(name string, raw, metadata json.RawMessage, caller host.Call) (json.RawMessage, *workflowNativeSource, *app.OwnerBinding, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, nil, nil, err
	}
	if fields["source"] == nil {
		return raw, nil, nil, nil
	}
	if caller == (host.Call{}) {
		source, err := host.DecodeCallSource(fields["source"])
		if err != nil {
			return nil, nil, nil, err
		}
		caller, err = host.ReadCall(metadata, source)
		if err != nil {
			return nil, nil, nil, err
		}
	}
	delete(fields, "source")
	body, err := json.Marshal(fields)
	if err != nil {
		return nil, nil, nil, err
	}
	source := caller.Source
	if source.Session == "" {
		return body, &source, nil, nil
	}
	if source.Agent != "" && name != host.WorkerTool {
		return nil, nil, nil, fmt.Errorf("native child requires its original worker tool")
	}
	// Parent discovery proves its source against the runs it finds.
	if name == host.WorkerTool && string(fields["operation"]) == `"operations"` {
		return body, &source, &app.OwnerBinding{Session: source.Session}, nil
	}
	transcript, err := harness.CallSourceTranscript(caller)
	if err != nil {
		return nil, nil, nil, err
	}
	owner := &app.OwnerBinding{Session: source.Session}
	if transcript != "" {
		owner.Transcript, owner.Provider = transcript, caller.Provider
	}
	return body, &source, owner, nil
}
func (streams IO) connectionProvider() string {
	if call := streams.nativeCall; call != nil && call.Session != "" && call.Agent == "" && !call.ManagedChild {
		return call.Provider
	}
	return ""
}

func (streams IO) workflowStartController() (string, host.Call) {
	if streams.startSourceRoot == "" {
		return streams.connectionProvider(), host.Call{}
	}
	caller, err := workflowCaller(streams)
	if err != nil || caller.Session == "" || caller.Parent != "" || caller.Agent != "" {
		return "", host.Call{}
	}
	platform, err := host.Lookup(caller.Provider)
	if err == nil && platform.VerifyController != nil && platform.CallSource != nil &&
		(caller.CodeModeCorrelation || caller.Source.Transport != "" && caller.Source.Transport == platform.CallSource.Transport) {
		return caller.Provider, caller
	}
	return streams.connectionProvider(), host.Call{}
}

func (streams IO) workflowStartSettings(root, configuration string, controller host.Call) (*settings.Effective, error) {
	if controller.Provider == "" {
		return nil, nil
	}
	if streams.owner != nil && streams.owner.Session != controller.Session {
		return nil, fmt.Errorf("HOST_CONTEXT_UNAVAILABLE: the controlling conversation differs from the startup owner")
	}
	configured, err := app.StartConfiguration(root, configuration)
	if err != nil {
		return nil, err
	}
	source := configured
	if streams.startSourceRoot != "" && !vcs.SamePath(root, streams.startSourceRoot) {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		source, err = settings.Load(streams.startSourceRoot, home)
		if err != nil {
			return nil, err
		}
	}
	if err := harness.BindControllerConfig(controller, source.Values, &configured); err != nil {
		return nil, err
	}
	return &configured, nil
}
