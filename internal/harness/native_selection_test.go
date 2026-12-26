package harness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
)

func TestNativeSelectionUsesAdmittedLauncherAndPackage(t *testing.T) {
	name := "custom-launcher"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	launcher := filepath.Join(t.TempDir(), name)
	repository, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	testkit.BuildBinary(t, repository, "./internal/harness/testdata/native_platform_peer.go", launcher)
	adapter, err := host.LookupAdapter("codex")
	if err != nil {
		t.Fatal(err)
	}
	workspace := t.TempDir()
	for _, model := range []string{"first-model", "second-model"} {
		packageRoot := t.TempDir()
		trace := filepath.Join(t.TempDir(), "request.json")
		native := map[string]string{"fixtureTrace": trace}
		catalogue, err := adapter.(host.SelectionAdapter).SelectionOptionsContext(context.Background(), workspace, launcher, packageRoot, native, model)
		if err != nil || len(catalogue.Models) != 1 || catalogue.Models[0].Value != model || catalogue.Source != packageRoot {
			t.Fatal("selected launcher lost package or model", catalogue, err)
		}
		request, err := readJSONFile(trace)
		if err != nil || !jsondoc.ValuesEqual(request, map[string]any{"provider": "codex", "native": map[string]any{"fixtureTrace": trace}, "workspace": workspace, "package_root": packageRoot, "read_only": true, "probe": true, "selection_options": true, "selection_model": model}) {
			t.Fatal("published selection request differs", request, err)
		}
		if _, err := os.Stat(filepath.Join(packageRoot, "bin")); !os.IsNotExist(err) {
			t.Fatal("probe required a package executable", err)
		}
	}
}

func TestNativeSelectionSourcePreservesEmptyCatalogueOutput(t *testing.T) {
	catalogue := host.SelectionCatalogue{Source: "native models"}
	stdout := []byte(`{"models":[],"reason":"account expired"}` + "\n")
	stderr := []byte("subscription lookup failed\n")
	if got, want := nativeSelectionSource(catalogue, stdout, stderr), catalogue.Source+"\n"+string(stdout)+"\n"+string(stderr); got != want {
		t.Fatalf("empty catalogue source = %q, want %q", got, want)
	}
	if got := nativeSelectionSource(catalogue, nil, nil); got != catalogue.Source {
		t.Fatalf("empty output changed source: %q", got)
	}
	long := []byte(strings.Repeat("x", nativeLogExcerptBytes+100))
	if got, want := nativeSelectionSource(catalogue, long), catalogue.Source+"\n"+string(long[:nativeLogExcerptBytes]); got != want {
		t.Fatalf("native output excerpt was not bounded: %d bytes", len(got))
	}
	catalogue.Models = []host.ModelOption{{Value: "native-model"}}
	if got := nativeSelectionSource(catalogue, stdout, stderr); got != catalogue.Source {
		t.Fatalf("usable catalogue carried unrelated output: %q", got)
	}
}

