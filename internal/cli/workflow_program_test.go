package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/harness"
)

func repairProgramPeer() int {
	channel := &harness.HostChannel{}
	return harness.ServeToolsWithContext(context.Background(), os.Stdin, os.Stdout, os.Stderr, []any{map[string]any{"name": "resume_installed_run", "inputSchema": map[string]any{"type": "object"}}, map[string]any{"name": "worker", "inputSchema": map[string]any{"type": "object"}}}, func(ctx context.Context, name string, raw json.RawMessage, _ func(any) error, metadata json.RawMessage) (value any, callErr error) {
		defer func() { value, callErr = workflowTypedReply(value, callErr) }()
		if name == "fixture_program_owner" {
			return channel.Forward(ctx, workflowProgramOwnerMethod, raw)
		}
		if name == "fixture_program_call" {
			return workflowProgramReply(channel.Forward(ctx, workflowProgramCallMethod, raw))
		}
		if name == "fixture_private_result" {
			return harness.MCPToolResult{
				Text:     string(raw),
				Metadata: map[string]any{"display": "private candidate"},
			}, nil
		}
		if name == "worker" {
			return map[string]any{"received": string(raw)}, nil
		}
		if name == "confirm_control" {
			return map[string]any{"confirmed": json.RawMessage(raw)}, nil
		}
		if name != "resume_installed_run" {
			return nil, fmt.Errorf("unexpected successor tool %q", name)
		}
		var input map[string]string
		if err := json.Unmarshal(raw, &input); err != nil {
			return nil, err
		}
		if input["runId"] == "native-control" {
			answer, err := channel.NativeControl(ctx, map[string]any{"root": "original-project", "run": 1, "candidate": 17, "summary": "original permission"})
			return map[string]any{"answer": answer}, err
		}
		if input["runId"] == "native-permission" {
			_, err := channel.NativeControl(ctx, map[string]any{"root": "original-project", "run": 1, "material": "original-material", "summary": "worker permission"})
			if !errors.Is(err, harness.ErrHostPermissionRejected) {
				return nil, fmt.Errorf("successor lost the host's permission decision: %v", err)
			}
			return map[string]any{"rejection": err.Error()}, nil
		}
		answer, err := channel.NativeChild(ctx, map[string]any{"operation": "start", "originalRun": input["runId"], "metadata": string(metadata)})
		if err != nil {
			return nil, err
		}
		return map[string]any{"boundary": "HOST_WORKER", "run": map[string]any{"runId": input["runId"]}, "answer": string(answer)}, nil
	}, nil, channel)
}

func callSuccessor(ctx context.Context, program *workflowProgram, tool string, arguments, metadata json.RawMessage) (json.RawMessage, error) {
	program.pin("", 0, "")
	return program.callPinned(ctx, workflowProgramCall{Tool: tool, Arguments: arguments, Metadata: metadata})
}

// successorFacts is what a successor program answers its caller's script.
func successorFacts(raw json.RawMessage, err error) (json.RawMessage, error) {
	reply, err := workflowProgramReply(raw, err)
	facts, _ := reply.Program.(json.RawMessage)
	return facts, err
}

