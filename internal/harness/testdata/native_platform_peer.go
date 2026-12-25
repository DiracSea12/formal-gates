package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"formal-gates/internal/commandline"
)

var valueKey, version string

// The peer binds its native output and usage to the original prompt and identity.
func main() {
	if len(os.Args) == 4 && os.Args[1] == "harness" && os.Args[2] == "native" {
		runSelection(os.Args[3])
		return
	}
	if len(os.Args) == 2 && os.Args[1] == "acp" {
		runACP("")
		return
	}
	if len(os.Args) == 4 && os.Args[1] == "--config" && os.Args[3] == "acp" {
		runACP(os.Args[2])
		return
	}
	if len(os.Args) != 2 {
		panic("expected original prompt")
	}
	prompt, identity := os.Args[1], "peer-session-"+strconv.Itoa(os.Getpid())
	output, err := strconv.Atoi(version)
	if err != nil {
		panic(err)
	}
	if err := json.NewEncoder(os.Stdout).Encode(map[string]any{"identity": identity, valueKey: prompt, "input": len(prompt), "output": output}); err != nil {
		panic(err)
	}
	fmt.Fprintln(os.Stderr, "stderr-"+prompt)
}

func runSelection(directory string) {
	body, err := os.ReadFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		panic(err)
	}
	var request struct {
		Provider         string
		PackageRoot      string `json:"package_root"`
		Workspace        string
		ReadOnly         bool `json:"read_only"`
		Probe            bool
		SelectionOptions bool   `json:"selection_options"`
		SelectionModel   string `json:"selection_model"`
		Native           map[string]string
	}
	if err := json.Unmarshal(body, &request); err != nil || request.Provider != "codex" || !request.ReadOnly || !request.Probe || !request.SelectionOptions || !filepath.IsAbs(request.PackageRoot) {
		panic("original selection request is required")
	}
	workspace, err := os.Getwd()
	if err != nil || workspace != request.Workspace {
		panic("selection workspace differs")
	}
	if err := os.WriteFile(request.Native["fixtureTrace"], body, 0600); err != nil {
		panic(err)
	}
	if err := json.NewEncoder(os.Stdout).Encode(map[string]any{
		"selection_native":  request.Native,
		"selection_options": map[string]any{"models": []any{map[string]any{"value": request.SelectionModel, "label": request.Provider}}, "source": request.PackageRoot},
	}); err != nil {
		panic(err)
	}
}

// The ACP peer uses its supplied MCP server to submit the issued review.
// Each original request produces its own session and semantic body.
func runACP(configPath string) {
	decoder, encoder := json.NewDecoder(os.Stdin), json.NewEncoder(os.Stdout)
	identity := "peer-session-" + strconv.Itoa(os.Getpid())
	model := "local-peer"
	formAvailable := false
	configOptions := func() map[string]any {
		return map[string]any{"configOptions": []any{map[string]any{
			"id": "model", "currentValue": model,
			"options": []any{map[string]any{"value": "local-peer"}, map[string]any{"value": "local-peer-form"}},
		}}}
	}
	var server struct {
		Command string
		Args    []string
	}
	for {
		var frame struct {
			ID     json.RawMessage
			Method string
			Params json.RawMessage
		}
		if err := decoder.Decode(&frame); err != nil {
			return
		}
		if len(frame.ID) == 0 {
			continue
		}
		var result any
		switch frame.Method {
		case "initialize":
			var params struct {
				ProtocolVersion    int
				ClientCapabilities struct {
					Elicitation map[string]json.RawMessage
				}
			}
			if err := json.Unmarshal(frame.Params, &params); err != nil || params.ProtocolVersion != 1 {
				panic("original ACP protocol version differs")
			}
			_, formAvailable = params.ClientCapabilities.Elicitation["form"]
			result = map[string]any{"protocolVersion": 1}
		case "session/new":
			var params struct {
				Cwd        string
				McpServers []json.RawMessage
			}
			if err := json.Unmarshal(frame.Params, &params); err != nil || len(params.McpServers) != 1 {
				panic("original ACP MCP server is required")
			}
			if err := json.Unmarshal(params.McpServers[0], &server); err != nil || server.Command == "" {
				panic("original MCP launch is required")
			}
			if configPath != "" {
				verifyACPConfiguration(configPath, server.Command, server.Args)
			}
			created := configOptions()
			created["sessionId"] = identity
			result = created
		case "session/set_config_option":
			var params struct{ SessionID, ConfigID, Value string }
			if err := json.Unmarshal(frame.Params, &params); err != nil || !formAvailable || params.SessionID != identity || params.ConfigID != "model" || params.Value != "local-peer-form" {
				panic("original ACP model selection differs")
			}
			model = params.Value
			result = configOptions()
		case "session/prompt":
			var params struct {
				SessionID string
				Prompt    []struct{ Type, Text string }
			}
			if err := json.Unmarshal(frame.Params, &params); err != nil || params.SessionID != identity || len(params.Prompt) != 1 || params.Prompt[0].Type != "text" {
				panic("original ACP input identity differs")
			}
			digest := sha256.Sum256([]byte(params.Prompt[0].Text))
			message := fmt.Sprintf("Original input %x", digest)
			if model == "local-peer-form" {
				for _, field := range []string{"label", "note"} {
					message += "\n" + readACPForm(decoder, encoder, identity, field)
				}
			}
			arguments := map[string]any{"findings": []any{}, "message": message}
			request, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": identity, "method": "tools/call", "params": map[string]any{"name": "submit_semantics", "arguments": arguments}})
			if err != nil {
				panic(err)
			}
			command := exec.Command(server.Command, server.Args...)
			command.Stdin = bytes.NewReader(append(request, '\n'))
			var diagnostic bytes.Buffer
			command.Stderr = &diagnostic
			response, err := command.Output()
			if err != nil {
				panic(fmt.Sprintf("original MCP call: %v %s", err, diagnostic.String()))
			}
			var reply struct {
				ID     string
				Result struct{ IsError bool }
				Error  any
			}
			if err := json.Unmarshal(response, &reply); err != nil || reply.ID != identity || reply.Error != nil || reply.Result.IsError {
				panic("original semantic submission failed: " + string(response))
			}
			result = map[string]any{"stopReason": "end_turn"}
		default:
			panic("unexpected original ACP method: " + frame.Method)
		}
		if err := encoder.Encode(map[string]any{"jsonrpc": "2.0", "id": frame.ID, "result": result}); err != nil {
			panic(err)
		}
	}
}

