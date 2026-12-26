package harness

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"formal-gates/internal/jsondoc"
)

// A host failure before any session identity restarts the same job; the
// failed start's evidence is kept aside and the next start begins clean.
func TestExecuteNativeRestartsAFailedPlatformStart(t *testing.T) {
	directory := t.TempDir()
	starts := 0
	impl := nativeImplementation{execute: func(_ any, directory string, _ bool, _ ExecutionServices) (map[string]any, error) {
		starts++
		if _, err := os.Stat(filepath.Join(directory, "host.stderr")); !os.IsNotExist(err) {
			t.Fatalf("start %d inherited the previous start's log: %v", starts, err)
		}
		if err := os.WriteFile(filepath.Join(directory, "host.stderr"), []byte("remote configuration timed out\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if starts < 3 {
			return nil, &blockedError{message: "DEVIN_NATIVE_TIMEOUT: session/new", host: true}
		}
		return nil, nil
	}, observe: func(string, ExecutionServices) (map[string]any, error) {
		return map[string]any{"provider": "devin"}, nil
	}}
	source, err := executeNative(impl, map[string]any{}, directory, false, ExecutionServices{})
	if err != nil || source["provider"] != "devin" || starts != 3 {
		t.Fatalf("source = %v, err = %v, starts = %d", source, err, starts)
	}
	for _, kept := range []string{"host.stderr.start-1", "host.stderr.start-2"} {
		if _, err := os.Stat(filepath.Join(directory, kept)); err != nil {
			t.Fatalf("failed start evidence %s: %v", kept, err)
		}
	}
}

func TestExecuteNativeRestartsOnlyHostStartFailures(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		identity bool
		starts   int
		want     string
	}{
		{"exhausted", &blockedError{message: "DEVIN_TRANSPORT: native ACP process closed its output", host: true}, false, 3,
			"NATIVE_START: the platform session did not start in 3 attempts; last failure: DEVIN_TRANSPORT: native ACP process closed its output"},
		{"started session", &blockedError{message: "DEVIN_TRANSPORT: native ACP process closed its output", host: true}, true, 1,
			"DEVIN_TRANSPORT: native ACP process closed its output"},
		{"program refusal", &blockedError{message: "DEVIN_CONFIG: model selection was not applied"}, false, 1,
			"DEVIN_CONFIG: model selection was not applied"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			directory := t.TempDir()
			if tc.identity {
				if err := writeAtomicJSON(filepath.Join(directory, "identity.json"), map[string]any{"identity": "s-1"}); err != nil {
					t.Fatal(err)
				}
			}
			starts := 0
			impl := nativeImplementation{execute: func(any, string, bool, ExecutionServices) (map[string]any, error) {
				starts++
				return nil, tc.err
			}}
			_, err := executeNative(impl, map[string]any{}, directory, false, ExecutionServices{})
			if err == nil || err.Error() != tc.want || starts != tc.starts {
				t.Fatalf("err = %v, starts = %d", err, starts)
			}
			var blocked *blockedError
			if tc.name == "exhausted" && (!errors.As(err, &blocked) || (&nativeInvocationError{err}).failureClass() != "USER_ACTION_REQUIRED") {
				t.Fatalf("exhausted start is not handed to the user: %T", err)
			}
		})
	}
}

func TestExecuteNativeDoesNotRestartCatalogueProbes(t *testing.T) {
	starts := 0
	failure := &blockedError{message: "DEVIN_TRANSPORT: remote configuration unavailable", host: true}
	impl := nativeImplementation{execute: func(_ any, _ string, probe bool, _ ExecutionServices) (map[string]any, error) {
		if !probe {
			t.Fatal("catalogue request lost its probe identity")
		}
		starts++
		return nil, failure
	}}
	_, err := executeNative(impl, map[string]any{}, t.TempDir(), true, ExecutionServices{})
	if err != failure || starts != 1 {
		t.Fatalf("probe started %d times, error = %v", starts, err)
	}
}

