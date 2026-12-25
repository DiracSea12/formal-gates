package harness

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/commandline"
	"formal-gates/internal/engine/testkit"
)

func TestNativePlatformPeerRequiresIssuedDevinConfiguration(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	peer := filepath.Join(t.TempDir(), "native-peer.exe")
	testkit.BuildBinary(t, root, "./internal/harness/testdata/native_platform_peer.go", peer)
	for _, changed := range []string{"", "subcommand", "config path", "hook command", "MCP invocation"} {
		t.Run(changed, func(t *testing.T) {
			directory := t.TempDir()
			plugin := filepath.Join(directory, "original plugin.exe")
			configPath := filepath.Join(directory, "devin-config.json")
			command := commandline.QuoteArg(plugin) + " harness devin-tool-permission " + commandline.QuoteArg(directory) + " " + commandline.QuoteArg("127.0.0.1:12345")
			arguments := []string{"harness", "native-tools", directory}
			argv := []string{"--config", configPath, "acp"}
			switch changed {
			case "subcommand":
				argv[2] = "another-command"
			case "config path":
				configPath = filepath.Join(t.TempDir(), "devin-config.json")
				argv[1] = configPath
			case "hook command":
				command = commandline.QuoteArg(plugin) + " harness devin-tool-permission " + commandline.QuoteArg(t.TempDir())
			case "MCP invocation":
				arguments[2] = t.TempDir()
			}
			config := map[string]any{"version": 1, "hooks": map[string]any{"PreToolUse": []any{map[string]any{"matcher": "", "hooks": []any{map[string]any{"type": "command", "command": command}}}}}}
			if err := writeAtomicJSON(configPath, config); err != nil {
				t.Fatal(err)
			}
			var input bytes.Buffer
			encoder := json.NewEncoder(&input)
			if err := encoder.Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}}); err != nil {
				t.Fatal(err)
			}
			if err := encoder.Encode(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": directory, "mcpServers": []any{map[string]any{"command": plugin, "args": arguments}}}}); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(peer, argv...)
			cmd.Stdin = &input
			output, err := cmd.CombinedOutput()
			if changed != "" {
				if err == nil || strings.Contains(string(output), `"sessionId"`) {
					t.Fatal("different native launch obtained an original ACP session", string(output), err)
				}
				return
			}
			if err != nil || !strings.Contains(string(output), `"sessionId":"peer-session-`) {
				t.Fatal("issued native launch could not establish its original ACP session", string(output), err)
			}
			if _, err := os.Stat(plugin); !os.IsNotExist(err) {
				t.Fatal("protocol peer executed or created a model host", err)
			}
		})
	}
}