func readACPForm(decoder *json.Decoder, encoder *json.Encoder, session, field string) string {
	id := session + "-" + field
	question := map[string]any{
		"jsonrpc": "2.0", "id": id, "method": "elicitation/create",
		"params": map[string]any{
			"sessionId": session, "toolCallId": id + "-tool", "message": "Original " + field, "mode": "form",
			"requestedSchema": map[string]any{
				"type": "object", "required": []string{field},
				"properties": map[string]any{field: map[string]any{"type": "string", "title": field}},
			},
		},
	}
	if err := encoder.Encode(question); err != nil {
		panic(err)
	}
	var reply struct {
		ID     string
		Method string
		Error  json.RawMessage
		Result struct {
			Action  string
			Content map[string]string
		}
	}
	if err := decoder.Decode(&reply); err != nil || reply.ID != id || reply.Method != "" || len(reply.Error) != 0 ||
		reply.Result.Action != "accept" || len(reply.Result.Content) != 1 || reply.Result.Content[field] == "" {
		panic(fmt.Sprintf("original ACP form response differs: %+v %v", reply, err))
	}
	return reply.Result.Content[field]
}

func verifyACPConfiguration(configPath, command string, arguments []string) {
	if len(arguments) != 3 || arguments[0] != "harness" || arguments[1] != "native-tools" || !filepath.IsAbs(arguments[2]) || !filepath.IsAbs(configPath) || filepath.Clean(configPath) != filepath.Join(filepath.Clean(arguments[2]), "devin-config.json") {
		panic("original ACP invocation configuration is required")
	}
	body, err := os.ReadFile(configPath)
	if err != nil {
		panic(err)
	}
	var config struct {
		Version int
		Hooks   struct {
			PreToolUse []struct {
				Matcher string
				Hooks   []struct{ Type, Command string }
			}
		}
	}
	if err := json.Unmarshal(body, &config); err != nil || config.Version != 1 || len(config.Hooks.PreToolUse) != 1 || config.Hooks.PreToolUse[0].Matcher != "" || len(config.Hooks.PreToolUse[0].Hooks) != 1 {
		panic("original ACP permission hook is required")
	}
	hook := config.Hooks.PreToolUse[0].Hooks[0]
	expected := commandline.QuoteArg(command) + " harness devin-tool-permission " + commandline.QuoteArg(arguments[2]) + " "
	endpoint := strings.TrimPrefix(hook.Command, expected)
	endpoint = strings.Trim(endpoint, "\"")
	host, _, endpointErr := net.SplitHostPort(endpoint)
	if hook.Type != "command" || !strings.HasPrefix(hook.Command, expected) || endpointErr != nil || host != "127.0.0.1" {
		panic("original ACP permission hook differs from its invocation")
	}
}