func TestACPEndTurnCountsOnlyModelExecutionFailures(t *testing.T) {
	session := &acpSession{spec: acpSessionSpec{prefix: "DEVIN"}}
	if err := session.endTurn(map[string]any{"stopReason": "end_turn"}); err != nil {
		t.Fatal(err)
	}
	for _, reason := range []string{"max_tokens", "refusal", "cancelled"} {
		err := session.endTurn(map[string]any{"stopReason": reason})
		class := (&nativeInvocationError{err}).failureClass()
		if reason == "cancelled" {
			if class != "USER_ACTION_REQUIRED" {
				t.Fatalf("external cancellation consumed a model attempt: %v", class)
			}
		} else if class != "AGENT_RECOVERABLE_SEMANTIC_ERROR" {
			t.Fatalf("model stop %s was classified as %s", reason, class)
		}
		directory := t.TempDir()
		writeNativeError(directory, &nativeInvocationError{err}, &bytes.Buffer{})
		record, readErr := readJSONFile(filepath.Join(directory, "native-error.json"))
		if readErr != nil || jsondoc.Get(record, "failure_class") != string(class) || jsondoc.Get(record, "error") != "RuntimeBlocked: DEVIN_STOP: "+reason {
			t.Fatalf("failure record = %v %v", record, readErr)
		}
	}
}

// The failure record carries the host's own log tail verbatim, bounded and
// cut at a line start.
func TestWriteNativeErrorCarriesTheHostLogTail(t *testing.T) {
	directory := t.TempDir()
	log := strings.Repeat("startup noise line\n", 400) + "error: Model not found: swe-2-max\nremote config: request timed out after 30s\n"
	if err := os.WriteFile(filepath.Join(directory, "host.stderr"), []byte(log), 0o644); err != nil {
		t.Fatal(err)
	}
	var errout bytes.Buffer
	writeNativeError(directory, &blockedError{message: "DEVIN_NATIVE session/set_config_option: Model not found: swe-2-max. Available models: "}, &errout)
	text := nativeRecordError(t, directory)
	head, tail, found := strings.Cut(text, "\nhost.stderr:\n")
	if !found || head != "RuntimeBlocked: DEVIN_NATIVE session/set_config_option: Model not found: swe-2-max. Available models: " {
		t.Fatalf("error = %q", text)
	}
	if !strings.HasSuffix(tail, "error: Model not found: swe-2-max\nremote config: request timed out after 30s") || !strings.HasPrefix(tail, "startup noise line\n") || len(tail) > nativeLogExcerptBytes {
		t.Fatalf("log tail = %q", tail)
	}
	if errout.String() != text+"\n" {
		t.Fatalf("stderr = %q", errout.String())
	}
}

func TestWriteNativeErrorWithoutHostLog(t *testing.T) {
	directory := t.TempDir()
	writeNativeError(directory, &blockedError{message: "DSH_UNAVAILABLE: dsh is not on PATH"}, &bytes.Buffer{})
	if text := nativeRecordError(t, directory); text != "RuntimeBlocked: DSH_UNAVAILABLE: dsh is not on PATH" {
		t.Fatalf("error = %q", text)
	}
}

