package harness

// Scripted fake-host peers for process-spawning transport tests (helper-
// process pattern: the test binary re-execs itself behind a small launcher
// wrapper, so nothing depends on a real native host being installed). The
// machinery is platform-neutral; each platform's peerExecutable writes the
// launcher its exec can start (a #!/bin/sh wrapper on POSIX, a .cmd on
// Windows).

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/jsondoc"
)

// peerStep is one scripted action of the fake host peer. A step with an empty
// On fires at startup; otherwise it fires (once) when a received line contains
// the On substring. In Send, the token "@ID@" (bare, unquoted) is replaced by
// the received frame's id, so one script answers whatever id the client used.
type peerStep struct {
	Semantics   any        `json:"semantics,omitempty"`
	SemanticJob string     `json:"semanticJob,omitempty"`
	Params      any        `json:"params,omitempty"`
	On          string     `json:"on,omitempty"`
	Send        string     `json:"send,omitempty"`
	Garbage     string     `json:"garbage,omitempty"`
	Stderr      string     `json:"stderr,omitempty"`
	SleepSecs   float64    `json:"sleep,omitempty"`
	Close       bool       `json:"close,omitempty"`
	IgnoreEOF   bool       `json:"ignore_eof,omitempty"`
	ExitCode    int        `json:"exitcode,omitempty"`
	Files       []peerFile `json:"files,omitempty"`
	// DSHClaim makes the DSH host claim the received prompt as this input. Its
	// later tool calls name that turn.
	DSHClaim string `json:"dshClaim,omitempty"`
	// DSHEvents are the session events the DSH host records after the tool call.
	DSHEvents []string `json:"dshEvents,omitempty"`

	toolMetadata []map[string]any
}

// peerFile is a file the peer writes into the evidence directory when its step
// fires (the fake host's native evidence).
type peerFile struct {
	Path string `json:"path"`
	Body string `json:"body"`
}

type peerScript struct {
	// DSHDefault models the native profile service observed by the DSH plugin.
	DSHDefault  map[string]any    `json:"dshDefault,omitempty"`
	Args        []string          `json:"args,omitempty"`
	Environment map[string]string `json:"environment,omitempty"`
	Workspace   string            `json:"workspace,omitempty"`
	// MCPJob binds semantic calls to the callback in the actual ACP request.
	MCPJob     string `json:"mcpJob,omitempty"`
	MCPCommand string `json:"mcpCommand,omitempty"`
	// ZCodeTrust starts the session's tool server under ZCode's workspace
	// trust, so semantic calls need a server that was admitted.
	ZCodeTrust bool       `json:"zcodeTrust,omitempty"`
	Steps      []peerStep `json:"steps"`
	Echo       string     `json:"echo"`
	// PeerPID names a file the peer writes its own process id into at
	// startup, so a cancellation test can assert the child really died.
	PeerPID string `json:"peerPid,omitempty"`
}

// TestScriptedPeer is the helper-process entry: when
// FORMAL_GATES_NATIVE_PEER_SCRIPT is set the test binary becomes the fake host
// peer instead of running the suite.
func TestScriptedPeer(t *testing.T) {
	scriptPath := os.Getenv("FORMAL_GATES_NATIVE_PEER_SCRIPT")
	if scriptPath == "" {
		return
	}
	// A client whose expected frame never comes sees its host close instead of
	// waiting forever.
	time.AfterFunc(scriptedPeerLifetime, func() { os.Exit(92) })
	os.Exit(runScriptedPeer(scriptPath))
}

// scriptedPeerLifetime exceeds every scripted turn, including its pauses.
const scriptedPeerLifetime = 3 * time.Minute

