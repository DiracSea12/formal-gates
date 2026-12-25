//go:build !windows

package harness

// A local app-server peer checks complete native RPC parameters and original
// reply identities. It persists native history across real process exits;
// inputs select distinct threads, turns, answers and usage. No installed host
// or model is started.

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/commandline"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	engineWorkflow "formal-gates/internal/engine/workflow"
	proofcodec "formal-gates/internal/harness/proof"
	"formal-gates/internal/settings"
)

type codexPeerInput struct {
	Workspace           string         `json:"workspace"`
	Home                string         `json:"home"`
	Config              string         `json:"config"`
	ThreadParams        map[string]any `json:"thread_params"`
	ToolArgument        string         `json:"tool_argument"`
	TurnParams          map[string]any `json:"turn_params"`
	Configuration       map[string]any `json:"configuration"`
	Mode                string         `json:"mode"`
	MessageText         string         `json:"message_text,omitempty"`
	Reverse             []any          `json:"reverse"`
	Answer              map[string]any `json:"answer,omitempty"`
	Replies             []any          `json:"replies"`
	WorkerAction        string         `json:"worker_action,omitempty"`
	WorkerAttempt       string         `json:"worker_attempt,omitempty"`
	WorkerMaterial      string         `json:"-"`
	WaitAfterSubmission bool           `json:"wait_after_submission,omitempty"`
}

func codexPeerID(text string) string {
	sum := sha256.Sum256([]byte(text))
	return fmt.Sprintf("%x-%x-7%03x-8%03x-%x", sum[0:4], sum[4:6], (int(sum[6])<<8|int(sum[7]))&0xfff, (int(sum[8])<<8|int(sum[9]))&0xfff, sum[10:16])
}