// A turn the platform ended on the model's malformed output is a model
// execution failure: it consumes a business attempt and its record carries the
// platform's own error for the resumed session.
func TestACPTurnReportsMalformedOutputAsModelFailure(t *testing.T) {
	for _, malformed := range []string{"DeepSeek Messages stream: tool input is invalid JSON", ""} {
		directory, workspace := resolveNativePath(t.TempDir()), resolveNativePath(t.TempDir())
		steps := []peerStep{
			{On: `"method":"initialize"`, Send: `{"id":"@ID@","result":{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"resume":{},"close":{}}}}}`},
			{On: `"method":"session/new"`, Send: `{"id":"@ID@","result":{"sessionId":"native-session","configOptions":[{"id":"model","currentValue":"native-model","options":[{"value":"native-model"}]}]}}`},
			{On: `"method":"session/prompt"`, Send: `{"id":"@ID@","error":{"code":-32603,"message":"Internal error: turn failed"}}`},
			{On: `"method":"session/close"`, Params: map[string]any{"sessionId": "native-session"}, Send: `{"id":"@ID@","result":{}}`},
		}
		executable, echo := startPeer(t, peerScript{Workspace: workspace, Steps: steps})
		dispatch := &nativeDispatch{directory: directory, workspace: workspace, request: map[string]any{"prompt": "do the task"}}
		session, err := dispatch.connect(acpSessionSpec{prefix: "DSH", argv: []string{executable}, hooks: dshHooks(), capable: dshCapable,
			outputError: func(string) string { return malformed }})
		if err != nil {
			t.Fatal(err)
		}
		if err := session.open(); err != nil {
			t.Fatal(err)
		}
		_, err = session.turn()
		session.close()
		class := (&nativeInvocationError{err}).failureClass()
		if malformed == "" {
			if _, model := err.(*modelOutputError); model || class != "USER_ACTION_REQUIRED" {
				t.Fatalf("another turn failure became a model failure: %T %s", err, class)
			}
			continue
		}
		if err == nil || err.Error() != "DSH_OUTPUT: "+malformed || class != "AGENT_RECOVERABLE_SEMANTIC_ERROR" {
			t.Fatalf("err = %v, class = %s", err, class)
		}
		if strings.Count(readTestFile(t, echo), `"method":"session/prompt"`) != 1 {
			t.Fatal("the job retried the model on its own; the business attempt budget owns retries")
		}
		writeNativeError(directory, &nativeInvocationError{err}, &bytes.Buffer{})
		record, err := readJSONFile(filepath.Join(directory, "native-error.json"))
		if err != nil || jsondoc.Get(record, "model_output") != malformed || jsondoc.Get(record, "failure_class") != "AGENT_RECOVERABLE_SEMANTIC_ERROR" {
			t.Fatalf("failure record = %v %v", record, err)
		}
	}
}