func TestClaudeMetadataUsesSafeModeWithoutSettingsOverride(t *testing.T) {
	root, directory := resolveNativePath(t.TempDir()), t.TempDir()
	executable, echo := startPeer(t, peerScript{Workspace: root,
		Args: []string{"--print", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose", "--no-session-persistence", "--tools", "", "--strict-mcp-config", "--safe-mode"},
		Steps: []peerStep{
			{On: `"subtype":"initialize"`, Send: `{"type":"control_response","response":{"subtype":"success","request_id":"models-1","response":{"models":[{"value":"native","resolvedModel":"native-model","displayName":"Native model","supportedEffortLevels":["low","high"]}]}}}`},
			{On: `"subtype":"get_settings"`, Send: `{"type":"control_response","response":{"subtype":"success","request_id":"get_settings","response":{"effective":{},"applied":{"model":"native","effort":"high"}}}}`},
		}})
	catalogue, err := claudeSelectionOptions(map[string]any{"executable": executable}, root, directory, nil)
	if err != nil || len(catalogue.Models) != 1 || catalogue.Current.Model != "native-model" || catalogue.Current.Effort != "high" || !reflect.DeepEqual(catalogue.Models[0].Efforts, []string{"low", "high"}) {
		t.Fatalf("native catalogue: %+v, %v", catalogue, err)
	}
	frames := strings.Split(strings.TrimSpace(readTestFile(t, echo)), "\n")
	if len(frames) != 2 {
		t.Fatalf("metadata admitted extra frames: %v", frames)
	}
	for i, method := range []string{"initialize", "get_settings"} {
		frame := decodeTestJSON(t, frames[i])
		if jsondoc.Get(frame, "type") != "control_request" || !jsondoc.ValuesEqual(jsondoc.Get(frame, "request"), map[string]any{"subtype": method}) {
			t.Fatalf("unexpected metadata frame: %s", frames[i])
		}
	}
	if _, err := os.Stat(filepath.Join(directory, "source.json")); !os.IsNotExist(err) {
		t.Fatalf("metadata issued a user-turn source: %v", err)
	}
}

func TestClaudeExecutionUsesJobMCPAndOriginalSettings(t *testing.T) {
	root, directory, configRoot := t.TempDir(), t.TempDir(), t.TempDir()
	settingsPath := filepath.Join(configRoot, "settings.json")
	settings := []byte(`{"permissions":{"deny":["mcp__gatetasks__workspace"]},"hooks":{}}`)
	if err := os.WriteFile(settingsPath, settings, 0600); err != nil {
		t.Fatal(err)
	}
	request := map[string]any{"model": "native-model", "reasoning_effort": "high"}
	var original []byte
	for range 2 {
		argv, cwd, err := claudeArguments(request, directory, map[string]any{"executable": "registered-launcher"}, root, map[string]string{"CLAUDE_CONFIG_DIR": configRoot}, "original prompt")
		if err != nil || cwd != root || argsFlag(argv, "--resume") != "" || argsFlag(argv, "--model") != "native-model" || argsFlag(argv, "--effort") != "high" || argsFlag(argv, "--settings") != "" || argsFlag(argv, "--safe-mode") != "" || argsFlag(argv, "--mcp-config") != filepath.Join(directory, "mcp-config.json") {
			t.Fatalf("original execution selection/configuration changed: %v %v", argv, err)
		}
		for _, arg := range argv {
			if arg == "--settings" || arg == "--safe-mode" {
				t.Fatalf("execution overrides original hooks/settings: %v", argv)
			}
		}
		body := []byte(readTestFile(t, filepath.Join(directory, "mcp-config.json")))
		mcp := decodeTestJSON(t, string(body))
		binary, err := os.Executable()
		if err != nil || !jsondoc.ValuesEqual(mcp, map[string]any{"mcpServers": map[string]any{"gatetasks": map[string]any{"command": binary, "args": []any{"harness", "native-tools", directory}, "alwaysLoad": true}}}) {
			t.Fatalf("original managed server/job changed: %v %v", mcp, err)
		}
		if original != nil && string(body) != string(original) {
			t.Fatal("same-job argument preparation changed MCP configuration")
		}
		original = body
	}
	if got := readTestFile(t, settingsPath); got != string(settings) {
		t.Fatalf("native permission/hook settings were rewritten: %s", got)
	}
}

func TestClaudeFastModeRefusalPrecedesUserTurn(t *testing.T) {
	root, directory := resolveNativePath(t.TempDir()), t.TempDir()
	executable, echo := startPeer(t, peerScript{Workspace: root,
		Args:  []string{"--print", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose", "--no-session-persistence", "--tools", "", "--strict-mcp-config", "--safe-mode", "--fast-mode", "on", "--model", "native-model"},
		Steps: []peerStep{{On: `"subtype":"initialize"`, Send: `{"type":"control_response","response":{"subtype":"success","request_id":"models-1","response":{"fast_mode_state":"off","fast_mode_disabled_reason":"preference"}}}`}}})
	binding, err := buildCaptureBinding("claude", map[string]any{"executable": executable})
	if err != nil {
		t.Fatal(err)
	}
	request := map[string]any{"provider": "claude", "binding": binding, "workspace": root, "model": "native-model", "prompt": "must not start", "read_only": true, "options": map[string]any{"fast_mode": "on"}}
	_, err = claudeNative.run(request, directory, ExecutionServices{})
	if err == nil || !strings.Contains(err.Error(), "state=off, reason=preference") {
		t.Fatalf("native speed refusal was hidden: %v", err)
	}
	frames := strings.Split(strings.TrimSpace(readTestFile(t, echo)), "\n")
	if len(frames) != 1 || !jsondoc.ValuesEqual(jsondoc.Get(decodeTestJSON(t, frames[0]), "request"), map[string]any{"subtype": "initialize"}) {
		t.Fatalf("refused speed admitted extra input: %v", frames)
	}
	if err := forEachNativeEvent(directory, func(value any) error {
		if jsondoc.Get(value, "type") == "user" {
			return fmt.Errorf("refused speed admitted a user turn")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestClaudeFastModeChecksNativeTerminalState(t *testing.T) {
	for _, mode := range []string{"on", "off"} {
		request := map[string]any{"options": map[string]any{"fast_mode": mode}}
		for _, state := range []string{"on", "off", "cooldown", ""} {
			err := claudeCheckFastMode(request, map[string]any{"fast_mode_state": state})
			want := mode == state || mode == "on" && state == "cooldown"
			if (err == nil) != want {
				t.Fatalf("mode %s/native %s: %v", mode, state, err)
			}
		}
		argv, _, err := claudeArguments(request, t.TempDir(), map[string]any{"executable": "original-launcher"}, t.TempDir(), map[string]string{"CLAUDE_CONFIG_DIR": t.TempDir()}, "prompt")
		if err != nil || argsFlag(argv, "--fast-mode") != mode {
			t.Fatalf("native speed flag: %v %v", argv, err)
		}
	}
}

func TestClaudeCompactionUsesOriginalNativeStateOnRecovery(t *testing.T) {
	root := t.TempDir()
	state := map[string]any{"enabled": true, "effective_window": 180000, "threshold": 160000, "enforced": true, "source": "settings"}
	initialization := map[string]any{"type": "system", "subtype": "init", "session_id": "session", "cwd": root, "model": "native-model", "effort": "high"}
	budget := map[string]any{"type": "autocompact_state", "session_id": "session", "value": state}
	terminal := map[string]any{"type": "result", "subtype": "success", "is_error": false, "session_id": "session"}
	var lines []string
	for _, event := range []any{initialization, budget, terminal} {
		body, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		lines = append(lines, string(body))
	}
	request := map[string]any{"model": "native-model", "reasoning_effort": "high", "identity": "session", "options": map[string]any{"autoCompactWindow": "200000"}}
	_, directory := meteredNativeJob(t, root, "claude", "original", strings.Join(lines, "\n"), "", request)
	if err := writeAtomicJSON(filepath.Join(directory, "native-source.json"), map[string]any{"sessionId": "session", "workspace": root, "nativeWorkspace": root, "selection": map[string]any{"model": "native-model", "reasoning_effort": "high", "auto_compact_state": state}, "process": map[string]any{"exit_code": 0, "error": ""}}); err != nil {
		t.Fatal(err)
	}
	observed, err := streamObserve(claudeStream, directory, ExecutionServices{})
	if err != nil || !jsondoc.ValuesEqual(jsondoc.Get(jsondoc.Get(observed, "selection"), "auto_compact_state"), state) {
		t.Fatalf("native consumed compaction state was lost: %v %v", observed, err)
	}
	for range 2 {
		recovered, err := claudeNative.reconcile(directory, map[string]any{"exit_code": 0, "error": ""}, ExecutionServices{})
		if err != nil || !jsondoc.ValuesEqual(recovered, observed) {
			t.Fatalf("recovery changed original selection: %v %v", recovered, err)
		}
	}
	if err := os.WriteFile(filepath.Join(directory, "native-events.jsonl"), []byte(lines[0]+"\n"+lines[2]+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := streamObserve(claudeStream, directory, ExecutionServices{}); err == nil || !strings.Contains(err.Error(), "auto-compaction state is missing") {
		t.Fatalf("missing native consumption evidence accepted: %v", err)
	}
	for _, window := range []string{"auto", "100000", "1000000"} {
		request["options"] = map[string]any{"autoCompactWindow": window}
		argv, _, err := claudeArguments(request, t.TempDir(), map[string]any{"executable": "registered-launcher"}, root, map[string]string{"CLAUDE_CONFIG_DIR": t.TempDir()}, "original prompt")
		if err != nil || argsFlag(argv, "--autocompact") != window {
			t.Fatalf("original auto/number option lost: %v %v", argv, err)
		}
	}
}

func TestNativeSelectionReady(t *testing.T) {
	for _, tc := range []struct {
		name      string
		snapshot  nativeSelectionSnapshot
		requested string
		ready     bool
		err       error
	}{
		{name: "unreported"},
		{name: "current reported", snapshot: nativeSelectionSnapshot{current: "native", currentReported: true}, ready: true},
		{name: "explicit no current", snapshot: nativeSelectionSnapshot{currentReported: true}, ready: true},
		{name: "catalogue alone is not current", snapshot: nativeSelectionSnapshot{available: []string{"native"}, availableReported: true}},
		{name: "requested unreported", requested: "native"},
		{name: "requested empty", requested: "native", snapshot: nativeSelectionSnapshot{availableReported: true}},
		{name: "current does not replace catalogue", requested: "native", snapshot: nativeSelectionSnapshot{current: "native", currentReported: true}},
		{name: "current with empty catalogue", requested: "native", snapshot: nativeSelectionSnapshot{current: "native", currentReported: true, availableReported: true}},
		{name: "requested offered", requested: "native", snapshot: nativeSelectionSnapshot{available: []string{"native"}, availableReported: true}, ready: true},
		{name: "requested absent", requested: "native", snapshot: nativeSelectionSnapshot{available: []string{"other"}, availableReported: true}, err: errNativeSelectionUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ready, err := nativeSelectionReady(tc.snapshot, tc.requested)
			if ready != tc.ready || !errors.Is(err, tc.err) {
				t.Fatalf("ready=%v error=%v, want ready=%v error=%v", ready, err, tc.ready, tc.err)
			}
		})
	}
}

func TestNativeSelectionStopsOnReportedEmptyCatalogue(t *testing.T) {
	for _, requested := range []string{"", "chosen"} {
		t.Run(requested, func(t *testing.T) {
			advances := 0
			err := awaitNativeSession(requested, time.Second, func() nativeSelectionSnapshot {
				return nativeSelectionSnapshot{currentReported: true, availableReported: true}
			}, func(*time.Duration) (bool, error) {
				advances++
				return false, errors.New("continued waiting after the completed report")
			})
			var blocked *blockedError
			if !errors.As(err, &blocked) || !blocked.host || !strings.Contains(err.Error(), "native platform reported an empty model catalogue") || advances != 0 {
				t.Fatalf("empty catalogue: advances=%d error=%v", advances, err)
			}
		})
	}
}

func TestNativeSelectionAcceptsEmptyOptionalChoices(t *testing.T) {
	applied := false
	err := awaitNativeSelection("", func() nativeSelectionSnapshot {
		return nativeSelectionSnapshot{currentReported: true, availableReported: true}
	}, func(*time.Duration) (bool, error) {
		t.Fatal("an acknowledged optional setting kept waiting")
		return false, nil
	}, func() error {
		applied = true
		return nil
	})
	if err != nil || !applied {
		t.Fatalf("optional setting: applied=%v error=%v", applied, err)
	}
}

func TestNativeSelectionTimeoutIsPlatformFailure(t *testing.T) {
	err := awaitNativeSession("", time.Second, func() nativeSelectionSnapshot { return nativeSelectionSnapshot{} }, func(*time.Duration) (bool, error) { return false, errNativeTimedOut })
	var blocked *blockedError
	if !errors.As(err, &blocked) || !blocked.host || blocked.model || !strings.Contains(err.Error(), "model readiness") || !strings.Contains(err.Error(), "账号登录与套餐状态") {
		t.Fatalf("model readiness timeout was not a platform failure with account guidance: %v", err)
	}
}

func TestNativeSelectionEstablishmentBudget(t *testing.T) {
	for _, busy := range []bool{false, true} {
		t.Run(strconv.FormatBool(busy), func(t *testing.T) {
			client := &nativeClient{messages: newNativeQueue()}
			calls := 0
			started := time.Now()
			err := awaitNativeSession("", 20*time.Millisecond, func() nativeSelectionSnapshot { return nativeSelectionSnapshot{} }, func(wait *time.Duration) (bool, error) {
				calls++
				if wait == nil || *wait <= 0 {
					t.Fatal("establishment receive has no remaining budget")
				}
				if busy {
					client.messages.put(map[string]any{"method": "telemetry"})
				}
				_, err := client.receive(wait)
				return false, err
			})
			var blocked *blockedError
			if !errors.As(err, &blocked) || !blocked.host || blocked.model || calls == 0 || time.Since(started) > time.Second {
				t.Fatalf("busy=%v calls=%d elapsed=%v error=%v", busy, calls, time.Since(started), err)
			}
		})
	}
}

func TestNativeSelectionChecksDeadlineUpdateReadiness(t *testing.T) {
	for _, ready := range []bool{false, true} {
		t.Run(strconv.FormatBool(ready), func(t *testing.T) {
			current := nativeSelectionSnapshot{}
			advances := 0
			err := awaitNativeSession("", 20*time.Millisecond, func() nativeSelectionSnapshot { return current }, func(wait *time.Duration) (bool, error) {
				advances++
				if advances != 1 || wait == nil || *wait <= 0 {
					t.Fatal("readiness update did not consume the remaining startup budget")
				}
				time.Sleep(*wait)
				current.currentReported = true
				if ready {
					current.availableReported = true
					current.available = []string{"native"}
				}
				return true, nil
			})
			if ready {
				if err != nil {
					t.Fatalf("ready deadline update rejected: %v", err)
				}
			} else {
				var blocked *blockedError
				if !errors.As(err, &blocked) || !blocked.host || !strings.Contains(err.Error(), "NATIVE_MODEL_READINESS_TIMEOUT") {
					t.Fatalf("incomplete deadline update did not time out: %v", err)
				}
			}
		})
	}
}

func TestNativeSelectionPropagatesCancellation(t *testing.T) {
	err := awaitNativeSession("", time.Millisecond, func() nativeSelectionSnapshot { return nativeSelectionSnapshot{} }, func(*time.Duration) (bool, error) {
		time.Sleep(2 * time.Millisecond)
		return false, context.Canceled
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation changed: %v", err)
	}
}

func TestNativeSelectionOptionalConfigurationHasNoStartupDeadline(t *testing.T) {
	current := nativeSelectionSnapshot{}
	applied := false
	err := awaitNativeSelection("", func() nativeSelectionSnapshot { return current }, func(wait *time.Duration) (bool, error) {
		if wait != nil {
			t.Fatal("optional configuration acquired an establishment deadline")
		}
		current.currentReported = true
		return true, nil
	}, func() error {
		applied = true
		return nil
	})
	if err != nil || !applied {
		t.Fatalf("applied=%v error=%v", applied, err)
	}
}

func TestNativeSelectionTimeoutKeepsPlatformDiagnosis(t *testing.T) {
	original := &blockedError{message: "platform account has expired", host: true}
	err := awaitNativeSession("", time.Millisecond, func() nativeSelectionSnapshot { return nativeSelectionSnapshot{} }, func(*time.Duration) (bool, error) {
		time.Sleep(2 * time.Millisecond)
		return false, original
	})
	var blocked *blockedError
	if !errors.As(err, &blocked) || !blocked.host || !strings.HasPrefix(err.Error(), original.Error()+"\n") || !strings.Contains(err.Error(), "账号登录与套餐状态") {
		t.Fatalf("platform diagnosis lost: %v", err)
	}
}
