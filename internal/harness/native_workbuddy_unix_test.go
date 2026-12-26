//go:build !windows

package harness

import (
	"bufio"
	"encoding/json"
	"fmt"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/settings"
)

// The print-mode peer checks native CLI arguments, stdin, scoped configuration,
// and same-session resume. It never contacts a model or account service.
func TestWorkBuddyCLI(t *testing.T) {
	spec := os.Getenv("WORKBUDDY_PEER_SPEC")
	if spec == "" {
		return
	}
	data, err := os.ReadFile(spec)
	if err != nil {
		panic(err)
	}
	var expected map[string]string
	if err := json.Unmarshal(data, &expected); err != nil {
		panic(err)
	}
	args := os.Args
	for len(args) > 0 && args[0] != "--" {
		args = args[1:]
	}
	args = args[1:]
	if slices.Equal(args, []string{"--help"}) {
		fmt.Println("--resume --session-id --json-schema stream-json --mcp-config --tools --permission-mode dontAsk")
		os.Exit(0)
	}
	fail := func(reason string) {
		fmt.Fprintln(os.Stderr, reason)
		os.Exit(91)
	}
	values := map[string]string{}
	for index := 0; index < len(args); {
		name := args[index]
		if name == "--print" || name == "--verbose" || name == "--strict-mcp-config" {
			values[name] = "present"
			index++
			continue
		}
		if index+1 >= len(args) {
			fail("missing argument value")
		}
		values[name] = args[index+1]
		index += 2
	}
	want := map[string]string{"--print": "present", "--verbose": "present", "--strict-mcp-config": "present", "--output-format": "stream-json", "--input-format": "stream-json", "--tools": "AskUserQuestion,AskUserForStructuredInput", "--setting-sources": "", "--settings": `{"disableAllHooks":true}`, "--permission-mode": "default", "--model": "selected-model", "--effort": "high"}
	for name, value := range want {
		if values[name] != value {
			fail("wrong native option " + name)
		}
	}
	if len(values) != len(want)+2 {
		fail("unexpected native option")
	}
	reader := bufio.NewReader(os.Stdin)
	initialize, err := reader.ReadBytes('\n')
	var control map[string]any
	capabilities := map[string]any{"subtype": "initialize", "capabilities": map[string]any{"askUserQuestion": true, "elicitation": map[string]any{"form": true}}}
	if values["--resume"] != "" {
		capabilities["hasPrompt"] = true
	}
	if err != nil || json.Unmarshal(initialize, &control) != nil || control["type"] != "control_request" || !jsondoc.ValuesEqual(control["request"], capabilities) {
		fail("wrong native question capability")
	}
	json.NewEncoder(os.Stdout).Encode(map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": control["request_id"], "response": map[string]any{}}})
	prompt, err := reader.ReadBytes('\n')
	var input map[string]any
	if err != nil || json.Unmarshal(prompt, &input) != nil || input["type"] != "user" || jsondoc.Get(input["message"], "content") != "Review current input" {
		fail("wrong prompt stdin")
	}
	for _, key := range []string{"HOME", "CODEBUDDY_CONFIG_DIR", "WORKBUDDY_CONFIG_DIR", "ACC_PRODUCT_CONFIG_PATH"} {
		if os.Getenv(key) != expected[key] {
			fail("wrong native config " + key)
		}
	}
	identity := values["--session-id"]
	if resume := values["--resume"]; resume != "" {
		identity = resume
		if values["--session-id"] != "" {
			fail("resume allocated another session")
		}
		old, e := os.ReadFile(expected["history"])
		if e != nil || string(old) != identity {
			fail("wrong native resume identity")
		}
	} else {
		if identity == "" {
			fail("missing fresh session identity")
		}
		if err := os.WriteFile(expected["history"], []byte(identity), 0600); err != nil {
			fail(err.Error())
		}
	}
	cwd, _ := os.Getwd()
	if cwd != resolveNativePath(filepath.Join(os.TempDir(), "formal-gates-workbuddy", identity)) {
		fail("wrong native carrier cwd")
	}
	raw, e := os.ReadFile(values["--mcp-config"])
	if e != nil {
		fail("missing MCP config")
	}
	var config map[string]any
	if json.Unmarshal(raw, &config) != nil || jsondoc.Get(jsondoc.Get(jsondoc.Get(config, "mcpServers"), "gatetasks"), "command") == nil {
		fail("wrong MCP server")
	}
	if jsondoc.Get(jsondoc.Get(jsondoc.Get(config, "mcpServers"), "gatetasks"), "alwaysLoad") != true {
		fail("managed MCP tools deferred behind disabled discovery")
	}
	calls, _ := os.OpenFile(expected["calls"], os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	fmt.Fprintln(calls, identity)
	calls.Close()
	store := filepath.Join(expected["CODEBUDDY_CONFIG_DIR"], "projects", "native-project")
	if err := os.MkdirAll(store, 0700); err != nil {
		fail(err.Error())
	}
	encoder := json.NewEncoder(os.Stdout)
	initialization := map[string]any{"type": "system", "subtype": "init", "session_id": identity, "uuid": identity, "cwd": cwd, "model": "selected-model", "effort": "high", "permissionMode": "default", "__timestamp": "2026-01-01T00:00:00Z"}
	encoder.Encode(initialization)
	if expected["wait"] == "true" {
		time.Sleep(time.Hour)
	}
	itemID, resultID := "response-start", "01a1f55a-3495-7418-a04c-f3aef208be63"
	nativeUsage := map[string]any{"inputTokens": 11, "outputTokens": 7, "inputTokensDetails": []any{map[string]any{"cached_tokens": 2}}}
	printUsage := map[string]any{"input_tokens": 11, "output_tokens": 7, "cache_read_input_tokens": 2}
	providerData := map[string]any{"usage": nativeUsage}
	if values["--resume"] != "" {
		itemID, resultID = "response-resume", "01a1f55a-4237-7d65-baff-500429f77c4b"
		nativeUsage = map[string]any{"inputTokens": 4, "outputTokens": 5, "inputTokensDetails": []any{}}
		printUsage = map[string]any{"input_tokens": 4, "output_tokens": 5, "cache_read_input_tokens": 1, "cache_creation_input_tokens": 3}
		providerData = map[string]any{"usage": nativeUsage, "rawUsage": printUsage}
	}
	encoder.Encode(map[string]any{"type": "assistant", "uuid": itemID, "session_id": identity, "_requestId": jsondoc.Get(input["_meta"], "codebuddy.ai/conversationRequestId"), "message": map[string]any{"usage": printUsage}})
	file, err := os.OpenFile(filepath.Join(store, identity+".jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		fail(err.Error())
	}
	if err := json.NewEncoder(file).Encode(map[string]any{"id": itemID, "type": "message", "role": "assistant", "providerData": providerData, "content": []any{map[string]any{"type": "text", "text": "native context retained"}}}); err != nil {
		fail(err.Error())
	}
	if err := file.Close(); err != nil {
		fail(err.Error())
	}
	server := jsondoc.Get(jsondoc.Get(config, "mcpServers"), "gatetasks")
	peerSubmitSemantics(jsondoc.Text(jsondoc.List(jsondoc.Get(server, "args"))[2]), map[string]any{"findings": []any{peerFinding("native " + identity)}})
	encoder.Encode(map[string]any{"type": "result", "subtype": "success", "uuid": resultID, "session_id": identity, "_requestId": jsondoc.Get(input["_meta"], "codebuddy.ai/conversationRequestId"), "is_error": false, "usage": printUsage, "structured_output": map[string]any{"summary": "native " + identity}})
	initialization["__timestamp"] = "2026-01-01T00:00:01Z"
	encoder.Encode(initialization)
	os.Exit(0)
}

func TestWorkBuddyPrintLifecyclePreservesNativeIdentityAndUsage(t *testing.T) {
	home, workspace, job := resolveNativePath(t.TempDir()), resolveNativePath(t.TempDir()), resolveNativePath(t.TempDir())
	cliRoot := filepath.Join(home, ".codebuddy")
	t.Setenv("CODEBUDDY_CONFIG_DIR", "")
	t.Setenv("WORKBUDDY_CONFIG_DIR", filepath.Join(home, ".workbuddy"))
	t.Setenv("ACC_PRODUCT_CONFIG_PATH", "")
	product := filepath.Join(cliRoot, "cache", "acc-product-config-v3.json")
	if err := os.MkdirAll(filepath.Dir(product), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(product, []byte(`{}`), 0600); err != nil {
		t.Fatal(err)
	}
	spec := filepath.Join(home, "peer.json")
	history := filepath.Join(home, "session")
	calls := filepath.Join(home, "calls")
	expected := map[string]string{"HOME": home, "CODEBUDDY_CONFIG_DIR": cliRoot, "WORKBUDDY_CONFIG_DIR": "", "ACC_PRODUCT_CONFIG_PATH": product, "history": history, "calls": calls}
	body, _ := json.Marshal(expected)
	os.WriteFile(spec, body, 0600)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	peer := filepath.Join(home, "codebuddy")
	os.WriteFile(peer, []byte("#!/bin/sh\nexec "+("'"+strings.ReplaceAll(executable, "'", "'\"'\"'")+"'")+" -test.run '^TestWorkBuddyCLI$' -- \"$@\"\n"), 0700)
	t.Setenv("WORKBUDDY_PEER_SPEC", spec)
	frozen, err := settings.Freeze("workbuddy", settings.Effective{Values: settings.Values{Native: map[string]string{"workbuddyExecutable": peer, "workbuddyHome": home}}})
	if err != nil {
		t.Fatal(err)
	}
	binding, err := NativeBinding("workbuddy", frozen.Values)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEBUDDY_CONFIG_DIR", t.TempDir())
	t.Setenv("WORKBUDDY_CONFIG_DIR", t.TempDir())
	request := map[string]any{"provider": "workbuddy", "binding": binding, "workspace": workspace, "prompt": "Review current input", "read_only": true, "model": "selected-model", "reasoning_effort": "high"}
	writeAtomicJSON(filepath.Join(job, "native-request.json"), request)
	source, err := workbuddyNative.run(request, job, ExecutionServices{})
	if err != nil {
		raw, _ := os.ReadFile(filepath.Join(job, "host.stderr"))
		t.Fatalf("%v: %s", err, raw)
	}
	if jsondoc.Get(jsondoc.Get(source, "files"), "native-usage.json") == nil {
		t.Fatal("native usage source has no original file proof")
	}
	identity := jsondoc.Text(jsondoc.Get(source, "identity"))
	if identity == "" {
		t.Fatal("missing observed identity")
	}
	if _, err := workbuddyVerifySource(job, source, ExecutionServices{}); err != nil {
		t.Fatal(err)
	}
	usage, err := parseUsageFiles("workbuddy", jsondoc.Text(source["transcript"]))
	if err != nil || usage.InputCacheMissTokens != 9 || usage.InputCacheHitTokens != 2 || usage.OutputTokens != 7 {
		t.Fatalf("usage=%+v err=%v", usage, err)
	}
	eventsPath := filepath.Join(job, "native-events.jsonl")
	originalEvents, err := os.ReadFile(eventsPath)
	if err != nil {
		t.Fatal(err)
	}
	initial, err := jsondoc.Decode([]byte(strings.Split(string(originalEvents), "\n")[0]))
	if err != nil {
		t.Fatal(err)
	}
	changedInit := jsondoc.Object(initial)
	changedInit["model"] = "other-model"
	for _, late := range []struct {
		name  string
		event any
	}{
		{"assistant", map[string]any{"type": "assistant", "session_id": identity, "message": map[string]any{"content": []any{map[string]any{"type": "text", "text": "additional answer"}}}}},
		{"result", jsondoc.Get(source, "native_result")},
		{"tool", map[string]any{"type": "tool", "session_id": identity}},
		{"changed-init", changedInit},
	} {
		t.Run(late.name, func(t *testing.T) {
			body, err := jsondoc.CanonicalJSON(late.event)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(eventsPath, append(append([]byte{}, originalEvents...), append(body, '\n')...), 0600); err != nil {
				t.Fatal(err)
			}
			for _, observe := range []func() (map[string]any, error){
				func() (map[string]any, error) { return streamObserve(workbuddyStream, job, ExecutionServices{}) },
				func() (map[string]any, error) {
					return workbuddyNative.reconcile(job, map[string]any{"exit_code": 0, "error": ""}, ExecutionServices{})
				},
			} {
				if _, err := observe(); err == nil || !strings.Contains(err.Error(), "root message after terminal") {
					t.Fatalf("late root event accepted: %v", err)
				}
			}
		})
	}
	if err := os.WriteFile(eventsPath, originalEvents, 0600); err != nil {
		t.Fatal(err)
	}
	resumed := t.TempDir()
	continuation, err := workbuddyContinuationEvidence(job, identity)
	if err != nil {
		t.Fatal(err)
	}
	continuing := maps.Clone(request)
	continuing["engine"] = issuedEngine(t, "continued", true)
	continuing["sourceResult"], continuing["continuation"] = "original-result", codexPlain(t, continuation)
	writeAtomicJSON(filepath.Join(resumed, "native-request.json"), continuing)
	continued, err := workbuddyNative.run(continuing, resumed, ExecutionServices{})
	if err != nil || jsondoc.Get(continued, "identity") != identity {
		t.Fatalf("resume=%v err=%v", continued, err)
	}
	if _, err := os.Stat(filepath.Join(os.TempDir(), "formal-gates-workbuddy", identity)); !os.IsNotExist(err) {
		t.Fatal("carrier cleanup missing")
	}
	raw, err := os.ReadFile(calls)
	if err != nil || strings.Count(string(raw), "\n") != 2 {
		t.Fatalf("actual native calls=%q err=%v", raw, err)
	}
	combined, err := parseUsageFiles("workbuddy", jsondoc.Text(source["transcript"]), jsondoc.Text(source["transcript"]), jsondoc.Text(continued["transcript"]))
	if err != nil || combined != (host.Usage{InputCacheMissTokens: 16, InputCacheHitTokens: 3, OutputTokens: 12}) {
		t.Fatalf("same-session invocation usage=%+v err=%v", combined, err)
	}
	originalReceipt, err := jsondoc.CanonicalBody(continued)
	if err != nil {
		t.Fatal(err)
	}
	// A lost response is observed through the same native evidence, with no call.
	os.Remove(filepath.Join(resumed, "source.json"))
	observed, err := workbuddyNative.reconcile(resumed, map[string]any{"exit_code": 0, "error": ""}, ExecutionServices{})
	if err != nil || jsondoc.Get(observed, "identity") != identity {
		t.Fatalf("recovery=%v err=%v", observed, err)
	}
	recoveredReceipt, err := jsondoc.CanonicalBody(observed)
	if err != nil || string(recoveredReceipt) != string(originalReceipt) {
		t.Fatalf("recovery changed original receipt: %s != %s (%v)", recoveredReceipt, originalReceipt, err)
	}
	for range 2 {
		if _, err := workbuddyVerifySource(resumed, observed, ExecutionServices{}); err != nil {
			t.Fatal(err)
		}
	}
	recoveredUsage, err := parseUsageFiles("workbuddy", jsondoc.Text(observed["transcript"]))
	if err != nil || recoveredUsage != (host.Usage{InputCacheMissTokens: 7, InputCacheHitTokens: 1, OutputTokens: 5}) {
		t.Fatalf("recovered usage=%+v err=%v", recoveredUsage, err)
	}
	missing := t.TempDir()
	os.Remove(filepath.Join(cliRoot, "projects", "native-project", identity+".jsonl"))
	writeAtomicJSON(filepath.Join(missing, "native-request.json"), continuing)
	if _, err := workbuddyNative.run(continuing, missing, ExecutionServices{}); err == nil {
		t.Fatal("missing original native session did not block resume")
	}
	if _, err := os.Stat(filepath.Join(missing, "native-process.json")); !os.IsNotExist(err) {
		t.Fatal("offline session refusal started a native invocation")
	}
	after, _ := os.ReadFile(calls)
	if string(after) != string(raw) {
		t.Fatal("observation repeated native invocation")
	}
	// Cancellation goes through the actual detached supervisor and original receipt.
	expected["wait"] = "true"
	body, _ = json.Marshal(expected)
	os.WriteFile(spec, body, 0600)
	owned := t.TempDir()
	cancelled := filepath.Join(owned, "action", "call")
	os.MkdirAll(cancelled, 0700)
	ref := issuedEngine(t, "", true)
	delete(ref, "execution")
	request["engine"] = ref
	writeAtomicJSON(filepath.Join(cancelled, "native-request.json"), request)
	bin := filepath.Join(owned, "formal-gates")
	os.WriteFile(bin, []byte("#!/bin/sh\nexec "+("'"+strings.ReplaceAll(executable, "'", "'\"'\"'")+"'")+" -test.run '^TestWorkBuddyHarness$' -- \"$@\"\n"), 0700)
	writeRequest(t, cancelled, map[string]any{"kind": "native", "argv": []string{bin, "harness", "native", cancelled}, "cwd": workspace, "stdin": "", "engine": ref})
	cmd := exec.Command(bin, "harness", "supervise", cancelled)
	DetachSupervisor(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
	waitForFile(t, filepath.Join(cancelled, "identity.json"))
	start, err := readJSONFile(filepath.Join(cancelled, "identity.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := StopNativeJob(cancelled); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	receipt := readReceipt(t, cancelled)
	if !jsondoc.ValuesEqual(receipt["exit_code"], 130) || receipt["error"] != "owned job was cancelled" {
		t.Fatalf("native cancellation receipt=%v", receipt)
	}
	if NativeJobAlive(cancelled) {
		t.Fatal("cancelled WorkBuddy supervisor remains running")
	}
	if _, err := NativeJobSource("workbuddy", cancelled, ExecutionServices{}); err == nil {
		t.Fatal("cancelled native invocation became successful result evidence")
	}
	if _, err := os.Stat(jsondoc.Text(jsondoc.Get(start, "nativeWorkspace"))); !os.IsNotExist(err) {
		t.Fatal("cancelled native carrier not cleaned")
	}

}

// This test process supplies the synthetic engine admission prerequisite; the
// supervisor itself creates and validates the real request digest and owner.
func TestWorkBuddyHarness(t *testing.T) {
	if os.Getenv("WORKBUDDY_PEER_SPEC") == "" {
		return
	}
	args := os.Args
	for len(args) > 0 && args[0] != "--" {
		args = args[1:]
	}
	if len(args) < 2 {
		return
	}
	args = args[1:]
	if len(args) == 0 || args[0] != "harness" {
		return
	}
	services := ExecutionServices{AdmitWorkspace: func(string, map[string]any) (worker.WorkspaceAccess, error) {
		return worker.WorkspaceAccess{Release: func() {}, CheckSubmission: checkFixtureSubmission}, nil
	}, ClaimMessage: func(string, string, bool) (*workflow.TaskMessage, error) { return nil, nil }, ReceiptMessage: func(string, string, workflow.TaskMessageDelivery) error { return nil }}
	os.Exit(RunCommand(args[1:], os.Stdin, os.Stdout, os.Stderr, services))
}

func TestWorkBuddyPathFreezePreservesIndependentRootsWithoutInvocation(t *testing.T) {
	homeA, rootA, homeB, rootB := resolveNativePath(t.TempDir()), resolveNativePath(t.TempDir()), resolveNativePath(t.TempDir()), resolveNativePath(t.TempDir())
	desktopA, desktopB := resolveNativePath(t.TempDir()), resolveNativePath(t.TempDir())
	cliDirA, cliDirB := resolveNativePath(t.TempDir()), resolveNativePath(t.TempDir())
	calls := filepath.Join(t.TempDir(), "calls")
	peer := "#!/bin/sh\nprintf '%s|%s|%s|%s|%s\\n' \"$*\" \"$HOME\" \"$CODEBUDDY_CONFIG_DIR\" \"$WORKBUDDY_CONFIG_DIR\" \"$ACC_PRODUCT_CONFIG_PATH\" >> \"$WORKBUDDY_PATH_CALLS\"\n[ \"$#\" = 1 ] && [ \"$1\" = --help ] || exit 91\nprintf '%s\\n' '--resume --session-id stream-json --mcp-config --tools --permission-mode dontAsk'\n"
	for _, directory := range []string{cliDirA, cliDirB} {
		if err := os.WriteFile(filepath.Join(directory, "codebuddy"), []byte(peer), 0700); err != nil {
			t.Fatal(err)
		}
	}
	product := filepath.Join(rootA, "cache", "acc-product-config-v3.json")
	if err := os.MkdirAll(filepath.Dir(product), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(product, []byte(`{}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", homeA)
	t.Setenv("PATH", cliDirA)
	t.Setenv("CODEBUDDY_CONFIG_DIR", rootA)
	t.Setenv("WORKBUDDY_CONFIG_DIR", desktopA)
	t.Setenv("ACC_PRODUCT_CONFIG_PATH", "")
	t.Setenv("WORKBUDDY_PATH_CALLS", calls)
	effective, err := settings.Load(t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	frozen, err := settings.Freeze("cbc", effective)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(calls); !os.IsNotExist(err) {
		t.Fatalf("pure mapper executed native CLI: %v", err)
	}
	want := map[string]string{"workbuddyExecutable": filepath.Join(cliDirA, "codebuddy"), "workbuddyHome": homeA, "workbuddyCLIConfigRoot": rootA, "workbuddyProductConfig": product}
	for key, value := range want {
		if frozen.Values.Native[key] != value {
			t.Fatalf("%s=%q, want %q", key, frozen.Values.Native[key], value)
		}
	}
	for key, source := range map[string]string{"workbuddyExecutable": "PATH", "workbuddyHome": "HOME", "workbuddyCLIConfigRoot": "CODEBUDDY_CONFIG_DIR", "workbuddyProductConfig": "workbuddyCLIConfigRoot"} {
		if frozen.Sources[key] != source {
			t.Fatalf("%s source=%q, want %q", key, frozen.Sources[key], source)
		}
	}
	if effective.Values.Native["workbuddyHome"] != "" || effective.Values.Native["workbuddyConfigRoot"] != "" {
		t.Fatal("freeze modified input values")
	}
	body, err := json.Marshal(frozen)
	if err != nil {
		t.Fatal(err)
	}
	var persisted settings.Effective
	if err := json.Unmarshal(body, &persisted); err != nil {
		t.Fatal(err)
	}
	// Revisions is not part of the persisted format.
	frozen.Revisions, persisted.Revisions = nil, nil
	if !reflect.DeepEqual(frozen, persisted) {
		t.Fatalf("persisted values/sources differ: %+v", persisted)
	}
	t.Setenv("HOME", homeB)
	t.Setenv("PATH", cliDirB)
	t.Setenv("CODEBUDDY_CONFIG_DIR", rootB)
	t.Setenv("WORKBUDDY_CONFIG_DIR", desktopB)
	t.Setenv("ACC_PRODUCT_CONFIG_PATH", filepath.Join(rootB, "other-product.json"))
	first, err := NativeBinding("workbuddy", persisted.Values)
	if err != nil {
		t.Fatal(err)
	}
	environment := map[string]any{"HOME": homeA, "CODEBUDDY_CONFIG_DIR": rootA, "WORKBUDDY_CONFIG_DIR": "", "ACC_PRODUCT_CONFIG_PATH": product}
	if !jsondoc.ValuesEqual(first["environment"], environment) || jsondoc.Get(first["launch"], "executable") != want["workbuddyExecutable"] {
		t.Fatalf("binding reread changed environment: %v", first)
	}
	if os.Getenv("HOME") != homeB || os.Getenv("CODEBUDDY_CONFIG_DIR") != rootB || os.Getenv("WORKBUDDY_CONFIG_DIR") != desktopB {
		t.Fatal("binding changed process-global environment")
	}
	if err := os.WriteFile(want["workbuddyExecutable"], []byte(peer+"# bound file content\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := registeredNativeImplementation(t, "workbuddy").validateBinding(first); err == nil {
		t.Fatal("file change preserved original proof")
	}
	second, err := NativeBinding("workbuddy", persisted.Values)
	if err != nil || jsondoc.ValuesEqual(first["files"], second["files"]) || !jsondoc.ValuesEqual(second["environment"], environment) {
		t.Fatalf("invocation did not renew proof while preserving paths: %v %v", second, err)
	}
	if _, err := os.Stat(calls); !os.IsNotExist(err) {
		t.Fatalf("binding executed native CLI: %v", err)
	}
	fresh, err := settings.Freeze("workbuddy", effective)
	if err != nil || fresh.Values.Native["workbuddyHome"] != homeB || fresh.Values.Native["workbuddyConfigRoot"] != "" || fresh.Values.Native["workbuddyCLIConfigRoot"] != rootB || fresh.Values.Native["workbuddyExecutable"] != filepath.Join(cliDirB, "codebuddy") || fresh.Values.Native["workbuddyProductConfig"] != filepath.Join(rootB, "other-product.json") {
		t.Fatalf("different inputs resolved to old paths: %+v %v", fresh, err)
	}
	if _, err := NativeBinding("workbuddy", effective.Values); err == nil || !strings.Contains(err.Error(), "frozen native paths required") {
		t.Fatalf("unfrozen run values discovered environment late: %v", err)
	}
}

func TestWorkBuddyPathFreezeRetainsConfiguredPrecedenceAndSources(t *testing.T) {
	home, root, explicitHome, product := resolveNativePath(t.TempDir()), resolveNativePath(t.TempDir()), resolveNativePath(t.TempDir()), filepath.Join(resolveNativePath(t.TempDir()), "product.json")
	cli := filepath.Join(t.TempDir(), "codebuddy")
	if err := os.WriteFile(cli, []byte("#!/bin/sh\nexit 91\n"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, configuredHome, configuredProduct, environmentProduct, environmentRoot, wantRoot, wantProduct, rootSource, productSource string
	}{
		{"environment root", "", "", "", root, root, filepath.Join(root, "cache", "acc-product-config-v3.json"), "CODEBUDDY_CONFIG_DIR", "workbuddyCLIConfigRoot"},
		{"explicit home", explicitHome, "", "", "", filepath.Join(explicitHome, ".codebuddy"), filepath.Join(explicitHome, ".codebuddy", "cache", "acc-product-config-v3.json"), "workbuddyHome", "workbuddyCLIConfigRoot"},
		{"explicit product", "", product, "ignored", root, root, product, "CODEBUDDY_CONFIG_DIR", "project.json"},
		{"environment product", "", "", product, root, root, product, "CODEBUDDY_CONFIG_DIR", "ACC_PRODUCT_CONFIG_PATH"},
		{"home default root", "", "", "", "", filepath.Join(home, ".codebuddy"), filepath.Join(home, ".codebuddy", "cache", "acc-product-config-v3.json"), "workbuddyHome", "workbuddyCLIConfigRoot"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("HOME", home)
			t.Setenv("CODEBUDDY_CONFIG_DIR", test.environmentRoot)
			t.Setenv("WORKBUDDY_CONFIG_DIR", filepath.Join(home, ".workbuddy"))
			t.Setenv("ACC_PRODUCT_CONFIG_PATH", test.environmentProduct)
			if test.productSource == "workbuddyCLIConfigRoot" {
				if err := os.MkdirAll(filepath.Dir(test.wantProduct), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(test.wantProduct, []byte(`{}`), 0600); err != nil {
					t.Fatal(err)
				}
			}
			native := map[string]string{"workbuddyExecutable": cli, "workbuddyHome": test.configuredHome, "workbuddyProductConfig": test.configuredProduct}
			sources := map[string]string{"workbuddyExecutable": "project.json", "workbuddyHome": "default", "workbuddyProductConfig": "default"}
			if test.configuredHome != "" {
				sources["workbuddyHome"] = "user.json"
			}
			if test.configuredProduct != "" {
				sources["workbuddyProductConfig"] = "project.json"
			}
			if err := workbuddyPaths.resolve(native, sources); err != nil {
				t.Fatal(err)
			}
			wantHome, homeSource := home, "HOME"
			if test.configuredHome != "" {
				wantHome, homeSource = test.configuredHome, "user.json"
			}
			if native["workbuddyHome"] != wantHome || native["workbuddyCLIConfigRoot"] != test.wantRoot || native["workbuddyProductConfig"] != test.wantProduct || sources["workbuddyHome"] != homeSource || sources["workbuddyExecutable"] != "project.json" || sources["workbuddyCLIConfigRoot"] != test.rootSource || sources["workbuddyProductConfig"] != test.productSource {
				t.Fatalf("priority/source differs: native=%v sources=%v", native, sources)
			}
		})
	}
}
