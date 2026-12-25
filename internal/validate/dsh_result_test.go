package validate_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"formal-gates/internal/harness"
)

func init() {
	if os.Getenv("FORMAL_GATES_DSH_RESULT_PEER") == "1" {
		if len(os.Args) > 1 && os.Args[1] == "hook" {
			fmt.Print("{}")
			os.Exit(0)
		}
		dshResultPeer()
		os.Exit(0)
	}
}

type dshResultReply struct {
	Operation string         `json:"operation"`
	Token     string         `json:"token"`
	Caller    string         `json:"caller"`
	UserReply map[string]any `json:"userReply"`
	Submitted bool           `json:"submitted"`
}

func dshResultPeer() {
	prefix := fmt.Sprintf("%s-%d", os.Getenv("FORMAL_GATES_DSH_RESULT_WIRE"), os.Getpid())
	input, err := os.Create(prefix + "-in.jsonl")
	if err != nil {
		panic(err)
	}
	defer input.Close()
	output, err := os.Create(prefix + "-out.jsonl")
	if err != nil {
		panic(err)
	}
	defer output.Close()
	tools := []any{}
	for _, name := range []string{"worker", "ordinary"} {
		tools = append(tools, map[string]any{"name": name, "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"root": map[string]any{"type": "string"}}}})
	}
	code := harness.ServeToolsWithContext(context.Background(), io.TeeReader(os.Stdin, input), io.MultiWriter(output, os.Stdout), os.Stderr, tools, func(_ context.Context, name string, raw json.RawMessage, _ func(any) error, metadata json.RawMessage) (any, error) {
		var args struct{ Operation, Token, Outcome, Root string }
		var meta struct {
			CallID string `json:"formal-gates/call-id"`
			Owner  struct {
				Session    string `json:"session"`
				Provider   string `json:"provider"`
				Transcript string `json:"transcript"`
			} `json:"formal-gates/owner"`
		}
		if json.Unmarshal(raw, &args) != nil || json.Unmarshal(metadata, &meta) != nil || meta.CallID != args.Token || meta.Owner.Session != "result-session" || meta.Owner.Provider != "" || meta.Owner.Transcript != "" || name == "ordinary" && args.Root != "/original-project" {
			return nil, fmt.Errorf("original result call identity changed: %s %s %s", name, raw, metadata)
		}
		if args.Outcome == "protocol" {
			return make(chan int), nil
		}
		reply := dshResultReply{Operation: args.Operation, Token: args.Token, Caller: meta.Owner.Session, Submitted: args.Operation == "submit" && args.Outcome == "success", UserReply: map[string]any{"requestId": "question-" + args.Token, "choice": args.Outcome, "reason": "  原话\n保留空白  ", "accepted": args.Outcome == "success"}}
		if args.Outcome == "error" {
			return harness.MCPToolResult{Program: reply}, fmt.Errorf("original %s failure for %s", args.Operation, args.Token)
		}
		return harness.MCPToolResult{Text: "Original " + args.Operation + " response for " + args.Token, Program: reply}, nil
	}, nil, nil)
	if code != 0 {
		os.Exit(code)
	}
}

func TestDSHSDKMCPResultConversion(t *testing.T) {
	sdk := os.Getenv("FORMAL_GATES_DSH_SDK_ROOT")
	if sdk == "" {
		t.Skip("installed DSH SDK root not supplied")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	binary := filepath.Join(home, ".local", "bin", "formal-gates")
	if runtime.GOOS == "windows" {
		binary = filepath.Join(home, "AppData", "Local", "formal-gates", "bin", "formal-gates.exe")
	}
	if err := os.MkdirAll(filepath.Dir(binary), 0700); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binary, body, 0700); err != nil {
		t.Fatal(err)
	}
	wire := filepath.Join(home, "mcp-wire.jsonl")
	command := exec.Command(node, filepath.Join("testdata", "dsh_result_sdk.test.mjs"), sdk, wire)
	command.Env = append(os.Environ(), "FORMAL_GATES_DSH_RESULT_PEER=1", "FORMAL_GATES_TEST_DSH_LAUNCHER="+binary, "FORMAL_GATES_DSH_RESULT_WIRE="+wire, "HOME="+home, "USERPROFILE="+home, "LOCALAPPDATA="+filepath.Join(home, "AppData", "Local"))
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("DSH native MCP result conversion failed: %v\n%s", err, output)
	}
	t.Log(string(output))
}