// Resuming the original session after a malformed output sends the platform's
// error and asks for that output again. Other model failures continue the
// original task with the failure; external interruptions keep the issued prompt.
func TestDSHMalformedOutputReadsTheRecordedTurnEnd(t *testing.T) {
	directory := t.TempDir()
	if err := writeAtomicJSON(filepath.Join(directory, "native-source.json"), map[string]any{"sessionId": "s-1", "turn": 2}); err != nil {
		t.Fatal(err)
	}
	claim := func(turn int) string {
		return peerEvent("s-1", dshClaimEvent, map[string]any{"inputId": fmt.Sprint("input-", turn), "turn": turn, "content": []any{}}) + "\n"
	}
	events := claim(1) + `{"sessionId":"s-1","event":{"type":"turn/end","data":{"turn":1,"reason":{"kind":"error","error":{"message":"earlier","code":"MALFORMED_RESPONSE"}}}}}` + "\n" + claim(2)
	if err := os.WriteFile(filepath.Join(directory, "session-events.jsonl"), []byte(events), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := dshMalformedOutput(directory); got != "" {
		t.Fatalf("an earlier turn's ending was taken for the recorded turn: %q", got)
	}
	for _, tc := range []struct{ reason, want string }{
		{`{"kind":"error","error":{"message":"DeepSeek Messages stream: tool input is invalid JSON","code":"MALFORMED_RESPONSE"}}`, "DeepSeek Messages stream: tool input is invalid JSON"},
		{`{"kind":"error","error":{"message":"fetch failed","code":"NETWORK"}}`, ""},
		{`{"kind":"completed"}`, ""},
	} {
		line := `{"sessionId":"s-1","event":{"type":"turn/end","data":{"turn":2,"reason":` + tc.reason + `}}}` + "\n"
		if err := os.WriteFile(filepath.Join(directory, "session-events.jsonl"), []byte(events+line), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := dshMalformedOutput(directory); got != tc.want {
			t.Fatalf("reason %s: got %q", tc.reason, got)
		}
	}
}

func TestCatalogueFailuresFromDevinAreNotSuccessfulEmptyResults(t *testing.T) {
	executable := filepath.Join(t.TempDir(), "missing-devin")
	result, err := devinSelectionOptions(executable, t.TempDir(), nil)
	var blocked *blockedError
	if result != nil || !errors.As(err, &blocked) || !blocked.host || !strings.Contains(err.Error(), filepath.Base(executable)) {
		t.Fatalf("catalogue failure = %v, %v", result, err)
	}
}

func TestExecuteNativeRetriesUnavailableCatalogueWithOriginalReason(t *testing.T) {
	directory, workspace := t.TempDir(), resolveNativePath(t.TempDir())
	reason := "Model not found: requested. Available models: "
	starts := 0
	impl := nativeImplementation{execute: func(any, string, bool, ExecutionServices) (map[string]any, error) {
		starts++
		executable, _ := startPeer(t, peerScript{Workspace: workspace, Steps: []peerStep{
			{On: `"method":"initialize"`, Params: map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}}, Send: `{"id":"@ID@","result":{"protocolVersion":1}}`},
			{On: `"method":"session/new"`, Params: map[string]any{"cwd": workspace, "mcpServers": []any{}}, Send: `{"id":"@ID@","result":{"sessionId":"catalogue-session","configOptions":[{"id":"model","currentValue":"current","options":[{"value":"current"},{"value":"requested"}]}]}}`},
			{On: `"method":"session/set_config_option"`, Params: map[string]any{"sessionId": "catalogue-session", "configId": "model", "value": "requested"}, Send: `{"id":"@ID@","error":{"code":-32002,"message":"Model unavailable","data":{"uri":"Model not found: requested. Available models: "}}}`},
		}})
		dispatch := &nativeDispatch{directory: directory, workspace: workspace, request: map[string]any{"model": "requested"}}
		session, err := dispatch.connect(acpSessionSpec{prefix: "DEVIN", argv: []string{executable}, hooks: devinHooks(), capable: devinCapable})
		if err != nil {
			return nil, err
		}
		defer session.close()
		if err := session.open(); err != nil {
			return nil, err
		}
		return nil, session.configure()
	}}
	_, err := executeNative(impl, map[string]any{}, directory, false, ExecutionServices{})
	var blocked *blockedError
	if starts != nativeStartAttempts || !errors.As(err, &blocked) || !blocked.host || !strings.Contains(err.Error(), reason) {
		t.Fatalf("starts = %d, error = %v", starts, err)
	}
	if _, err := os.Stat(filepath.Join(directory, "identity.json")); !os.IsNotExist(err) {
		t.Fatalf("failed model negotiation recorded an established session: %v", err)
	}
}

func TestExecuteNativeRetriesEmptySessionCatalogue(t *testing.T) {
	directory, workspace := t.TempDir(), resolveNativePath(t.TempDir())
	starts := 0
	impl := nativeImplementation{execute: func(any, string, bool, ExecutionServices) (map[string]any, error) {
		starts++
		executable, echo := startPeer(t, peerScript{Workspace: workspace, Steps: []peerStep{
			{On: `"method":"initialize"`, Send: `{"id":"@ID@","result":{"protocolVersion":1}}`},
			{On: `"method":"session/new"`, Params: map[string]any{"cwd": workspace, "mcpServers": []any{}}, Send: `{"id":"@ID@","result":{"sessionId":"empty-session","configOptions":[{"id":"model","currentValue":"","options":[]}]}}`},
		}})
		dispatch := &nativeDispatch{directory: directory, workspace: workspace, request: map[string]any{}}
		session, err := dispatch.connect(acpSessionSpec{prefix: "DEVIN", argv: []string{executable}, hooks: devinHooks(), capable: devinCapable})
		if err != nil {
			return nil, err
		}
		defer session.close()
		err = session.open()
		if frames := readTestFile(t, echo); strings.Contains(frames, `"method":"session/prompt"`) || strings.Contains(frames, `"method":"session/set_config_option"`) {
			t.Fatalf("empty catalogue admitted execution or selection: %s", frames)
		}
		return nil, err
	}}
	_, err := executeNative(impl, map[string]any{}, directory, false, ExecutionServices{})
	var blocked *blockedError
	if starts != nativeStartAttempts || !errors.As(err, &blocked) || !blocked.host || !strings.Contains(err.Error(), "empty model catalogue") {
		t.Fatalf("starts=%d error=%v", starts, err)
	}
	if _, err := os.Stat(filepath.Join(directory, "identity.json")); !os.IsNotExist(err) {
		t.Fatalf("empty catalogue established a session: %v", err)
	}
}