func TestCodexRPCPeer(t *testing.T) {
	args := os.Args
	for len(args) > 0 && args[0] != "--" {
		args = args[1:]
	}
	if len(args) == 0 {
		return
	}
	args = args[1:]
	if len(args) != 4 || !reflect.DeepEqual(args[:3], []string{"app-server", "--stdio", "-c"}) {
		panic("native argv differs")
	}
	script := os.Getenv("CODEX_PEER_SCRIPT")
	if script == "" {
		script = filepath.Join(os.Getenv("CODEX_HOME"), "peer.json")
	}
	raw, err := os.ReadFile(script)
	if err != nil {
		panic(err)
	}
	var peer codexPeerInput
	if err = json.Unmarshal(raw, &peer); err != nil {
		panic(err)
	}
	cwd, _ := os.Getwd()
	workflowRetry := peer.Mode == "workflow-retry"
	workflow := workflowRetry || peer.Mode == "workflow-progress" || peer.Mode == "workflow-decision" || peer.Mode == "workflow-invalid-review" || peer.Mode == "workflow-held" || peer.Mode == "workflow-disconnected"
	var workflowRequest map[string]any
	if workflow {
		decodeCommand := func(argument string) string {
			index := strings.Index(argument, "command=")
			if index < 0 {
				panic("native hook command is missing")
			}
			var command string
			if err := json.NewDecoder(strings.NewReader(argument[index+len("command="):])).Decode(&command); err != nil {
				panic(err)
			}
			return command
		}
		original, actual := decodeCommand(peer.ToolArgument), decodeCommand(args[3])
		prefix := " harness codex-tool-permission "
		originalPrefix, _, ok := strings.Cut(original, prefix)
		actualPrefix, directory, actualOK := strings.Cut(actual, prefix)
		if !ok || !actualOK || originalPrefix != actualPrefix || directory == "" {
			panic("native hook executable or command differs")
		}
		if strings.HasPrefix(directory, "'") && strings.HasSuffix(directory, "'") {
			directory = strings.ReplaceAll(directory[1:len(directory)-1], "'\\''", "'")
		}
		request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
		if err != nil {
			panic(err)
		}
		if resolveNativePath(textOf(getOf(request, "workspace"))) != resolveNativePath(cwd) {
			panic("native hook directory belongs to another workspace")
		}
		peer.WorkerMaterial = textOf(getOf(getOf(getOf(request, "engine"), "workerMaterial"), "path"))
		workflowRequest = objectOrEmpty(request)
	} else if args[3] != peer.ToolArgument {
		panic(fmt.Sprintf("native hook argument differs: %s != %s", args[3], peer.ToolArgument))
	}
	if (!workflow && !vcs.SamePath(cwd, peer.Workspace)) || !vcs.SamePath(os.Getenv("HOME"), peer.Home) {
		panic(fmt.Sprintf("native environment/workspace differs: cwd=%q want=%q HOME=%q want=%q", cwd, peer.Workspace, os.Getenv("HOME"), peer.Home))
	}
	if os.Getenv("CODEX_HOME") != peer.Config {
		panic("native CODEX_HOME differs")
	}
	log, err := os.OpenFile(filepath.Join(os.Getenv("CODEX_HOME"), "rpc.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		panic(err)
	}
	defer log.Close()
	emit := func(frame any) {
		line, _ := json.Marshal(frame)
		os.Stdout.Write(append(line, '\n'))
	}
	reply := func(frame any, result any) {
		emit(map[string]any{"id": getOf(frame, "id"), "result": result})
	}
	reader := bufio.NewReader(os.Stdin)
	readMessage := func() (any, error) {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			if len(line) != 0 {
				return nil, fmt.Errorf("partial native request: %w", io.ErrUnexpectedEOF)
			}
			return nil, err
		}
		log.Write(line)
		return decodeNativeJSON(line)
	}
	read := func() any {
		value, err := readMessage()
		if err != nil {
			panic(err)
		}
		return value
	}
	check := func(got, want any) {
		if !proofcodec.ValuesEqual(got, want) {
			panic(fmt.Sprintf("native input differs: %s != %s", textOf(got), textOf(want)))
		}
	}
	frame := read()
	check(getOf(frame, "method"), "initialize")
	check(getOf(frame, "params"), map[string]any{"clientInfo": map[string]any{"name": "formal-gates", "title": "Formal Gates", "version": "1"}, "capabilities": map[string]any{"experimentalApi": true}})
	reply(frame, map[string]any{"userAgent": "codex-cli/0.154.0", "codexHome": os.Getenv("CODEX_HOME"), "platformFamily": "unix", "platformOs": "macos"})
	frame = read()
	check(frame, map[string]any{"method": "initialized", "params": map[string]any{}})
	if peer.Mode == "probe" {
		line, err := reader.ReadBytes('\n')
		if len(line) != 0 {
			panic("probe started native work")
		}
		if err != io.EOF {
			panic(err)
		}
		os.Exit(0)
	}
	frame = read()
	method := getOf(frame, "method")
	if workflow {
		params := objectOrEmpty(getOf(frame, "params"))
		check(params["cwd"], cwd)
		peer.ThreadParams = params
	} else {
		check(getOf(frame, "params"), peer.ThreadParams)
	}
	thread := codexPeerID(peer.Workspace + textOf(peer.TurnParams))
	if workflow {
		thread = codexPeerID(cwd + fmt.Sprint(os.Getpid()) + textOf(peer.ThreadParams))
	}
	historyPath := func(id string) string {
		return filepath.Join(os.Getenv("CODEX_HOME"), id+".json")
	}
	toolPath := func(id string) string {
		return filepath.Join(os.Getenv("CODEX_HOME"), id+".tools.json")
	}
	var declaredTools []any
	var history []string
	if proofcodec.ValuesEqual(method, "thread/resume") {
		thread = textOf(peer.ThreadParams["threadId"])
		historyRaw, err := os.ReadFile(historyPath(thread))
		if err != nil || peer.Mode == "auth" {
			message := "peer reports stored thread missing"
			if peer.Mode == "auth" {
				message = "authentication required"
			}
			emit(map[string]any{"id": getOf(frame, "id"), "error": map[string]any{"code": -32000, "message": message, "data": map[string]any{"threadId": thread}}})
			os.Exit(0)
		}
		json.Unmarshal(historyRaw, &history)
		if getOf(frame, "params").(map[string]any)["dynamicTools"] != nil {
			panic("resume cannot replace native tool declarations")
		}
		body, err := os.ReadFile(toolPath(thread))
		if err != nil {
			panic(err)
		}
		if err := json.Unmarshal(body, &declaredTools); err != nil {
			panic(err)
		}
	} else {
		check(method, "thread/start")
		if peer.Mode == "workspace-refused" || peer.Mode == "auth" {
			message := "native workspace refused"
			if peer.Mode == "auth" {
				message = "authentication required"
			}
			emit(map[string]any{"id": getOf(frame, "id"), "error": map[string]any{"code": -32000, "message": message, "data": map[string]any{"cwd": cwd}}})
			os.Exit(0)
		}
		declaredTools = listOf(getOf(getOf(frame, "params"), "dynamicTools"))
		body, err := json.Marshal(declaredTools)
		if err != nil {
			panic(err)
		}
		if err := os.WriteFile(toolPath(thread), body, 0600); err != nil {
			panic(err)
		}
	}
	originalThread := thread
	nativeThread := map[string]any{"id": thread, "sessionId": codexPeerID("shared tree"), "cliVersion": "0.154.0", "createdAt": 1, "updatedAt": 1, "cwd": cwd, "ephemeral": false, "modelProvider": "peer", "preview": "peer history", "projectId": nil, "source": "appServer", "status": map[string]any{"type": "idle"}, "turns": []any{}, "path": historyPath(thread)}
	var retryTranscript *json.Encoder
	if workflow {
		transcript := filepath.Join(peer.Config, thread+".jsonl")
		nativeThread["path"] = transcript
		if workflowRetry {
			file, err := os.OpenFile(transcript, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
			if err != nil {
				panic(err)
			}
			defer file.Close()
			retryTranscript = json.NewEncoder(file)
		}
	}
	recordRetry := func(kind string, payload map[string]any) {
		if err := retryTranscript.Encode(map[string]any{"type": kind, "payload": payload}); err != nil {
			panic(err)
		}
	}
	recordRetryUsage := func(turn string, input, output int) {
		recordRetry("token_usage_record", map[string]any{"thread_id": thread, "turn_id": turn,
			"response_id": "response-" + turn, "model": "peer-default",
			"usage": map[string]any{"input_tokens": input, "cached_input_tokens": 0, "output_tokens": output}})
	}
	configuration := map[string]any{}
	for key, value := range peer.Configuration {
		configuration[key] = value
	}
	if proofcodec.ValuesEqual(peer.ThreadParams["sandbox"], "read-only") && peer.Mode != "writable_review" {
		configuration["sandbox"] = map[string]any{"type": "readOnly"}
	}
	configuration["model"] = getOrOf(peer.ThreadParams, "model", peer.Configuration["model"])
	if peer.Mode == "selection" {
		configuration["model"] = "wrong-model"
	}
	configuration["thread"] = nativeThread
	configuration["modelProvider"] = "peer"
	configuration["cwd"] = cwd
	reply(frame, configuration)
	if peer.Mode == "selection" || peer.Mode == "writable_review" {
		if _, err := io.Copy(io.Discard, reader); err != nil {
			panic(err)
		}
		os.Exit(0)
	}
	frame = read()
	check(getOf(frame, "method"), "turn/start")
	expected := map[string]any{}
	for k, v := range peer.TurnParams {
		expected[k] = v
	}
	expected["threadId"] = thread
	if workflow {
		expected = objectOrEmpty(getOf(frame, "params"))
		check(expected["threadId"], thread)
	} else {
		check(getOf(frame, "params"), expected)
	}
	if getOf(getOf(frame, "params"), "outputSchema") != nil {
		panic("native worker must submit via its declared semantic tool")
	}
	turn := codexPeerID(thread + textOf(expected) + fmt.Sprint(len(history)))
	reply(frame, map[string]any{"turn": map[string]any{"id": turn, "items": []any{}, "status": "inProgress"}})
	// Persist the original prompt immediately: interrupt/transport close leaves
	// this context available to the next native thread/resume process.
	prompt := textOf(getOf(listOf(expected["input"])[0], "text"))
	history = append(history, prompt)
	historyRaw, _ := json.Marshal(history)
	os.WriteFile(historyPath(originalThread), historyRaw, 0o644)
	for i, reverse := range peer.Reverse {
		params := objectOrEmpty(getOf(reverse, "params"))
		params["threadId"] = thread
		params["turnId"] = turn
		ident := fmt.Sprintf("question-%d", i)
		emit(map[string]any{"id": ident, "method": getOf(reverse, "method"), "params": params})
		answered := read()
		check(getOf(answered, "id"), ident)
		check(getOf(answered, "result"), peer.Replies[i])
		emit(map[string]any{"method": "item/completed", "params": map[string]any{"threadId": thread, "turnId": turn, "item": map[string]any{"type": "commandExecution", "id": getOf(params, "itemId"), "command": "echo", "cwd": cwd, "status": "completed", "commandActions": []any{}}, "completedAtMs": 1}})
	}
	holdTurn := func() {
		if err := os.WriteFile(filepath.Join(peer.Config, "held-turn"), []byte(thread+"\n"+turn), 0600); err != nil {
			panic(err)
		}
		for {
			if _, err := os.Stat(filepath.Join(peer.Config, "release-turn")); err == nil {
				break
			} else if !os.IsNotExist(err) {
				panic(err)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	closeThread := func(request any) {
		check(getOf(request, "method"), "thread/unsubscribe")
		check(getOf(request, "params"), map[string]any{"threadId": thread})
		reply(request, map[string]any{})
		line, err := reader.ReadBytes('\n')
		if len(line) != 0 {
			panic("unexpected work after unsubscribe")
		}
		if err != io.EOF {
			panic(err)
		}
	}
	interruptTurn := func(request any) {
		check(getOf(request, "method"), "turn/interrupt")
		check(getOf(request, "params"), map[string]any{"threadId": thread, "turnId": turn})
		reply(request, map[string]any{})
	}
	if peer.Mode == "workflow-disconnected" || peer.Mode == "workflow-held" && !peer.WaitAfterSubmission {
		holdTurn()
		if peer.Mode == "workflow-disconnected" {
			os.Exit(0)
		}
	}
	if peer.Mode == "steer" || peer.Mode == "steer-unacknowledged" || workflowRetry && peer.MessageText != "" {
		frame = read()
		check(getOf(frame, "method"), "turn/steer")
		check(getOf(frame, "params"), map[string]any{"threadId": thread, "expectedTurnId": turn, "input": []any{map[string]any{"type": "text", "text": peer.MessageText, "text_elements": []any{}}}})
		if peer.Mode != "steer-unacknowledged" {
			reply(frame, map[string]any{"turnId": turn})
		}
	}
	status := "completed"
	if peer.Mode == "wait" {
		interruptTurn(read())
		status = "interrupted"
	}
	if peer.Mode == "failed" || peer.Mode == "interrupted" {
		status = peer.Mode
	}
	answer := map[string]any{"status": "PASS", "summary": strings.Join(history, " / "), "findings": []any{}, "check_reviews": map[string]any{}}
	if workflow {
		body, err := os.ReadFile(peer.WorkerMaterial)
		if err != nil {
			panic(err)
		}
		var material worker.Material
		if err := json.Unmarshal(body, &material); err != nil {
			panic(err)
		}
		input := material.Input
		check(material.Prompt, workflowRequest["prompt"])
		check(material.ReadOnly, workflowRequest["read_only"])
		ref := getOf(getOf(workflowRequest, "engine"), "workerMaterial")
		check(input.Pending.ActionID, getOf(ref, "actionId"))
		check(input.Pending.AttemptID, getOf(ref, "attemptId"))
		check(material.ReadOnly, getOf(ref, "readOnly"))
		var sandbox any
		if material.ReadOnly {
			sandbox = "read-only"
		}
		check(peer.ThreadParams["sandbox"], sandbox)
		wire, err := codexTurnParameters(workflowRequest, thread)
		if err != nil {
			panic(err)
		}
		check(expected, wire)
		if !workflowRetry && peer.Mode != "workflow-invalid-review" && (input.Validation == nil || input.Validation.Workspace == nil || resolveNativePath(input.Validation.Workspace.Path) != resolveNativePath(cwd)) {
			panic("native worker workspace differs from original input")
		}
		if peer.Mode != "workflow-decision" && (input.Pending.ActionID == "" || input.Pending.AttemptID == "" || input.Provider != "codex") {
			panic("native worker has no original dispatch identity")
		}
		domain := map[string]any{"interruptionReason": "The gate peer needs an explicit user decision"}
		if workflowRetry {
			if input.Review == nil || input.Review.Action != "product-review" || !material.ReadOnly {
				panic("retry fixture received another duty or write access")
			}
			recordRetry("session_meta", map[string]any{"id": thread, "session_id": nativeThread["sessionId"], "source": "appServer"})
			recordRetry("event_msg", map[string]any{"type": "task_started", "turn_id": turn})
			for index := 1; index <= definition.BusinessAttemptLimit; index++ {
				diagnostic := map[string]any{"message": fmt.Sprintf("tool input is invalid JSON\noriginal review failure %d", index), "codexErrorInfo": "other"}
				failure := map[string]any{"id": turn, "status": "failed", "error": diagnostic}
				recordRetryUsage(turn, len(prompt), index)
				recordRetry("event_msg", map[string]any{"type": "turn_aborted", "turn_id": turn, "reason": "failed"})
				emit(map[string]any{"method": "error", "params": map[string]any{"threadId": thread, "turnId": turn, "error": diagnostic, "willRetry": false}})
				emit(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": thread, "turn": failure}})
				frame = read()
				if index == definition.BusinessAttemptLimit {
					if getOf(frame, "method") == "turn/interrupt" {
						interruptTurn(frame)
						var err error
						frame, err = readMessage()
						if err == io.EOF {
							return
						}
						if err != nil {
							panic(err)
						}
						closeThread(frame)
						return
					}
					if getOf(frame, "method") == "thread/unsubscribe" {
						closeThread(frame)
						return
					}
				}
				check(getOf(frame, "method"), "turn/start")
				prompt = "Continue the original task from its current progress. If its context has a ruling section, follow it. Codex turn " + turn + " failed with this original error:\nModelOutput: CODEX_OUTPUT: " + textOf(diagnostic)
				next := maps.Clone(expected)
				next["input"] = []any{map[string]any{"type": "text", "text": prompt}}
				check(getOf(frame, "params"), next)
				turn = codexPeerID(thread + prompt)
				history = append(history, prompt)
				recordRetry("event_msg", map[string]any{"type": "task_started", "turn_id": turn})
				reply(frame, map[string]any{"turn": map[string]any{"id": turn, "items": []any{}, "status": "inProgress"}})
			}
			domain = map[string]any{"findings": []any{}}
		}
		if peer.Mode == "workflow-invalid-review" {
			if input.Review == nil || input.Handler != "engine.review.worker.v3" {
				panic("invalid review fixture received another duty")
			}
			domain = map[string]any{"findings": []any{map[string]any{"severity": "P9", "message": "The review finding has an unclassified severity"}}}
		}
		if peer.Mode == "workflow-held" && input.Handler == "engine.development.batch.v6" {
			check(input.Pending.ActionID, peer.WorkerAction)
			check(input.Pending.AttemptID, peer.WorkerAttempt)
			if err := os.WriteFile(filepath.Join(cwd, "app.go"), []byte("package main\nfunc main() { println(\"completed\") }\n"), 0600); err != nil {
				panic(err)
			}
			dod := []string{}
			for range input.Validation.Development.Batch.DoD {
				dod = append(dod, "Delivered actual app.go")
			}
			domain = map[string]any{"summary": "Delivered held original task", "completion": map[string]any{"dod": dod, "handoff": "Ready for approved checks"}}
		}

		if input.Handler == "engine.development.batch.v6" && peer.Mode == "workflow-progress" {
			check(input.Pending.ActionID, peer.WorkerAction)
			check(input.Pending.AttemptID, peer.WorkerAttempt)
			if len(history) > 1 && (input.Validation.Development.Result == nil || input.Validation.Development.Result.Validation == nil || input.Validation.Development.Result.Validation.Development == nil || input.Validation.Development.Result.Validation.Development.RemainingWork == "") {
				panic("native continuation lost original remaining work")
			}
			if len(history) <= 2 {
				domain = map[string]any{"summary": fmt.Sprintf("Completed part %d of the same task", len(history)), "remainingWork": "Finish the same app.go delivery"}
			} else {
				if len(history) != 3 {
					panic("native worker repeated completed scope")
				}
				if err := os.WriteFile(filepath.Join(cwd, "app.go"), []byte("package main\nfunc main() { println(\"completed\") }\n"), 0600); err != nil {
					panic(err)
				}
				dod := []string{}
				for range input.Validation.Development.Batch.DoD {
					dod = append(dod, "The fixture delivered the actual app.go file")
				}
				domain = map[string]any{"summary": "Delivered app.go", "completion": map[string]any{"dod": dod, "handoff": "Ready for the approved project checks"}}
			}
		}
		if completion, ok := domain["completion"].(map[string]any); ok {
			if len(input.RequirementPoints) != 1 || input.RequirementPoints[0].ID != "AC-001" || input.RequirementPoints[0].Text != "go run app.go 退出 0，并输出一行非空完成文本。" {
				panic("native completion received another requirement duty")
			}
			command := exec.Command("go", "run", "app.go")
			command.Dir = cwd
			output, err := command.CombinedOutput()
			if err != nil || len(bytes.TrimSpace(output)) == 0 || len(bytes.Split(bytes.TrimSpace(output), []byte{'\n'})) != 1 {
				panic(fmt.Sprintf("actual native completion command failed: %v %s", err, output))
			}
			completion["requirements"] = []string{"go run app.go exited 0 and returned one completion line: " + string(output)}
		}
		answer = domain
	}
	if peer.Answer != nil {
		answer = peer.Answer
	}
	if status == "completed" && peer.Mode != "bad_json" && peer.Mode != "commentary" {
		var semanticSchema any
		for _, tool := range declaredTools {
			if getOf(tool, "name") == nativeSemanticTool {
				semanticSchema = getOf(tool, "inputSchema")
			}
		}
		if getOf(semanticSchema, "type") != "object" {
			panic("semantic tool was not declared")
		}
		emit(map[string]any{"id": "semantic-submit", "method": "item/tool/call", "params": map[string]any{"threadId": thread, "turnId": turn, "callId": "semantic-submit", "tool": nativeSemanticTool, "arguments": answer}})
		accepted := read()
		check(getOf(accepted, "id"), "semantic-submit")
		if getOf(getOf(accepted, "result"), "success") != true {
			panic("semantic submission rejected: " + textOf(accepted))
		}
		if peer.WaitAfterSubmission {
			holdTurn()
		}
	}
	text := []byte("Completed the semantic tool submission.")
	if peer.Mode == "bad_json" {
		text = []byte("invalid business json")
	}
	phase := any("final_answer")
	if peer.Mode == "unknown" {
		phase = nil
	}
	if peer.Mode == "commentary" {
		phase = "commentary"
	}
	item := map[string]any{"id": codexPeerID(turn + "message"), "type": "agentMessage", "text": string(text), "phase": phase}
	eventThread, eventTurn := thread, turn
	if peer.Mode == "wrong_thread" {
		eventThread = codexPeerID("child")
	}
	if peer.Mode == "wrong_turn" {
		eventTurn = codexPeerID("other turn")
	}
	emit(map[string]any{"method": "item/completed", "params": map[string]any{"threadId": eventThread, "turnId": eventTurn, "item": item, "completedAtMs": 2}})
	usage := map[string]any{"last": map[string]any{"inputTokens": len(prompt), "cachedInputTokens": 0, "outputTokens": len(text), "reasoningOutputTokens": 0, "totalTokens": len(prompt) + len(text)}, "total": map[string]any{"inputTokens": len(strings.Join(history, "")), "cachedInputTokens": 0, "outputTokens": len(text), "reasoningOutputTokens": 0, "totalTokens": len(prompt) + len(text)}, "modelContextWindow": 10000}
	if workflowRetry {
		recordRetryUsage(turn, len(prompt), len(text))
		recordRetry("event_msg", map[string]any{"type": "task_complete", "turn_id": turn})
	} else if workflow {
		path := filepath.Join(peer.Config, thread+".jsonl")
		previousOutput := 0
		if body, err := os.ReadFile(path); err == nil {
			for _, line := range bytes.Split(body, []byte{'\n'}) {
				if len(line) == 0 {
					continue
				}
				record, err := decodeNativeJSON(line)
				if err != nil {
					panic(err)
				}
				previousOutput += intOf(getOf(getOf(getOf(record, "payload"), "usage"), "output_tokens"))
			}
		} else if !os.IsNotExist(err) {
			panic(err)
		}
		cumulativeOutput := previousOutput + len(text)
		usage["total"] = map[string]any{"inputTokens": len(strings.Join(history, "")), "cachedInputTokens": 0, "outputTokens": cumulativeOutput, "reasoningOutputTokens": 0, "totalTokens": len(strings.Join(history, "")) + cumulativeOutput}
		record := map[string]any{"type": "token_usage_record", "payload": map[string]any{"response_id": turn, "model": "peer-default", "usage": map[string]any{"input_tokens": len(prompt), "cached_input_tokens": 0, "output_tokens": len(text)}, "thread_token_usage": map[string]any{"input_tokens": len(strings.Join(history, "")), "cached_input_tokens": 0, "output_tokens": cumulativeOutput}}}
		line, err := json.Marshal(record)
		if err != nil {
			panic(err)
		}
		file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			panic(err)
		}
		if _, err := file.Write(append(line, '\n')); err != nil {
			panic(err)
		}
		if err := file.Close(); err != nil {
			panic(err)
		}
	}
	for i := 0; i < 2; i++ {
		emit(map[string]any{"method": "thread/tokenUsage/updated", "params": map[string]any{"threadId": eventThread, "turnId": eventTurn, "tokenUsage": usage}})
	}
	if peer.Mode == "drop" || peer.Mode == "wrong_thread" || peer.Mode == "wrong_turn" {
		os.Exit(0)
	}
	emit(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": eventThread, "turn": map[string]any{"id": eventTurn, "status": status, "items": []any{map[string]any{"id": codexPeerID(turn + "comment"), "type": "agentMessage", "text": "late commentary", "phase": "commentary"}, item}}}})
	closeThread(read())
	if peer.Mode == "nonzero" {
		os.Exit(3)
	}
	os.Exit(0)
}

type codexScenario struct {
	request                            map[string]any
	peer                               codexPeerInput
	directory, workspace, home, config string
	runtime, runID                     string
	issued                             engineWorkflow.ExecutionOperation
}

func (s *codexScenario) useIssuedExecution(t *testing.T, operation engineWorkflow.ExecutionOperation) {
	t.Helper()
	original, err := os.ReadFile(filepath.Join(operation.Directory, "native-request.json"))
	if err != nil || !bytes.Equal(original, operation.Request) || definition.Digest(original) != operation.RequestDigest {
		t.Fatal("fixture runner request differs from its issued operation", err)
	}
	request, err := decodeNativeJSON(original)
	if err != nil {
		t.Fatal(err)
	}
	s.issued, s.request, s.directory = operation, objectOrEmpty(request), operation.Directory
}

func (s *codexScenario) environment() []string {
	return testkit.HostFilteredEnvironment(os.Environ(), "HOME="+s.home, "USERPROFILE="+s.home, "CODEX_HOME="+s.config,
		"PATH="+filepath.Dir(s.home)+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func (s *codexScenario) command(binary string, args ...string) *exec.Cmd {
	command := exec.Command(binary, args...)
	command.Env = s.environment()
	return command
}

func (s *codexScenario) nativeSettings() settings.Values {
	return settings.Values{Native: map[string]string{
		"codexExecutable": filepath.Join(filepath.Dir(s.home), "codex"),
		"codexHome":       s.home, "codexConfigRoot": s.config,
	}}
}

func newCodexScenario(t *testing.T) *codexScenario {
	t.Helper()
	root := resolveNativePath(t.TempDir())
	workspace := filepath.Join(root, "workspace")
	home := filepath.Join(root, "home")
	config := filepath.Join(home, "codex")
	directory := filepath.Join(root, "job")
	for _, p := range []string{workspace, config, directory} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	executable, _ := os.Executable()
	script := filepath.Join(root, "codex")
	quote := func(s string) string {
		return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
	}
	if err := os.WriteFile(script, []byte("#!/bin/sh\nCODEX_PEER_SCRIPT=\"${CODEX_HOME}/peer.json\" exec "+quote(executable)+" -test.run=^TestCodexRPCPeer$ -- \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	binding, err := buildCaptureBinding("codex", map[string]any{"executable": script})
	if err != nil {
		t.Fatal(err)
	}
	binding["environment"] = map[string]any{"HOME": home, "CODEX_HOME": config}
	request := map[string]any{"provider": "codex", "binding": binding, "workspace": workspace, "prompt": "original prompt", "read_only": false, "model": "peer-model", "reasoning_effort": "high"}
	s := &codexScenario{request: request, directory: directory, workspace: workspace, home: home, config: config}
	// Retain raw local peer evidence when the execution harness requests it.
	// This is test output only; the production adapter has no fixture input.
	if evidence := os.Getenv("CODEX_NATIVE_TEST_EVIDENCE"); evidence != "" {
		target := filepath.Join(evidence, strings.ReplaceAll(t.Name(), "/", "_")+"_"+filepath.Base(root))
		t.Cleanup(func() {
			err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
				if err != nil {
					return err
				}
				relative, err := filepath.Rel(root, path)
				if err != nil {
					return err
				}
				output := filepath.Join(target, relative)
				if entry.IsDir() {
					return os.MkdirAll(output, 0o755)
				}
				data, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				return os.WriteFile(output, data, 0o644)
			})
			if err != nil {
				t.Errorf("retain raw evidence: %v", err)
			}
		})
	}
	s.peer = codexPeerInput{Workspace: workspace, Home: home, Config: config, ThreadParams: map[string]any{}, TurnParams: map[string]any{}, Configuration: map[string]any{"model": "peer-default", "reasoningEffort": "medium", "sandbox": map[string]any{"type": "readOnly"}, "approvalPolicy": "never", "approvalsReviewer": "user"}}
	return s
}

func (s *codexScenario) configurePeerInputs(t *testing.T) {
	t.Helper()
	s.peer.Config = s.config
	s.peer.ThreadParams = map[string]any{"cwd": s.workspace, "config": map[string]any{"bypass_hook_trust": true, "features.shell_tool": nativeCommands(s.request), "features.unified_exec": nativeCommands(s.request), "tools.view_image": false, "web_search": "disabled"}}
	executable := s.runtime
	if executable == "" {
		var err error
		executable, err = os.Executable()
		if err != nil {
			t.Fatal(err)
		}
	}
	command := commandline.QuoteArg(executable) + " harness codex-tool-permission " + commandline.QuoteArg(s.directory)
	s.peer.ToolArgument = `hooks.PreToolUse=[{matcher=".*",hooks=[{type="command",command=` + strconv.Quote(command) + `}]}]`
	if s.request["read_only"] == true {
		s.peer.ThreadParams["sandbox"] = "read-only"
	}
	if model, _ := s.request["model"].(string); model != "" {
		s.peer.ThreadParams["model"] = model
	}
	if id, _ := s.request["identity"].(string); id != "" {
		s.peer.ThreadParams["threadId"] = id
		s.peer.ThreadParams["excludeTurns"] = true
	} else {
		s.peer.ThreadParams["ephemeral"] = false
		var material *worker.Material
		if path := textOf(getOf(getOf(getOf(codexPlain(t, s.request), "engine"), "workerMaterial"), "path")); path != "" && path != "null" {
			if body, err := os.ReadFile(path); err == nil {
				var original worker.Material
				if json.Unmarshal(body, &original) == nil {
					material = &original
				}
			}
		}
		declarations, err := (&nativeWorkspaceTools{readOnly: s.request["read_only"] == true, material: material}).projectedSchemas(nil)
		if err != nil {
			t.Fatal(err)
		}
		s.peer.ThreadParams["dynamicTools"] = declarations
	}
	params, err := codexTurnParameters(s.request, "")
	if err != nil {
		t.Fatal(err)
	}
	delete(params, "threadId")
	s.peer.TurnParams = params
}

func (s *codexScenario) save(t *testing.T) {
	t.Helper()
	s.configurePeerInputs(t)
	if s.issued.Directory != s.directory {
		if err := writeAtomicJSON(filepath.Join(s.directory, "native-request.json"), s.request); err != nil {
			t.Fatal(err)
		}
	}
	if err := writeAtomicJSON(filepath.Join(s.config, "peer.json"), s.peer); err != nil {
		t.Fatal(err)
	}
}

func (s *codexScenario) execute(t *testing.T) (map[string]any, error) {
	t.Helper()
	s.runtime = ""
	s.save(t)
	if s.peer.Mode == "probe" {
		return codexExecute(s.request, s.directory, true, ExecutionServices{})
	}
	return codexNative.run(s.request, s.directory, ExecutionServices{})
}

func TestCodexNativeLargeFramePreservesExactParameters(t *testing.T) {
	t.Parallel()
	s := newCodexScenario(t)
	s.request["prompt"] = "Read the complete native execution evidence:\n" + strings.Repeat("command output: \"value\" ✓\n", 4096)
	s.request["read_only"] = true
	domain := map[string]any{"findings": []any{}}
	s.peer.Answer = codexPlain(t, domain).(map[string]any)
	source, err := s.execute(t)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := codexVerifySource(s.directory, source, ExecutionServices{}); err != nil {
		t.Fatal(err)
	}
	rpc, err := os.ReadFile(filepath.Join(s.config, "rpc.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var turnFrame []byte
	for _, line := range bytes.Split(bytes.TrimSpace(rpc), []byte{'\n'}) {
		frame, err := decodeNativeJSON(line)
		if err != nil {
			t.Fatal(err)
		}
		if getOf(frame, "method") != "turn/start" {
			continue
		}
		if turnFrame != nil {
			t.Fatal("native work was duplicated")
		}
		turnFrame = line
		params, err := codexTurnParameters(s.request, textOf(source["identity"]))
		if err != nil {
			t.Fatal(err)
		}
		expected, err := json.Marshal(map[string]any{"id": getOf(frame, "id"), "method": "turn/start", "params": params})
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(line, expected) {
			t.Fatal("large native frame lost its exact prompt or original thread binding")
		}
	}
	if len(turnFrame) <= bufio.MaxScanTokenSize {
		t.Fatalf("fixture frame is not large: %d", len(turnFrame))
	}
	answer, err := readJSONFile(filepath.Join(s.directory, "answer.json"))
	if err != nil || !proofcodec.ValuesEqual(answer, domain) {
		t.Fatalf("large input changed semantic answer: %v %v", answer, err)
	}
	observed, err := codexNative.reconcile(s.directory, map[string]any{"exit_code": 0}, ExecutionServices{})
	if err != nil || !proofcodec.ValuesEqual(source, observed) {
		t.Fatalf("large input recovery lost original source: %v %v", observed, err)
	}
	repeated, err := os.ReadFile(filepath.Join(s.config, "rpc.jsonl"))
	if err != nil || !bytes.Equal(rpc, repeated) {
		t.Fatal("large frame recovery issued new native work")
	}
	t.Logf("complete native turn/start frame=%d bytes", len(turnFrame))
}

func TestCodexFormalFindingLocationsUseVerifiedSourceAcrossRecovery(t *testing.T) {
	t.Parallel()
	s := newCodexScenario(t)
	input := engineWorkflow.WorkerInput{InputCodec: engineWorkflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: "engine.gate.v3", Provider: "codex", Pending: engineWorkflow.PendingAction{ActionID: "issued", AttemptID: "attempt"}, Validation: &engineWorkflow.ValidationInput{}}
	s.request["read_only"] = true
	if err := os.WriteFile(filepath.Join(s.workspace, "app.go"), []byte("package app\n"), 0644); err != nil {
		t.Fatal(err)
	}
	s.peer.Reverse = []any{
		map[string]any{"method": "item/tool/call", "params": map[string]any{"callId": "list", "tool": "workspace", "arguments": map[string]any{"action": "list"}}},
		map[string]any{"method": "item/tool/call", "params": map[string]any{"callId": "read", "tool": "workspace", "arguments": map[string]any{"action": "read", "listing": 1, "entry": 1}}},
	}
	s.peer.Replies = []any{
		map[string]any{"success": true, "contentItems": []any{map[string]any{"type": "inputText", "text": `{"entries":[{"directory":false,"entry":1,"name":"app.go"}],"from":1,"listing":1,"to":1,"total":1}`}}},
		map[string]any{"success": true, "contentItems": []any{map[string]any{"type": "inputText", "text": `{"from":1,"lines":["package app\n"],"read":2,"to":1,"total":1}`}}},
	}
	domain := map[string]any{"findings": []any{map[string]any{"title": "声明名称不符", "severity": "P3", "message": "Original declaration is app",
		"actualError": "The declaration has another name.", "deferralImpact": "Readers see the wrong name.", "suggestedChange": "Rename the declaration.", "locations": []any{map[string]any{"read": 2, "line": 1}}}}}
	s.peer.Answer = codexPlain(t, domain).(map[string]any)
	source, err := s.execute(t)
	if err != nil {
		t.Fatal(err)
	}
	decode := func(source map[string]any) engineWorkflow.Event {
		t.Helper()
		evidence, err := NativeWorkerResultEvidence("codex", s.directory, source, ExecutionServices{})
		if err != nil {
			t.Fatal(err)
		}
		event, err := worker.DecodeResultWithFacts(input, "result", evidence.Answer, evidence.Digest, nil, evidence.LocationFacts)
		if err != nil {
			t.Fatal(err)
		}
		return event
	}
	original := decode(source)
	if !reflect.DeepEqual(original.Result.Validation.Findings[0].Locations, []string{"app.go:1"}) {
		t.Fatal("formal worker did not assemble native source location", original)
	}
	turns := nativePeerTurns(t, s)
	if err := os.WriteFile(filepath.Join(s.workspace, "earlier.go"), []byte("package other\n"), 0644); err != nil {
		t.Fatal(err)
	}
	recovered, err := NativeJobSource("codex", s.directory, ExecutionServices{})
	if err != nil {
		t.Fatal(err)
	}
	if replay := decode(recovered); !reflect.DeepEqual(original, replay) || nativePeerTurns(t, s) != turns {
		t.Fatal("formal recovery changed original paths or invoked another turn", replay)
	}
	if _, err := NativeWorkerResultEvidence("codex", t.TempDir(), source, ExecutionServices{}); err == nil {
		t.Fatal("location evidence accepted another source directory")
	}
	if err := os.WriteFile(filepath.Join(s.directory, nativeToolContextFile), []byte(`{"facts":[]}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := NativeWorkerResultEvidence("codex", s.directory, source, ExecutionServices{}); err == nil {
		t.Fatal("formal worker accepted tool facts outside its original source")
	}
}

func TestCodexManagedToolsRetainIssuedFactsAfterProcessLoss(t *testing.T) {
	t.Parallel()
	f, ref, s, binary := engineNativeFixture(t, true)
	s.runtime = resolveNativePath(binary)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	call := func(id string, arguments map[string]any) any {
		return map[string]any{"method": "item/tool/call", "params": map[string]any{"callId": id, "namespace": nil, "tool": nativeWorkspaceTool, "arguments": arguments}}
	}
	reply := func(content string, success bool) any {
		return map[string]any{"contentItems": []any{map[string]any{"type": "inputText", "text": content}}, "success": success}
	}
	waitFor := func(description string, ready func() bool) {
		t.Helper()
		for !ready() {
			select {
			case <-ctx.Done():
				t.Fatalf("waiting for %s: %v", description, ctx.Err())
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	observe := func(operation engineWorkflow.ExecutionOperation) engineWorkflow.ExecutionObservation {
		t.Helper()
		fact, err := PerformExecution(ctx, operation, ExecutionServices{})
		if err != nil || fact.Ref != operation.Ref || fact.RequestDigest != operation.RequestDigest {
			t.Fatalf("observation differs from issued execution: %+v %v", fact, err)
		}
		return fact
	}
	admit := func(fact engineWorkflow.ExecutionObservation) {
		t.Helper()
		event, err := engineWorkflow.NewExecutionObservationEvent(fact)
		if err != nil {
			t.Fatal(err)
		}
		result, err := f.AdmitAndAdvance(ctx, app.Session{}, event)
		lossDiagnostic := fact.Cause == engineWorkflow.ExecutionInterrupted && len(result.Blocked) == 1 && result.Blocked[fact.Ref.ExecutionID] == fact.Reason
		if err != nil || !result.Admitted || len(result.Blocked) != 0 && !lossDiagnostic {
			t.Fatalf("admit original execution observation: %v %v", result.Blocked, err)
		}
	}
	verifySource := func(operation engineWorkflow.ExecutionOperation) string {
		t.Helper()
		value, err := readJSONFile(filepath.Join(operation.Directory, "native-source.json"))
		if err != nil {
			t.Fatal(err)
		}
		threadRequest := getOf(value, "thread_request")
		registered := listOf(getOf(threadRequest, "dynamicTools"))
		if getOf(getOf(threadRequest, "config"), "bypass_hook_trust") != true || getOf(threadRequest, "sandbox") != "read-only" ||
			len(registered) != 2 || getOf(registered[0], "name") != nativeWorkspaceTool || getOf(registered[1], "name") != nativeSemanticTool ||
			len(objectOrEmpty(getOf(registered[1], "inputSchema"))) <= 1 {
			t.Fatalf("issued read-only execution lost its native tool registration: %v", value)
		}
		thread, _ := getOf(value, "threadId").(string)
		turn, _ := getOf(value, "turnId").(string)
		if thread == "" || turn == "" {
			t.Fatalf("native registration does not identify an acknowledged turn: %v", value)
		}
		return thread
	}

	original := s.issued
	if !original.ReadOnly {
		t.Fatal("fixture did not sign a read-only execution")
	}
	entries, err := os.ReadDir(s.workspace)
	if err != nil {
		t.Fatal(err)
	}
	choices := []any{}
	appEntry := 0
	for _, entry := range entries {
		if settings.RuntimePath(entry.Name()) {
			continue
		}
		number := len(choices) + 1
		choices = append(choices, map[string]any{"entry": number, "name": entry.Name(), "directory": entry.IsDir()})
		if entry.Name() == "app.go" {
			appEntry = number
		}
	}
	if appEntry == 0 {
		t.Fatal("fixture does not contain app.go")
	}
	listing, err := json.Marshal(map[string]any{"listing": 1, "entries": choices, "from": 1, "to": len(choices), "total": len(choices)})
	if err != nil {
		t.Fatal(err)
	}
	s.peer.Mode = "workflow-disconnected"
	s.peer.Reverse = []any{call("original-list", map[string]any{"action": "list"})}
	s.peer.Replies = []any{reply(string(listing), true)}
	s.save(t)
	if running := observe(original); running.Kind != engineWorkflow.ExecutionRunning {
		t.Fatalf("original process did not start: %+v", running)
	} else {
		admit(running)
	}
	releasePath := filepath.Join(s.config, "release-turn")
	release := func() {
		if err := os.WriteFile(releasePath, nil, 0600); err != nil {
			t.Error(err)
		}
	}
	defer release()
	waitFor("managed list in the original turn", func() bool {
		_, err := os.Stat(filepath.Join(s.config, "held-turn"))
		if exit, readErr := os.ReadFile(filepath.Join(original.Directory, "exit.json")); readErr == nil {
			t.Fatalf("original native supervisor ended before the managed tool call: %s", exit)
		}
		return err == nil
	})
	originalThread := verifySource(original)
	callsPath := filepath.Join(original.Directory, worker.ToolCallsFile)
	contextPath := filepath.Join(original.Directory, nativeToolContextFile)
	factsPath := filepath.Join(filepath.Dir(original.Directory), "tool-facts.jsonl")
	originalCalls := readBytes(t, callsPath)
	originalContext := readBytes(t, contextPath)
	originalFacts := readBytes(t, factsPath)
	var listingFact nativeToolFact
	if err := json.Unmarshal(originalFacts, &listingFact); err != nil || listingFact.Kind != "listing" ||
		listingFact.Job != original.Directory || listingFact.RequestDigest != strings.TrimPrefix(original.RequestDigest, "sha256:") ||
		appEntry > len(listingFact.Paths) || listingFact.Paths[appEntry-1] != "app.go" {
		t.Fatalf("original list lacks its issued evidence: %+v %v", listingFact, err)
	}

	// Lose the original supervisor before allowing the peer to disconnect.
	// The old process group must be gone before the app can sign a replacement.
	process, err := readJSONFile(filepath.Join(original.Directory, "process.json"))
	if err != nil {
		t.Fatal(err)
	}
	pid := intOf(getOf(process, "pid"))
	if pid <= 0 || pid == os.Getpid() {
		t.Fatalf("invalid supervisor identity: %v", process)
	}
	supervisor, err := os.FindProcess(pid)
	if err != nil {
		t.Fatal(err)
	}
	if err := supervisor.Kill(); err != nil {
		t.Fatal(err)
	}
	release()
	waitFor("confirmed original process loss", func() bool { return NativeJobStopped(original.Directory) })
	original.Kind = engineWorkflow.ExecutionObserve
	ended := observe(original)
	if ended.Kind != engineWorkflow.ExecutionEnded || ended.Cause != engineWorkflow.ExecutionInterrupted || ended.SourceResult != "" {
		t.Fatalf("lost process was not an interrupted execution: %+v", ended)
	}
	admit(ended)
	replacement := nativeFixtureOperation(t, f, ref)
	if replacement.Kind != engineWorkflow.ExecutionStart || replacement.Ref.ExecutionID == original.Ref.ExecutionID ||
		replacement.Ref.Task != original.Ref.Task || replacement.Ref.AttemptID != original.Ref.AttemptID ||
		replacement.Ref.Generation != original.Ref.Generation || replacement.Material != original.Material ||
		!vcs.SamePath(replacement.Workspace, original.Workspace) || !replacement.ReadOnly || replacement.Directory == original.Directory ||
		replacement.RequestDigest == original.RequestDigest {
		t.Fatalf("same duty did not acquire a newly signed read-only execution: %+v", replacement)
	}

	rejectLate := func() {
		t.Helper()
		input, err := json.Marshal(map[string]any{"hook_event_name": "PreToolUse", "tool_name": "workspace", "cwd": s.workspace})
		if err != nil {
			t.Fatal(err)
		}
		cmd := s.command(binary, "harness", "codex-tool-permission", original.Directory)
		cmd.Stdin = bytes.NewReader(input)
		if output, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(output), "no current registered writing qualification") {
			t.Fatalf("closed execution admitted a late hook: %v %s", err, output)
		}
		if !bytes.Equal(originalCalls, readBytes(t, callsPath)) || !bytes.Equal(originalContext, readBytes(t, contextPath)) {
			t.Fatal("rejected callback altered original native tool evidence")
		}
	}
	rejectLate()
	if !bytes.Equal(originalFacts, readBytes(t, factsPath)) {
		t.Fatal("rejected callback altered shared evidence")
	}

	s.useIssuedExecution(t, replacement)
	appPath := filepath.Join(s.workspace, "app.go")
	body := readBytes(t, appPath)
	lines := strings.SplitAfter(string(body), "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	read, err := json.Marshal(map[string]any{"read": 2, "lines": lines, "from": 1, "to": len(lines), "total": len(lines)})
	if err != nil {
		t.Fatal(err)
	}
	s.peer.Mode = ""
	s.peer.Reverse = []any{
		call("replacement-read", map[string]any{"action": "read", "listing": 1, "entry": appEntry}),
		call("replacement-write", map[string]any{"action": "replace", "read": 2, "from": 1, "to": 1, "content": "package changed\n"}),
	}
	registration, err := readJSONFile(filepath.Join(original.Directory, "native-source.json"))
	if err != nil {
		t.Fatal(err)
	}
	available := declaredWorkspaceActions(listOf(getOf(getOf(registration, "thread_request"), "dynamicTools"))[0])
	s.peer.Replies = []any{reply(string(read), true), reply("action 从 "+strings.Join(available, "、")+" 中选一个", false)}
	s.save(t)
	running := observe(replacement)
	admit(running)
	replacement.Kind = engineWorkflow.ExecutionObserve
	var completed engineWorkflow.ExecutionObservation
	waitFor("replacement terminal observation", func() bool {
		completed = observe(replacement)
		return completed.Kind == engineWorkflow.ExecutionEnded
	})
	if completed.Cause != engineWorkflow.ExecutionCompleted || completed.SourceResult == "" {
		t.Fatalf("replacement did not retain its semantic source: %+v", completed)
	}
	source, err := NativeJobSource("codex", replacement.Directory, ExecutionServices{})
	if err == nil {
		_, err = codexVerifySource(replacement.Directory, source, ExecutionServices{})
	}
	if err != nil ||
		verifySource(replacement) == originalThread || nativePeerTurns(t, s) != 2 || !bytes.Equal(body, readBytes(t, appPath)) {
		t.Fatalf("replacement failed to read the shared evidence in a fresh native thread: %v %v", source, err)
	}
	sharedFacts := readBytes(t, factsPath)
	if !bytes.HasPrefix(sharedFacts, originalFacts) {
		t.Fatal("replacement rewrote the original published listing")
	}
	readLine, semanticLine, _ := bytes.Cut(sharedFacts[len(originalFacts):], []byte{'\n'})
	var readFact nativeToolFact
	if err := json.Unmarshal(readLine, &readFact); err != nil || readFact.Kind != "read" ||
		readFact.Job != replacement.Directory || readFact.RequestDigest != strings.TrimPrefix(replacement.RequestDigest, "sha256:") ||
		!reflect.DeepEqual(readFact.Paths, []string{"app.go"}) || !bytes.Equal(readFact.Content, body) {
		t.Fatalf("replacement read lacks its original content or issued digest: %+v %v", readFact, err)
	}
	var semanticFact nativeToolFact
	if err := json.Unmarshal(semanticLine, &semanticFact); err != nil || semanticFact.Kind != "semantics" ||
		semanticFact.Job != readFact.Job || semanticFact.RequestDigest != readFact.RequestDigest {
		t.Fatalf("replacement submitted semantics with a different authorization: %+v %v", semanticFact, err)
	}
	var toolContext nativeToolContext
	digest := sha256.Sum256(sharedFacts)
	if err := json.Unmarshal(readBytes(t, filepath.Join(replacement.Directory, nativeToolContextFile)), &toolContext); err != nil ||
		toolContext.Action != ref.ActionID || toolContext.RequestDigest != readFact.RequestDigest ||
		toolContext.FactCount != 3 || toolContext.FactDigest != hex.EncodeToString(digest[:]) {
		t.Fatalf("replacement tool context differs from the shared facts: %+v %v", toolContext, err)
	}
	rejectLate()
}

func TestCodexNativeEvidenceRecoveryAndIndependentExecution(t *testing.T) {
	t.Parallel()
	s := newCodexScenario(t)
	source, err := s.execute(t)
	if err != nil {
		t.Fatal(err)
	}
	if source["provider"] != "codex" || getOf(source, "identity") == "" || proofcodec.ValuesEqual(source["identity"], getOf(getOf(source, "native_result"), "id")) {
		t.Fatalf("source: %v", source)
	}
	if _, err := codexVerifySource(s.directory, source, ExecutionServices{}); err != nil {
		t.Fatal(err)
	}
	if proofcodec.ValuesEqual(getOf(getOf(source, "usage_evidence"), "last"), nil) || !proofcodec.ValuesEqual(getOf(source, "selection"), map[string]any{"model": "peer-model", "reasoning_effort": "high"}) {
		t.Fatalf("usage/selection: %v", source)
	}
	logPath := filepath.Join(s.config, "rpc.jsonl")
	firstLog := readBytes(t, logPath)
	recovered, err := codexNative.reconcile(s.directory, map[string]any{"exit_code": 0}, ExecutionServices{})
	if err != nil || !proofcodec.ValuesEqual(source, recovered) {
		t.Fatalf("recovery %v: %v", err, recovered)
	}
	secondLog := readBytes(t, logPath)
	if !bytes.Equal(firstLog, secondLog) {
		t.Fatal("recovery replayed native work")
	}
	firstSource, err := readJSONFile(filepath.Join(s.directory, "native-source.json"))
	if err != nil {
		t.Fatal(err)
	}
	firstPrompt := textOf(getOf(listOf(getOf(getOf(firstSource, "turn_request"), "input"))[0], "text"))
	if firstPrompt != "original prompt" {
		t.Fatal("the original turn did not receive exactly the original prompt")
	}
	originalDirectory := s.directory
	s.directory = filepath.Join(filepath.Dir(s.directory), "independent")
	if err := os.MkdirAll(s.directory, 0o755); err != nil {
		t.Fatal(err)
	}
	s.request["prompt"] = "independent prompt"
	s.request["model"] = "another-model"
	s.request["reasoning_effort"] = "low"
	independent, err := s.execute(t)
	if err != nil {
		t.Fatal(err)
	}
	if independent["identity"] == source["identity"] || proofcodec.ValuesEqual(independent["native_turn"], source["native_turn"]) {
		t.Fatalf("independent execution reused original identity: %v", independent)
	}
	if _, err := codexVerifySource(s.directory, independent, ExecutionServices{}); err != nil {
		t.Fatal(err)
	}
	if !proofcodec.ValuesEqual(independent["selection"], map[string]any{"model": "another-model", "reasoning_effort": "low"}) {
		t.Fatalf("independent selection: %v", independent["selection"])
	}
	independentSource, err := readJSONFile(filepath.Join(s.directory, "native-source.json"))
	if err != nil {
		t.Fatal(err)
	}
	independentPrompt := textOf(getOf(listOf(getOf(getOf(independentSource, "turn_request"), "input"))[0], "text"))
	if independentPrompt != "independent prompt" {
		t.Fatal("the independent execution did not receive exactly its prompt")
	}
	answer, err := readJSONFile(filepath.Join(s.directory, "answer.json"))
	if err != nil || getOf(answer, "summary") != independentPrompt {
		t.Fatalf("independent execution saw another prompt: %v %v", answer, err)
	}
	if proofcodec.ValuesEqual(source["usage_evidence"], independent["usage_evidence"]) {
		t.Fatal("usage did not follow original input")
	}
	secondExecutionLog := readBytes(t, logPath)
	recovered, err = codexNative.reconcile(originalDirectory, map[string]any{"exit_code": 0}, ExecutionServices{})
	if err != nil || !proofcodec.ValuesEqual(source, recovered) || !bytes.Equal(secondExecutionLog, readBytes(t, logPath)) {
		t.Fatal("new execution changed or replayed the original result", err)
	}
}

func TestCodexNativePermissionAndDefaultSelection(t *testing.T) {
	t.Parallel()
	for _, policy := range []struct {
		sandbox, approval, reviewer string
	}{{"readOnly", "never", "user"}, {"workspaceWrite", "on-failure", "guardian"}} {
		t.Run(policy.sandbox, func(t *testing.T) {
			for _, role := range []string{"development", "review"} {
				t.Run(role, func(t *testing.T) {
					s := newCodexScenario(t)
					delete(s.request, "model")
					delete(s.request, "reasoning_effort")
					s.request["read_only"] = role == "review"
					s.peer.Configuration["sandbox"] = map[string]any{"type": policy.sandbox}
					s.peer.Configuration["approvalPolicy"] = policy.approval
					s.peer.Configuration["approvalsReviewer"] = policy.reviewer
					source, err := s.execute(t)
					if err != nil {
						t.Fatal(err)
					}
					configuration := getOf(getOf(source, "selection_evidence"), "configuration")
					wantSandbox := policy.sandbox
					if role == "review" {
						wantSandbox = "readOnly"
					}
					if !proofcodec.ValuesEqual(getOf(getOf(configuration, "sandbox"), "type"), wantSandbox) || !proofcodec.ValuesEqual(getOf(configuration, "approvalPolicy"), policy.approval) || !proofcodec.ValuesEqual(getOf(configuration, "approvalsReviewer"), policy.reviewer) {
						t.Fatalf("native permissions differ: %v", configuration)
					}
					if !proofcodec.ValuesEqual(source["selection"], map[string]any{"model": "peer-default", "reasoning_effort": "medium"}) {
						t.Fatalf("native defaults differ: %v", source["selection"])
					}
					log, err := os.ReadFile(filepath.Join(s.config, "rpc.jsonl"))
					if err != nil {
						t.Fatal(err)
					}
					for _, line := range bytes.Split(bytes.TrimSpace(log), []byte{'\n'}) {
						frame, err := decodeNativeJSON(line)
						if err != nil {
							t.Fatal(err)
						}
						params := getOf(frame, "params")
						if getOf(params, "approvalPolicy") != nil || getOf(params, "approvalsReviewer") != nil || getOf(params, "model") != nil || getOf(params, "effort") != nil || proofcodec.ValuesEqual(getOf(params, "sandbox"), "workspace-write") {
							t.Fatalf("unrequested override: %v", frame)
						}
					}
					observed, err := codexNative.reconcile(s.directory, map[string]any{"exit_code": 0}, ExecutionServices{})
					if err != nil || !proofcodec.ValuesEqual(source, observed) {
						t.Fatalf("permission/default recovery: %v %v", observed, err)
					}
					after, err := os.ReadFile(filepath.Join(s.config, "rpc.jsonl"))
					if err != nil || !bytes.Equal(log, after) {
						t.Fatal("recovery issued native work")
					}
				})
			}
		})
	}
}

func TestCodexNativeReadOnlyConstraintMustApply(t *testing.T) {
	t.Parallel()
	s := newCodexScenario(t)
	s.request["read_only"] = true
	s.peer.Configuration["sandbox"] = map[string]any{"type": "workspaceWrite"}
	s.peer.Mode = "writable_review"
	if source, err := s.execute(t); err == nil || source != nil || !strings.Contains(err.Error(), "CODEX_CONFIG") {
		t.Fatalf("writable review accepted: %v %v", source, err)
	}
}

func TestCodexNativeTerminalBoundaries(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"drop", "wrong_thread", "wrong_turn", "failed", "interrupted", "commentary", "bad_json", "selection", "nonzero", "unknown"} {
		t.Run(mode, func(t *testing.T) {
			s := newCodexScenario(t)
			s.peer.Mode = mode
			source, err := s.execute(t)
			if mode == "unknown" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || source != nil {
				t.Fatalf("%s accepted: %v", mode, source)
			}
			if mode == "bad_json" {
				if !strings.Contains(err.Error(), "NATIVE_RESULT:") {
					t.Fatal(err)
				}
				writeAtomicJSON(filepath.Join(s.directory, "native-error.json"), map[string]any{"error": nativeErrorText(err)})
				if _, err = codexNative.reconcile(s.directory, map[string]any{"exit_code": 1, "error": ""}, ExecutionServices{}); err == nil {
					t.Fatal("invalid business output became valid")
				}
			}
			if _, err = os.Stat(filepath.Join(s.directory, "source.json")); !os.IsNotExist(err) {
				t.Fatal("failure published source")
			}
		})
	}
}

func TestCodexNativeProbeAndNativeErrors(t *testing.T) {
	t.Parallel()
	t.Run("probe", func(t *testing.T) {
		s := newCodexScenario(t)
		s.peer.Mode = "probe"
		source, err := s.execute(t)
		if err != nil || getOf(source["initialize"], "userAgent") != "codex-cli/0.154.0" || len(objectOrEmpty(source["selection"])) != 0 || !proofcodec.ValuesEqual(source["model_calls"], 0) || nativePeerTurns(t, s) != 0 {
			t.Fatalf("probe %v %v", source, err)
		}
	})
	for _, test := range []struct{ mode, message string }{
		{"workspace-refused", "native workspace refused"},
		{"auth", "authentication required"},
	} {
		t.Run(test.mode, func(t *testing.T) {
			s := newCodexScenario(t)
			s.peer.Mode = test.mode
			source, err := s.execute(t)
			if source != nil || err == nil || !strings.Contains(err.Error(), "thread/start") || !strings.Contains(err.Error(), "-32000") || !strings.Contains(err.Error(), test.message) {
				t.Fatalf("native refusal changed: %v %v", source, err)
			}
			want := map[string]any{"code": -32000, "message": test.message, "data": map[string]any{"cwd": s.workspace}}
			found := false
			if err := forEachNativeEvent(s.directory, func(event any) error {
				if proofcodec.ValuesEqual(getOf(event, "error"), want) {
					found = true
				}
				return nil
			}); err != nil || !found {
				t.Fatalf("original RPC error missing from native evidence: %v", err)
			}
			if nativePeerTurns(t, s) != 0 {
				t.Fatal("native refusal started a model turn")
			}
			for _, name := range []string{"native-source.json", "source.json"} {
				if _, err := os.Stat(filepath.Join(s.directory, name)); !os.IsNotExist(err) {
					t.Fatalf("native refusal published %s: %v", name, err)
				}
			}
		})
	}
}

func TestCodexNativeParallelIsolation(t *testing.T) {
	t.Parallel()
	scenarios := []*codexScenario{newCodexScenario(t), newCodexScenario(t)}
	scenarios[1].request["prompt"] = "independent input"
	scenarios[1].request["read_only"] = true
	scenarios[1].peer.Configuration["sandbox"] = map[string]any{"type": "workspaceWrite"}
	scenarios[1].peer.Configuration["approvalPolicy"] = "on-failure"
	scenarios[1].peer.Configuration["approvalsReviewer"] = "guardian"
	for _, s := range scenarios {
		s.save(t)
	}
	sources := make([]map[string]any, 2)
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i, s := range scenarios {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sources[i], errs[i] = codexNative.run(s.request, s.directory, ExecutionServices{})
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("%d: %v", i, err)
		}
	}
	if proofcodec.ValuesEqual(sources[0]["identity"], sources[1]["identity"]) || proofcodec.ValuesEqual(sources[0]["native_turn"], sources[1]["native_turn"]) {
		t.Fatal("parallel invocations shared native identity")
	}
	for i, s := range scenarios {
		source, err := codexObserve(s.directory, ExecutionServices{})
		if err != nil || !proofcodec.ValuesEqual(source, sources[i]) {
			t.Fatalf("parallel recovery %d: %v", i, err)
		}
		configuration := getOf(getOf(source, "selection_evidence"), "configuration")
		if !proofcodec.ValuesEqual(getOf(configuration, "approvalPolicy"), s.peer.Configuration["approvalPolicy"]) || !proofcodec.ValuesEqual(getOf(configuration, "approvalsReviewer"), s.peer.Configuration["approvalsReviewer"]) || !proofcodec.ValuesEqual(getOf(getOf(configuration, "sandbox"), "type"), "readOnly") {
			t.Fatalf("parallel permissions %d: %v", i, configuration)
		}
	}
}

func waitCodexPending(t *testing.T, directory, id string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		records, err := readNativePendings(directory)
		if err == nil {
			for _, record := range records {
				if proofcodec.ValuesEqual(getOf(record, "request_id"), id) && proofcodec.ValuesEqual(getOf(record, "status"), "pending") {
					return objectOrEmpty(record)
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("pending %s did not land", id)
	return nil
}

func TestCodexNativeInteractionReplies(t *testing.T) {
	t.Parallel()
	s := newCodexScenario(t)
	s.peer.Reverse = []any{
		map[string]any{"method": "item/commandExecution/requestApproval", "params": map[string]any{"itemId": "command", "startedAtMs": 1, "command": "echo value", "cwd": s.workspace, "reason": "native reason", "proposedExecpolicyAmendment": []any{"echo"}}},
		map[string]any{"method": "item/fileChange/requestApproval", "params": map[string]any{"itemId": "file", "startedAtMs": 2, "reason": "edit"}},
		map[string]any{"method": "item/tool/requestUserInput", "params": map[string]any{"itemId": "input", "isBlocking": true, "questions": []any{map[string]any{"id": "first", "header": "Choice", "question": "Which?", "options": []any{map[string]any{"label": "First", "description": "native option"}}}, map[string]any{"id": "second", "header": "Text", "question": "Explain", "options": nil}}}},
		map[string]any{"method": "item/permissions/requestApproval", "params": map[string]any{"itemId": "permissions", "startedAtMs": 3, "cwd": s.workspace, "permissions": map[string]any{"network": map[string]any{"enabled": true}}}},
		map[string]any{"method": "mcpServer/elicitation/request", "params": map[string]any{"serverName": "peer", "mode": "form", "message": "native form", "requestedSchema": map[string]any{"type": "object", "properties": map[string]any{"value": map[string]any{"type": "string"}}}}},
	}
	answers := map[string]any{"first": map[string]any{"answers": []any{"First"}}, "second": map[string]any{"answers": []any{"original text"}}}
	amendment := map[string]any{"acceptWithExecpolicyAmendment": map[string]any{"execpolicy_amendment": []any{"echo"}}}
	s.peer.Replies = []any{map[string]any{"decision": amendment}, map[string]any{"decision": "decline"}, map[string]any{"answers": answers}, map[string]any{"permissions": map[string]any{"network": map[string]any{"enabled": true}}, "scope": "turn"}, map[string]any{"action": "accept", "content": map[string]any{"value": "form answer"}}}
	s.save(t)
	finished := make(chan error, 1)
	go func() {
		_, err := codexNative.run(s.request, s.directory, ExecutionServices{})
		finished <- err
	}()
	replies := []nativeSelection{{Choice: 5}, {Choice: 3}, {Responses: []nativeQuestionResponse{{Choices: []int{1}}, {Text: "original text"}}}, {Choice: 1}, {Choice: 1, Values: []any{"form answer"}}}
	for i, args := range replies {
		id := fmt.Sprintf("question-%d", i)
		pending := waitCodexPending(t, s.directory, id)

		if proofcodec.ValuesEqual(getOf(pending, "method"), "item/tool/requestUserInput") && !proofcodec.ValuesEqual(pending["questions"], getOf(s.peer.Reverse[i], "params").(map[string]any)["questions"]) {
			t.Fatal("original questions were changed")
		}
		var errout bytes.Buffer
		if code := submitHeldQuestion(t, s.directory, args, &errout); code != 0 {
			t.Fatalf("respond %d: %s", code, errout.String())
		}
	}
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	records, err := readNativePendings(s.directory)
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range records {
		if getOf(record, "status") != "observed" {
			t.Fatalf("not observed: %v", record)
		}
	}
}

func TestCodexNativeSupervisorAndInterrupt(t *testing.T) {
	t.Parallel()
	bin := supervisorBinary(t)
	for _, mode := range []string{"complete", "interrupt", "supervisor_cancel"} {
		t.Run(mode, func(t *testing.T) {
			s := newCodexScenario(t)
			s.runtime = bin
			if mode != "complete" {
				s.peer.Mode = "wait"
			}
			s.save(t)
			args := []string{"harness", "native", s.directory}
			if mode != "interrupt" {
				writeRequest(t, s.directory, map[string]any{"kind": "native", "argv": []string{bin, "harness", "native", s.directory}, "cwd": s.workspace, "stdin": ""})
				args = []string{"harness", "supervise", s.directory}
			}
			command := exec.Command(bin, args...)
			command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			var out, errout bytes.Buffer
			command.Stdout = &out
			command.Stderr = &errout
			if err := command.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if command.ProcessState == nil {
					syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
					command.Wait()
				}
			})
			if mode != "complete" {
				deadline := time.Now().Add(10 * time.Second)
				ready := false
				for time.Now().Before(deadline) {
					source, err := readJSONFile(filepath.Join(s.directory, "native-source.json"))
					if err == nil && getOf(source, "turnId") != nil {
						if _, err = os.Stat(textOf(getOf(getOf(source, "thread"), "path"))); err == nil {
							ready = true
							break
						}
					}
					time.Sleep(10 * time.Millisecond)
				}
				if !ready {
					t.Fatal("original native turn/history was not persisted")
				}
				if mode == "interrupt" {
					if err := command.Process.Signal(syscall.SIGTERM); err != nil {
						t.Fatal(err)
					}
				} else {
					if err := syscall.Kill(-command.Process.Pid, syscall.SIGTERM); err != nil {
						t.Fatal(err)
					}
				}
			}
			waitErr := command.Wait()
			var receipt map[string]any
			if mode == "interrupt" {
				if waitErr == nil {
					t.Fatal("interrupted turn succeeded")
				}
				detail, err := readJSONFile(filepath.Join(s.directory, "native-error.json"))
				if err != nil || !strings.Contains(textOf(getOf(detail, "error")), "interrupted") {
					t.Fatalf("interrupt: %v %v %s", detail, err, errout.String())
				}
				receipt = map[string]any{"exit_code": command.ProcessState.ExitCode(), "error": getOf(detail, "error")}
				log, _ := os.ReadFile(filepath.Join(s.config, "rpc.jsonl"))
				if !bytes.Contains(log, []byte(`"method":"turn/interrupt"`)) {
					t.Fatal("original native turn was not interrupted")
				}
			} else {
				if waitErr != nil {
					t.Fatalf("supervisor %v: %s", waitErr, errout.String())
				}
				receipt = readReceipt(t, s.directory)
				if mode == "complete" {
					if !proofcodec.ValuesEqual(receipt["exit_code"], 0) {
						t.Fatalf("receipt: %v", receipt)
					}
					source, err := settleNativeReceipt(s.directory, receipt)
					if err != nil || getOf(source, "status") != "PASS" {
						t.Fatalf("receipt source %v %v", source, err)
					}
				} else {
					if !proofcodec.ValuesEqual(receipt["exit_code"], 130) || receipt["error"] != "owned job was cancelled" {
						t.Fatalf("cancel receipt: %v", receipt)
					}
					if _, err := settleNativeReceipt(s.directory, receipt); err == nil {
						t.Fatal("cancelled receipt accepted")
					}
				}
			}
			if mode != "complete" {
				source, err := readJSONFile(filepath.Join(s.directory, "native-source.json"))
				if err != nil {
					t.Fatal(err)
				}
				prompt := textOf(getOf(listOf(getOf(getOf(source, "turn_request"), "input"))[0], "text"))
				history, err := readJSONFile(textOf(getOf(getOf(source, "thread"), "path")))
				if err != nil || !proofcodec.ValuesEqual(history, []string{prompt}) {
					t.Fatalf("interruption lost the original native input: %v, %v", history, err)
				}
				logPath := filepath.Join(s.config, "rpc.jsonl")
				before := readBytes(t, logPath)
				if _, err := codexNative.reconcile(s.directory, receipt, ExecutionServices{}); err == nil {
					t.Fatal("interruption became a successful result on reread")
				}
				if nativePeerTurns(t, s) != 1 || !bytes.Equal(before, readBytes(t, logPath)) {
					t.Fatal("interrupted evidence caused another native call")
				}
			}
		})
	}
}

func TestCodexNativeCaptureAndEvidence(t *testing.T) {
	s := newCodexScenario(t)
	t.Setenv("CODEX_PERMISSION_PROFILE", "")
	t.Setenv("PATH", filepath.Dir(textOf(getOf(getOf(getOf(s.request, "binding"), "launch"), "executable"))))
	t.Setenv("HOME", s.home)
	t.Setenv("CODEX_HOME", s.config)
	binding, err := codexPaths.capture()
	if err != nil {
		t.Fatal(err)
	}
	if !proofcodec.ValuesEqual(binding, s.request["binding"]) {
		t.Fatalf("candidate capture differs: %v", binding)
	}
	source, err := s.execute(t)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = codexVerifySource(s.directory, source, ExecutionServices{}); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(s.directory, worker.ToolCallsFile), []byte("changed"), 0o644)
	if _, err = codexVerifySource(s.directory, source, ExecutionServices{}); err == nil || !strings.Contains(err.Error(), "EVIDENCE_CHANGED") {
		t.Fatalf("proof did not bind original bytes: %v", err)
	}
}

// Native launch checks reject each changed input before successful RPC replies.
// A valid explicit script and rebuilt wrapper proof isolate process validation.
func TestCodexNativePeerRejectsWrongLaunchInputs(t *testing.T) {
	t.Parallel()
	binary := supervisorBinary(t)
	for _, dimension := range []string{"valid", "argv", "config", "home", "cwd"} {
		t.Run(dimension, func(t *testing.T) {
			s := newCodexScenario(t)
			s.runtime = binary
			s.save(t)
			binding := objectOrEmpty(s.request["binding"])
			launch := objectOrEmpty(binding["launch"])
			wrapper := textOf(launch["executable"])
			quote := func(value string) string {
				return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
			}
			prefix := "export CODEX_PEER_SCRIPT=" + quote(filepath.Join(s.config, "peer.json")) + "\n"
			refusal := ""
			switch dimension {
			case "config":
				prefix += "export CODEX_HOME=" + quote(resolveNativePath(t.TempDir())) + "\n"
				refusal = "native CODEX_HOME differs"
			case "home":
				prefix += "export HOME=" + quote(resolveNativePath(t.TempDir())) + "\n"
				refusal = "native environment/workspace differs"
			case "cwd":
				prefix += "cd " + quote(resolveNativePath(t.TempDir())) + "\n"
				refusal = "native environment/workspace differs"
			case "argv":
				refusal = "native argv differs"
			}
			body := strings.Replace(readTestFile(t, wrapper), "#!/bin/sh\n", "#!/bin/sh\n"+prefix, 1)
			if dimension == "argv" {
				body = strings.Replace(body, "-- \"$@\"", "-- --unexpected \"$@\"", 1)
			}
			if err := os.WriteFile(wrapper, []byte(body), 0755); err != nil {
				t.Fatal(err)
			}
			bound, err := buildCaptureBinding("codex", launch)
			if err != nil {
				t.Fatal(err)
			}
			bound["environment"] = binding["environment"]
			if err := registeredNativeImplementation(t, "codex").validateBinding(bound); err != nil {
				t.Fatalf("launch control has invalid binding: %v", err)
			}
			s.request["binding"] = bound
			if err := writeAtomicJSON(filepath.Join(s.directory, "native-request.json"), s.request); err != nil {
				t.Fatal(err)
			}
			command := exec.Command(binary, "harness", "native", s.directory)
			command.Dir = s.workspace
			output, err := command.CombinedOutput()
			t.Logf("public native input=%s exit=%v output=%s", dimension, err, output)
			if dimension == "valid" {
				if err != nil {
					t.Fatal(err)
				}
				source, err := readJSONFile(filepath.Join(s.directory, "source.json"))
				if err != nil || getOf(source, "provider") != "codex" {
					t.Fatalf("valid native source: %v %v", source, err)
				}
				if _, err := codexVerifySource(s.directory, source, ExecutionServices{}); err != nil {
					t.Fatal(err)
				}
			} else {
				if err == nil {
					t.Fatal("wrong launch obtained successful source")
				}
				stderr := readTestFile(t, filepath.Join(s.directory, "host.stderr"))
				t.Logf("peer rejection input=%s: %s", dimension, stderr)
				if !strings.Contains(stderr, refusal) {
					t.Fatalf("expected peer %q, got %s", refusal, stderr)
				}
				for _, name := range []string{"source.json", "identity.json"} {
					if _, err := os.Stat(filepath.Join(s.directory, name)); !os.IsNotExist(err) {
						t.Fatalf("wrong launch wrote %s", name)
					}
				}
				if _, err := os.Stat(filepath.Join(s.config, "rpc.jsonl")); !os.IsNotExist(err) {
					t.Fatal("wrong launch processed RPC")
				}
			}
		})
	}
}

func TestCodexSupplementaryMessageSteersOriginalTurnAndRetainsUnacknowledgedOutcome(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"steer", "steer-unacknowledged"} {
		t.Run(mode, func(t *testing.T) {
			scenario := newCodexScenario(t)
			scenario.peer.Mode = mode
			scenario.peer.MessageText = "Correct current detail"
			scenario.request["read_only"] = true
			materialPath := filepath.Join(scenario.directory, "material.json")
			input := engineWorkflow.WorkerInput{InputCodec: engineWorkflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: "engine.gate.v3", Provider: "codex", Pending: engineWorkflow.PendingAction{ActionID: "issued-action", AttemptID: "issued-attempt"}, Validation: &engineWorkflow.ValidationInput{}}
			scenario.peer.Answer = map[string]any{"findings": []any{}}
			material := worker.Material{ReadOnly: scenario.request["read_only"] == true, Input: input}
			if err := writeAtomicJSON(materialPath, material); err != nil {
				t.Fatal(err)
			}
			execution := fixtureOperation(scenario.directory).Ref
			scenario.request["engine"] = map[string]any{"execution": execution, "workerMaterial": map[string]any{"path": materialPath, "actionId": "issued-action", "attemptId": "issued-attempt"}}
			scenario.save(t)
			claims := 0
			var claimedThread string
			var receipts []engineWorkflow.TaskMessageDelivery
			services := ExecutionServices{AdmitWorkspace: func(directory string, request map[string]any) (worker.WorkspaceAccess, error) {
				if directory != scenario.directory || !proofcodec.ValuesEqual(request, codexPlain(t, scenario.request)) {
					t.Errorf("admission differs from original request: %s %v", directory, request)
				}
				return worker.WorkspaceAccess{Release: func() {}, CheckSubmission: checkFixtureSubmission}, nil
			}, ClaimMessage: func(directory, identity string, begin bool) (*engineWorkflow.TaskMessage, error) {
				if directory != scenario.directory || identity == "" || begin {
					t.Errorf("wrong original message owner: %s %s %t", directory, identity, begin)
				}
				if claims > 0 {
					return nil, nil
				}
				claims++
				claimedThread = identity
				return &engineWorkflow.TaskMessage{ID: "message-source", ActionID: "issued-action", AttemptID: "issued-attempt", Execution: execution, Text: scenario.peer.MessageText, Status: "SENDING"}, nil
			}, ReceiptMessage: func(directory, id string, message engineWorkflow.TaskMessageDelivery) error {
				if directory != scenario.directory || id != "message-source" || message.Execution != execution {
					t.Fatalf("delivery differs from original recipient: %s %s %+v", directory, id, message)
				}
				receipts = append(receipts, message)
				return nil
			}}
			source, err := codexNative.run(scenario.request, scenario.directory, services)
			if err != nil {
				t.Fatal(err)
			}
			if len(receipts) != 1 || getOf(source, "identity") != claimedThread {
				t.Fatalf("delivery facts=%+v source=%v", receipts, source)
			}
			expected := "ACCEPTED"
			if mode == "steer-unacknowledged" {
				expected = "FAILED"
			}
			if receipts[0].Status != expected || expected == "FAILED" && !strings.Contains(receipts[0].Reason, "outcome unknown") {
				t.Fatalf("delivery outcome=%+v", receipts[0])
			}
			raw, err := os.ReadFile(filepath.Join(scenario.config, "rpc.jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			if strings.Count(string(raw), `"method":"turn/start"`) != 1 || strings.Count(string(raw), `"method":"turn/steer"`) != 1 {
				t.Fatalf("steer created another turn: %s", raw)
			}
		})
	}
}

func codexPlain(t *testing.T, value any) any {
	t.Helper()
	body, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := decodeNativeJSON(body)
	if err != nil {
		t.Fatal(err)
	}
	return plain
}