func runScriptedPeer(scriptPath string) int {
	body, err := os.ReadFile(scriptPath)
	if err != nil {
		return 2
	}
	var script peerScript
	if err := json.Unmarshal(body, &script); err != nil {
		return 2
	}
	if script.PeerPID != "" {
		if err := os.WriteFile(script.PeerPID, []byte(fmt.Sprint(os.Getpid())), 0o644); err != nil {
			fmt.Fprintf(os.Stderr, "peer cannot write pid file: %v\n", err)
		}
	}
	if script.Args != nil {
		args := os.Args
		for len(args) > 0 && args[0] != "--" {
			args = args[1:]
		}
		if len(args) > 0 {
			args = args[1:]
		}
		if !reflect.DeepEqual(args, script.Args) {
			fmt.Fprintf(os.Stderr, "native argv differs: %q != %q\n", args, script.Args)
			return 91
		}
	}
	for key, expected := range script.Environment {
		if os.Getenv(key) != expected {
			fmt.Fprintf(os.Stderr, "native env %s differs\n", key)
			return 91
		}
	}
	if script.Workspace != "" {
		cwd, err := os.Getwd()
		if err != nil || resolveNativePath(cwd) != resolveNativePath(script.Workspace) {
			fmt.Fprintf(os.Stderr, "native cwd differs: %s != %s\n", cwd, script.Workspace)
			return 91
		}
	}
	if script.DSHDefault != nil {
		// DSH passes the issued profile patch as its final native operand.
		profile, err := readJSONFile(os.Args[len(os.Args)-1])
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 91
		}
		directory := ""
		for _, patch := range jsondoc.List(profile) {
			for _, entry := range jsondoc.List(jsondoc.Get(patch, "insert")) {
				if jsondoc.Get(entry, "id") == "harness-native" {
					directory = jsondoc.Text(jsondoc.Get(jsondoc.Get(entry, "config"), "directory"))
				}
			}
		}
		if directory == "" {
			fmt.Fprintln(os.Stderr, "DSH native plugin directory is missing")
			return 91
		}
		if err := writeAtomicJSON(filepath.Join(directory, "native-default-selection.json"), script.DSHDefault); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 91
		}
	}
	var echo *os.File
	if script.Echo != "" {
		cwd, err := os.Getwd()
		if err != nil || os.WriteFile(script.Echo+".cwd", []byte(cwd), 0600) != nil {
			return 91
		}
		echo, _ = os.OpenFile(script.Echo, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	}
	ignoreEOF := false
	for i := range script.Steps {
		step := script.Steps[i]
		if step.On != "" {
			continue
		}
		if step.IgnoreEOF {
			ignoreEOF = true
		}
		applyPeerStep(step, "")
	}
	reader := bufio.NewReader(os.Stdin)
	for {
		line, err := reader.ReadString('\n')
		if line == "" && err != nil {
			break
		}
		if echo != nil {
			echo.WriteString(line)
		}
		if script.MCPJob != "" {
			frame, decodeErr := jsondoc.Decode([]byte(line))
			method := jsondoc.Get(frame, "method")
			if decodeErr == nil && (method == "session/new" || method == "session/load") {
				servers := jsondoc.List(jsondoc.Get(jsondoc.Get(frame, "params"), "mcpServers"))
				if len(servers) != 1 || jsondoc.Get(servers[0], "name") != "gatetasks" ||
					jsondoc.Get(servers[0], "command") != script.MCPCommand ||
					!jsondoc.ValuesEqual(jsondoc.Get(servers[0], "args"), []any{"harness", "native-tools", script.MCPJob}) {
					fmt.Fprintln(os.Stderr, "ACP MCP server differs from issued job")
					return 91
				}
				for i := range script.Steps {
					script.Steps[i].SemanticJob = jsondoc.Text(jsondoc.List(jsondoc.Get(servers[0], "args"))[2])
				}
			}
		}
		if frame, err := jsondoc.Decode([]byte(line)); script.ZCodeTrust && err == nil && jsondoc.Get(frame, "method") == "session/create" {
			job := zcodeAdmittedJob(jsondoc.Get(frame, "params"))
			for i := range script.Steps {
				script.Steps[i].SemanticJob = job
				if job == "" {
					script.Steps[i].Semantics = nil
				}
			}
		}
		for i := range script.Steps {
			step := script.Steps[i]
			if step.On == "" || !strings.Contains(line, step.On) {
				continue
			}
			if step.Params != nil {
				frame, decodeErr := jsondoc.Decode([]byte(line))
				if decodeErr != nil || !jsondoc.ValuesEqual(jsondoc.Get(frame, "params"), step.Params) {
					fmt.Fprintf(os.Stderr, "native params differ: %s != %s\n", line, jsondoc.Text(step.Params))
					return 91
				}
			}
			script.Steps[i].On = "" // each step fires at most once
			if step.IgnoreEOF {
				ignoreEOF = true
			}
			if step.DSHClaim != "" {
				step.toolMetadata = []map[string]any{claimPeerPrompt(step, line)}
				for j := range script.Steps {
					script.Steps[j].toolMetadata = step.toolMetadata
				}
			}
			applyPeerStep(step, line)
		}
		if err != nil {
			break
		}
	}
	if ignoreEOF {
		time.Sleep(60 * time.Second)
	}
	return 0
}