func TestModelOutputFailureFromNativeResponse(t *testing.T) {
	for _, tc := range []struct {
		name, response, cause string
		model, success        bool
	}{
		{"malformed", `{"id":"@ID@","error":{"code":-32603,"message":"tool input is invalid JSON"}}`, "tool input is invalid JSON", true, false},
		{"coded", `{"id":"@ID@","error":{"code":-32603,"message":"invalid tool arguments","data":{"code":"MALFORMED_RESPONSE"}}}`, "invalid tool arguments", true, false},
		{"account", `{"id":"@ID@","error":{"code":-32000,"message":"account expired: sign in"}}`, "account expired: sign in", false, false},
		{"uncorrelated protocol error", `{"id":null,"error":{"code":-32000,"message":"account expired: sign in"}}`, "account expired: sign in", false, false},
		{"successful text", `{"id":"@ID@","result":{"text":"tool input is invalid JSON"}}`, "", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, directory := resolveNativePath(t.TempDir()), t.TempDir()
			params := map[string]any{"sessionId": "original-session", "prompt": []any{map[string]any{"type": "text", "text": "continue"}}}
			executable, echo := startPeer(t, peerScript{Workspace: root, Steps: []peerStep{
				{On: `"method":"session/prompt"`, Params: params, Send: tc.response},
			}})
			client, err := newNativeClientWithEnv(nativeHooks{requestPrefix: "NATIVE", transportPrefix: "NATIVE"}, []string{executable}, root, directory, nil)
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.request("session/prompt", params, nativeUnbounded)
			client.close()
			if (err == nil) != tc.success {
				t.Fatalf("success=%v, error=%v", tc.success, err)
			}
			if tc.success {
				return
			}
			var malformed *modelOutputError
			if errors.As(err, &malformed) != tc.model || !strings.Contains(err.Error(), tc.cause) {
				t.Fatalf("model=%v cause=%q: %T %v", tc.model, tc.cause, err, err)
			}
			want := "USER_ACTION_REQUIRED"
			if tc.model {
				want = "AGENT_RECOVERABLE_SEMANTIC_ERROR"
			}
			if got := string((&nativeInvocationError{err}).failureClass()); got != want {
				t.Fatalf("failure class=%s, want %s", got, want)
			}
			if strings.Count(readTestFile(t, echo), `"method":"session/prompt"`) != 1 {
				t.Fatal("native response recognition replayed the model call")
			}
		})
	}
}

func TestModelOutputFailureDoesNotCountUnclassifiedNativeErrors(t *testing.T) {
	err := &os.PathError{Op: "read", Path: "native-source.json", Err: os.ErrPermission}
	if got := (&nativeInvocationError{err}).failureClass(); got != "USER_ACTION_REQUIRED" {
		t.Fatalf("unclassified filesystem/platform error consumed a model attempt: %s", got)
	}
}