func TestRepairProgramForwardsOriginalNativeOwnerAndKeepsConnection(t *testing.T) {
	const rejection = `{"code":-32000,"message":"original refusal","data":{"name":"ApprovalError","code":"HOST_PERMISSION_REJECTED"}}`
	t.Setenv("FORMAL_GATES_REPAIR_PROGRAM_PEER", "1")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	inReader, inWriter := io.Pipe()
	outReader, outWriter := io.Pipe()
	defer inWriter.Close()
	defer outReader.Close()
	channel := &harness.HostChannel{}
	serverDone := make(chan int, 1)
	successor := make(chan *workflowProgram, 1)
	go func() {
		defer outWriter.Close()
		serverDone <- harness.ServeToolsWithContext(ctx, inReader, outWriter, io.Discard, []any{map[string]any{"name": "run", "inputSchema": map[string]any{"type": "object"}}}, func(callCtx context.Context, name string, raw json.RawMessage, _ func(any) error, metadata json.RawMessage) (any, error) {
			if name == "confirm_control" {
				return workflowProgramReply(callSuccessor(callCtx, <-successor, name, raw, metadata))
			}
			if err := channel.Ping(callCtx); err != nil {
				return nil, err
			}
			binary, err := os.Executable()
			if err != nil {
				return nil, err
			}
			programs := workflowPrograms{ctx: ctx, channel: channel, diagnostics: io.Discard, root: t.TempDir(), target: t.TempDir()}
			program, err := programs.startProgram(binary)
			if err != nil {
				return nil, err
			}
			defer program.Close()
			successor <- program
			value, err := callSuccessor(callCtx, program, "resume_installed_run", json.RawMessage(`{"runId":"run-original"}`), json.RawMessage(`{"owner":"original-host"}`))
			if err != nil {
				return nil, err
			}
			if _, err := callSuccessor(callCtx, program, "worker", json.RawMessage(`{"material":"original-material"}`), nil); err != nil {
				return nil, err
			}
			arguments := json.RawMessage(`{"material":"original-claude-material","source":{"session":"original-parent"}}`)
			original, err := successorFacts(callSuccessor(callCtx, program, "worker", arguments, json.RawMessage(`{"claudecode/toolUseId":"original-claude-call"}`)))
			var received struct{ Received string }
			if err != nil || json.Unmarshal(original, &received) != nil || received.Received != string(arguments) {
				return nil, fmt.Errorf("successor changed original Claude payload: %s: %v", original, err)
			}
			arguments, _ = json.Marshal(map[string]any{"material": strings.Repeat("完整材料😀", 400000), "source": map[string]any{"session": "original-parent"}})
			original, err = successorFacts(callSuccessor(callCtx, program, "worker", arguments, json.RawMessage(`{"claudecode/toolUseId":"original-large-call"}`)))
			if err != nil || json.Unmarshal(original, &received) != nil || received.Received != string(arguments) {
				return nil, fmt.Errorf("successor changed original multipart Claude payload: %v", err)
			}
			control, err := successorFacts(callSuccessor(callCtx, program, "resume_installed_run", json.RawMessage(`{"runId":"native-control"}`), metadata))
			if err != nil || string(control) != `{"answer":{"accepted":true}}` || program.sequence.Load() == 41 {
				return nil, fmt.Errorf("successor lost routed native control or reused its outer ID: %s: %v", control, err)
			}
			permission, err := successorFacts(callSuccessor(callCtx, program, "resume_installed_run", json.RawMessage(`{"runId":"native-permission"}`), metadata))
			var decision struct{ Rejection string }
			if err != nil || json.Unmarshal(permission, &decision) != nil || decision.Rejection != "host formal-gates/nativeControl failed: "+rejection {
				return nil, fmt.Errorf("successor changed the original rejection: %s: %v", permission, err)
			}
			cancelCtx, cancelCall := context.WithTimeout(callCtx, 100*time.Millisecond)
			defer cancelCall()
			if _, err := callSuccessor(cancelCtx, program, "resume_installed_run", json.RawMessage(`{"runId":"run-cancelled"}`), nil); !errors.Is(err, context.DeadlineExceeded) {
				return nil, fmt.Errorf("cancelled successor call: %w", err)
			}
			program.Close()
			if program.command.ProcessState == nil || !program.command.ProcessState.Exited() {
				return nil, fmt.Errorf("successor process remains after connection closure")
			}
			return workflowProgramReply(value, nil)
		}, nil, channel)
	}()
	encoder := json.NewEncoder(inWriter)
	decoder := json.NewDecoder(outReader)
	if err := encoder.Encode(map[string]any{"id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2024-11-05", "capabilities": map[string]any{"experimental": map[string]any{
		"formal-gates/nativeChild":   map[string]any{"provider": "codex", "version": 1},
		"formal-gates/nativeControl": map[string]any{"provider": "deepseek-harness", "version": 2},
	}}}}); err != nil {
		t.Fatal(err)
	}
	var response map[string]json.RawMessage
	if err := decoder.Decode(&response); err != nil {
		t.Fatal(err)
	}
	if err := encoder.Encode(map[string]any{"id": 41, "method": "tools/call", "params": map[string]any{"name": "run", "arguments": map[string]any{}, "_meta": map[string]any{"formal-gates/related-request-id": 41}}}); err != nil {
		t.Fatal(err)
	}
	response = nil
	if err := decoder.Decode(&response); err != nil {
		t.Fatal(err)
	}
	if string(response["method"]) != `"ping"` {
		t.Fatalf("missing original host ping: %s", response)
	}
	if err := encoder.Encode(map[string]any{"id": response["id"], "result": map[string]any{}}); err != nil {
		t.Fatal(err)
	}
	response = nil
	if err := decoder.Decode(&response); err != nil {
		t.Fatal(err)
	}
	var method string
	_ = json.Unmarshal(response["method"], &method)
	if method != "formal-gates/nativeChild" {
		t.Fatalf("request=%s", response)
	}
	var params struct {
		OriginalRun string `json:"originalRun"`
		Metadata    string `json:"metadata"`
	}
	if err := json.Unmarshal(response["params"], &params); err != nil || params.OriginalRun != "run-original" || params.Metadata != `{"owner":"original-host"}` {
		t.Fatalf("identity=%+v err=%v", params, err)
	}
	if err := encoder.Encode(map[string]any{"id": response["id"], "result": map[string]any{"agent": "real-native-child"}}); err != nil {
		t.Fatal(err)
	}
	response = nil
	if err := decoder.Decode(&response); err != nil {
		t.Fatal(err)
	}
	type controlRequest struct {
		Root      string
		Run       int
		Candidate int
		Material  string
		Summary   string
		Metadata  map[string]struct {
			Request int
			Control string
		} `json:"_meta"`
	}
	var control controlRequest
	var reverseID string
	_ = json.Unmarshal(response["id"], &reverseID)
	if string(response["method"]) != `"formal-gates/nativeControl"` || json.Unmarshal(response["params"], &control) != nil ||
		control.Root != "original-project" || control.Run != 1 || control.Candidate != 17 || control.Summary != "original permission" {
		t.Fatalf("successor did not send the original control identity: %s", response)
	}
	relation := control.Metadata["formal-gates/related-request-id"]
	if relation.Request != 41 || relation.Control == "" || relation.Control == reverseID {
		t.Fatalf("the original reverse identity was replaced by the forwarding pipe ID: %s", response)
	}
	arguments := map[string]any{"root": control.Root, "run": control.Run, "candidate": control.Candidate, "summary": control.Summary}
	metadata := map[string]any{"formal-gates/related-request-id": map[string]any{"request": relation.Request, "control": relation.Control}}
	if err := encoder.Encode(map[string]any{"id": 43, "method": "tools/call", "params": map[string]any{
		"name": "confirm_control", "arguments": arguments, "_meta": metadata,
	}}); err != nil {
		t.Fatal(err)
	}
	response = nil
	if err := decoder.Decode(&response); err != nil {
		t.Fatal(err)
	}
	var nested struct {
		Content []struct{ Text string }
		IsError bool
	}
	var delivered struct{ Confirmed json.RawMessage }
	originalArguments, _ := json.Marshal(arguments)
	if string(response["id"]) != "43" || json.Unmarshal(response["result"], &nested) != nil || nested.IsError || len(nested.Content) != 1 ||
		json.Unmarshal([]byte(nested.Content[0].Text), &delivered) != nil || string(delivered.Confirmed) != string(originalArguments) {
		t.Fatalf("successor did not execute the original allowed tool: %s", response)
	}
	if err := encoder.Encode(map[string]any{"id": reverseID, "result": map[string]any{"accepted": true}}); err != nil {
		t.Fatal(err)
	}
	response = nil
	if err := decoder.Decode(&response); err != nil {
		t.Fatal(err)
	}
	var permission controlRequest
	if string(response["method"]) != `"formal-gates/nativeControl"` || json.Unmarshal(response["params"], &permission) != nil ||
		permission.Root != "original-project" || permission.Run != 1 || permission.Material != "original-material" || permission.Summary != "worker permission" ||
		permission.Metadata["formal-gates/related-request-id"].Request != 41 {
		t.Fatalf("successor changed the worker permission request: %s", response)
	}
	if err := encoder.Encode(map[string]any{"id": response["id"], "error": json.RawMessage(rejection)}); err != nil {
		t.Fatal(err)
	}
	response = nil
	if err := decoder.Decode(&response); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(response["params"], &params); err != nil || params.OriginalRun != "run-cancelled" {
		t.Fatalf("cancelled request=%s err=%v", response, err)
	}
	var cancelledID any
	if err := json.Unmarshal(response["id"], &cancelledID); err != nil {
		t.Fatal(err)
	}
	response = nil
	if err := decoder.Decode(&response); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(response["method"], &method); err != nil || method != "notifications/cancelled" {
		t.Fatalf("cancellation=%s err=%v", response, err)
	}
	var cancellation struct {
		RequestID any `json:"requestId"`
	}
	if err := json.Unmarshal(response["params"], &cancellation); err != nil || cancellation.RequestID != cancelledID {
		t.Fatal("cancellation changed original host request identity", err)
	}
	response = nil
	if err := decoder.Decode(&response); err != nil {
		t.Fatal(err)
	}
	var result struct {
		IsError    bool `json:"isError"`
		Structured struct {
			Boundary string `json:"boundary"`
		} `json:"structuredContent"`
	}
	if err := json.Unmarshal(response["result"], &result); err != nil || result.IsError || result.Structured.Boundary != "HOST_WORKER" {
		t.Fatalf("response=%s err=%v", response, err)
	}
	_ = inWriter.Close()
	select {
	case code := <-serverDone:
		if code != 0 {
			t.Fatal(code)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}