// zcodeAdmittedJob returns the job of the session tool server ZCode starts. A
// server named in the project's configuration needs a user's trust record for
// that declaration, and none exists here; ZCode drops it without an error.
func zcodeAdmittedJob(params any) string {
	config, err := readJSONFile(filepath.Join(jsondoc.Text(jsondoc.Get(jsondoc.Get(params, "workspace"), "workspacePath")), ".zcode", "config.json"))
	if err != nil {
		panic(err)
	}
	declared := jsondoc.Object(jsondoc.Get(jsondoc.Get(config, "mcp"), "servers"))
	for _, server := range jsondoc.List(jsondoc.Get(params, "mcpServers")) {
		if declared[jsondoc.Text(jsondoc.Get(server, "name"))] == nil {
			return jsondoc.Text(jsondoc.List(jsondoc.Get(server, "args"))[2])
		}
	}
	return ""
}

// claimPeerPrompt records the DSH host's claim of the received prompt and
// returns the metadata of that turn's tool calls.
func claimPeerPrompt(step peerStep, line string) map[string]any {
	frame, err := jsondoc.Decode([]byte(line))
	if err != nil {
		panic(err)
	}
	params := jsondoc.Get(frame, "params")
	metadata, err := recordDSHClaim(step.SemanticJob, jsondoc.Text(jsondoc.Get(params, "sessionId")), step.DSHClaim, jsondoc.Get(params, "prompt"))
	if err != nil {
		panic(err)
	}
	return metadata
}

func applyPeerStep(step peerStep, line string) {
	if step.SleepSecs > 0 {
		time.Sleep(time.Duration(step.SleepSecs * float64(time.Second)))
	}
	if step.Stderr != "" {
		fmt.Fprint(os.Stderr, step.Stderr)
	}
	for _, file := range step.Files {
		if err := os.WriteFile(file.Path, []byte(file.Body), 0o644); err != nil {
			fmt.Fprintf(os.Stderr, "peer cannot write %s: %v\n", file.Path, err)
		}
	}
	if step.Semantics != nil {
		peerSubmitSemantics(step.SemanticJob, step.Semantics, step.toolMetadata...)
	}
	if len(step.DSHEvents) != 0 {
		if err := appendLines(filepath.Join(step.SemanticJob, nativeSessionEventsFile), step.DSHEvents...); err != nil {
			panic(err)
		}
	}
	send := step.Send
	if line != "" && (strings.Contains(send, "@ID@") || strings.Contains(send, "@CONTENT_ITEMS@") || strings.Contains(send, "@SUCCESS@")) {
		if message, err := jsondoc.Decode([]byte(line)); err == nil {
			if idJSON, err := jsondoc.CanonicalJSON(jsondoc.Get(message, "id")); err == nil {
				send = strings.ReplaceAll(send, `"@ID@"`, string(idJSON))
			}
			for _, field := range []struct{ token, key string }{{"@CONTENT_ITEMS@", "contentItems"}, {"@SUCCESS@", "success"}} {
				if encoded, err := jsondoc.CanonicalJSON(jsondoc.Get(jsondoc.Get(message, "result"), field.key)); err == nil {
					send = strings.ReplaceAll(send, `"`+field.token+`"`, string(encoded))
				}
			}
		}
	}
	if step.Garbage != "" {
		os.Stdout.WriteString(step.Garbage + "\n")
	}
	if send != "" {
		os.Stdout.WriteString(send + "\n")
	}
	if step.ExitCode != 0 {
		os.Exit(step.ExitCode)
	}
	if step.Close {
		os.Stdout.Close()
		os.Exit(0)
	}
}

// startPeer writes the script and returns the executable (a launcher that
// re-execs this test binary with only the helper test selected). The client's
// argv therefore keeps the real host shape: [executable, <provider args>].
func startPeer(t *testing.T, script peerScript) (executable, echoPath string) {
	t.Helper()
	dir := t.TempDir()
	echoPath = filepath.Join(dir, "echo.txt")
	script.Echo = echoPath
	body, err := json.Marshal(script)
	if err != nil {
		t.Fatal(err)
	}
	scriptPath := filepath.Join(dir, "peer.json")
	if err := os.WriteFile(scriptPath, body, 0o644); err != nil {
		t.Fatal(err)
	}
	return peerExecutable(t, dir, scriptPath), echoPath
}

func readTestFile(t *testing.T, path string) string {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(body)
}

func blockedText(t *testing.T, err error) string {
	t.Helper()
	blocked, ok := err.(*blockedError)
	if !ok {
		t.Fatalf("expected blockedError, got %T: %v", err, err)
	}
	return blocked.message
}