func TestExecuteNativeKeepsTransportFailureDespiteHistoricalHostLog(t *testing.T) {
	directory := t.TempDir()
	const cause = "tool input is invalid JSON"
	starts := 0
	impl := nativeImplementation{execute: func(any, string, bool, ExecutionServices) (map[string]any, error) {
		starts++
		if err := writeAtomicJSON(filepath.Join(directory, "identity.json"), map[string]any{"identity": "original-session"}); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(directory, "host.stderr"), []byte(cause), 0600); err != nil {
			t.Fatal(err)
		}
		return nil, &blockedError{message: "native turn failed", host: true}
	}}
	_, err := executeNative(impl, map[string]any{}, directory, false, ExecutionServices{})
	var malformed *modelOutputError
	if errors.As(err, &malformed) || err == nil || err.Error() != "native turn failed" || starts != 1 {
		t.Fatalf("started-session failure = %T %v, starts=%d", err, err, starts)
	}
	writeNativeError(directory, &nativeInvocationError{err}, &bytes.Buffer{})
	record, readErr := readJSONFile(filepath.Join(directory, "native-error.json"))
	if readErr != nil || jsondoc.Get(record, "model_output") != nil || jsondoc.Get(record, "failure_class") != "USER_ACTION_REQUIRED" || !strings.Contains(jsondoc.Text(jsondoc.Get(record, "error")), cause) {
		t.Fatalf("historical log changed the failure class or lost its diagnostic: %v %v", record, readErr)
	}
}

