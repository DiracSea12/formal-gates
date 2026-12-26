package harness

import (
	"maps"
	"os"
	"slices"
	"strings"

	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
)

// taskToolServer names the MCP server that carries an execution's task tools.
// Hosts resolve servers by name, so it differs from the control server an
// installation registers for the main conversation. It is letters only because
// some hosts rewrite other characters in the tool names they report.
const taskToolServer = "gatetasks"
const taskToolPrefix = "mcp__" + taskToolServer + "__"

// nativeToolServer is the task tool server as a host session receives it.
func nativeToolServer(directory string) (map[string]any, error) {
	executable, err := os.Executable()
	if err != nil {
		return nil, err
	}
	return map[string]any{"name": taskToolServer, "command": executable, "args": []any{"harness", "native-tools", directory}, "env": []any{}, "isolation": "session"}, nil
}

// nativeToolConfiguration is the task tool server as an MCP configuration
// file, with the options the host reads from a server entry.
func nativeToolConfiguration(directory string, options map[string]any) (map[string]any, error) {
	server, err := nativeToolServer(directory)
	if err != nil {
		return nil, err
	}
	entry := map[string]any{"command": server["command"], "args": server["args"]}
	maps.Copy(entry, options)
	return map[string]any{"mcpServers": map[string]any{taskToolServer: entry}}, nil
}

// taskToolName returns the task tool a qualified MCP tool name calls.
func taskToolName(name string) (string, bool) {
	return strings.CutPrefix(name, taskToolPrefix)
}

// toolCalls reads the platform's recorded calls and gives each task tool the
// shared formal-gates namespace and its bare name, whether the host reports a
// qualified name or the server beside the tool.
func (n nativeImplementation) toolCalls(directory, identity string) ([]host.InvocationToolCall, error) {
	calls, err := n.readCalls(directory, identity)
	for i := range calls {
		if tool, owned := taskToolName(calls[i].Name); owned {
			calls[i].Namespace, calls[i].Name = "formal-gates", tool
		} else if calls[i].Namespace == taskToolServer {
			calls[i].Namespace = "formal-gates"
		}
	}
	return calls, err
}

// verifyTaskTools checks that a controlled runner started with the task tool
// server alone and offers exactly the command tool it was issued.
func verifyTaskTools(prefix string, request, acknowledgement any) error {
	servers := jsondoc.List(jsondoc.Get(acknowledgement, "mcp_servers"))
	if len(servers) != 1 || jsondoc.Get(servers[0], "name") != taskToolServer || jsondoc.Get(servers[0], "status") != "connected" {
		return &blockedError{message: prefix + "_BINDING: the original controlled runner requires its exclusive Formal Gates MCP server"}
	}
	tools := jsondoc.List(jsondoc.Get(acknowledgement, "tools"))
	offers := func(tool string) bool { return slices.Contains(tools, any(taskToolPrefix+tool)) }
	if !offers(nativeWorkspaceTool) || !offers(nativeSemanticTool) || offers(nativeCommandTool) != (jsondoc.Get(request, "nativeCommands") == true) {
		return &blockedError{message: prefix + "_BINDING: the original controlled runner did not expose its issued Formal Gates tools"}
	}
	return nil
}

// nativeToolRelayed reports whether the host's permission request for a tool
// may be relayed: a task tool the execution was issued, or a native tool its
// duty may use.
func nativeToolRelayed(directory, name string) (bool, error) {
	tool, owned := taskToolName(name)
	if !owned {
		return nativeCommandToolEligible(directory, name)
	}
	if tool == nativeCommandTool {
		declaration, err := runnerToolDeclaration(directory)
		if err != nil {
			return false, err
		}
		return declaration.offersControllerCommand(), nil
	}
	return tool == nativeWorkspaceTool || tool == nativeSemanticTool, nil
}