func TestCatalogueWaitingReadReportsPlatformFailure(t *testing.T) {
	root, directory := resolveNativePath(t.TempDir()), t.TempDir()
	const cause = "account expired: sign in"
	executable, echo := startPeer(t, peerScript{Workspace: root, Args: []string{"--cwd", root, "app-server"}, Steps: []peerStep{
		{On: `"method":"session/read"`, Params: map[string]any{"sessionId": "selection-session"},
			Send: `{"id":"@ID@","error":{"code":-32000,"message":"account expired: sign in"}}`},
	}})
	client, err := newZcodeClient(map[string]any{"executable": executable}, root, directory, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.client.close()
	client.identity = "selection-session"
	err = client.awaitSelection(map[string]any{})
	var blocked *blockedError
	if !errors.As(err, &blocked) || !blocked.host || !strings.Contains(err.Error(), cause) {
		t.Fatalf("catalogue failure did not reach its caller: %T %v", err, err)
	}
	if strings.Count(readTestFile(t, echo), `"method":"session/read"`) != 1 {
		t.Fatal("catalogue failure repeated the original request")
	}
}

func TestModelOutputFailureFromFailedStreamResult(t *testing.T) {
	for _, adapter := range []streamAdapter{claudeStream, workbuddyStream} {
		for _, exit := range []int{0, 1} {
			for _, session := range []string{"stream-session", "another-session"} {
				directory, root := t.TempDir(), resolveNativePath(t.TempDir())
				processError := ""
				if exit != 0 {
					processError = "exit status 1"
				}
				for name, value := range map[string]any{
					"native-request.json": map[string]any{"identity": "stream-session", "workspace": root},
					"native-source.json": map[string]any{"sessionId": "stream-session", "workspace": root,
						"process": map[string]any{"exit_code": exit, "error": processError}},
				} {
					if err := writeAtomicJSON(filepath.Join(directory, name), value); err != nil {
						t.Fatal(err)
					}
				}
				var events bytes.Buffer
				for _, event := range []any{
					map[string]any{"type": "system", "subtype": "init", "session_id": "stream-session", "cwd": root},
					map[string]any{"type": "result", "session_id": session, "is_error": true, "errors": []any{"tool input is invalid JSON"}},
				} {
					line, err := jsondoc.CanonicalBody(event)
					if err != nil {
						t.Fatal(err)
					}
					events.Write(line)
					events.WriteByte('\n')
				}
				if err := os.WriteFile(filepath.Join(directory, "native-events.jsonl"), events.Bytes(), 0600); err != nil {
					t.Fatal(err)
				}
				_, err := streamObserve(adapter, directory, ExecutionServices{})
				var malformed *modelOutputError
				wantModel := session == "stream-session"
				if errors.As(err, &malformed) != wantModel || err == nil {
					t.Fatalf("%s exit=%d session=%s: %T %v", adapter.prefix, exit, session, err, err)
				}
			}
		}
	}
}

func TestModelOutputFailureFromCursorResult(t *testing.T) {
	for _, exit := range []int{0, 1} {
		directory, root, config := t.TempDir(), resolveNativePath(t.TempDir()), resolveNativePath(t.TempDir())
		const session = "11111111-1111-4111-8111-111111111111"
		processError := ""
		if exit != 0 {
			processError = "exit status 1"
		}
		for name, value := range map[string]any{
			"native-request.json": map[string]any{"workspace": root},
			"native-source.json": map[string]any{"sessionId": session, "workspace": root, "native_config": config,
				"native_store": cursorStore(config, root, session), "native_selection": map[string]any{"model": map[string]any{"displayName": "native-model"}},
				"process": map[string]any{"exit_code": exit, "error": processError}},
		} {
			if err := writeAtomicJSON(filepath.Join(directory, name), value); err != nil {
				t.Fatal(err)
			}
		}
		var events bytes.Buffer
		for _, event := range []any{
			map[string]any{"type": "system", "subtype": "init", "session_id": session, "cwd": root, "model": "native-model"},
			map[string]any{"type": "result", "session_id": session, "request_id": "original-request", "subtype": "error", "is_error": true, "errors": []any{"tool input is invalid JSON"}},
		} {
			line, err := jsondoc.CanonicalBody(event)
			if err != nil {
				t.Fatal(err)
			}
			events.Write(line)
			events.WriteByte('\n')
		}
		if err := os.WriteFile(filepath.Join(directory, "native-events.jsonl"), events.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
		_, err := cursorObserve(directory, ExecutionServices{})
		var malformed *modelOutputError
		if !errors.As(err, &malformed) {
			t.Fatalf("Cursor exit=%d lost its model format error: %T %v", exit, err, err)
		}
	}
}

// A print-mode process that exits before publishing its root session identity
// uses the common bounded host restart, including a clean EOF.
func TestExecuteNativeRestartsStreamExitBeforeIdentity(t *testing.T) {
	for _, base := range []streamAdapter{claudeStream, workbuddyStream} {
		for _, tc := range []struct {
			name     string
			identity bool
			exit     int
			starts   int
			cause    string
		}{
			{"clean EOF before identity", false, 0, nativeStartAttempts, "_BINDING: native session identity is missing"},
			{"failed process before identity", false, 7, nativeStartAttempts, `"exit_code":7`},
			{"failed process after identity", true, 7, 1, `"exit_code":7`},
		} {
			t.Run(base.provider+"/"+tc.name, func(t *testing.T) {
				directory, root := t.TempDir(), resolveNativePath(t.TempDir())
				step := peerStep{Close: true, ExitCode: tc.exit}
				if tc.identity {
					step.Send = `{"type":"system","subtype":"init","session_id":"original-session","cwd":` + strconv.Quote(root) + `}`
				}
				executable, _ := startPeer(t, peerScript{Workspace: root, Args: []string{}, Steps: []peerStep{step}})
				adapter := base
				adapter.arguments = func(any, string, map[string]any, string, map[string]string, string) ([]string, string, error) {
					return []string{executable}, root, nil
				}
				adapter.hooks, adapter.prepareInput, adapter.interaction, adapter.checkMessage = nil, nil, nil, nil
				request := map[string]any{"binding": map[string]any{"launch": map[string]any{"executable": executable}}, "workspace": root, "prompt": "original duty", "read_only": true}
				if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
					t.Fatal(err)
				}
				starts := 0
				impl := nativeImplementation{execute: func(request any, directory string, probe bool, _ ExecutionServices) (map[string]any, error) {
					starts++
					return streamExecute(adapter, request, directory, probe, ExecutionServices{})
				}, observe: func(directory string, services ExecutionServices) (map[string]any, error) {
					return streamObserve(adapter, directory, services)
				}}
				_, err := executeNative(impl, request, directory, false, ExecutionServices{})
				var blocked *blockedError
				if starts != tc.starts || !errors.As(err, &blocked) || blocked.host == tc.identity || !strings.Contains(err.Error(), tc.cause) {
					t.Fatalf("stream exit: starts=%d error=%T %v", starts, err, err)
				}
				if _, statErr := os.Stat(filepath.Join(directory, "identity.json")); os.IsNotExist(statErr) == tc.identity {
					t.Fatalf("root session identity evidence does not match the stream: %v", statErr)
				}
			})
		}
	}
}
