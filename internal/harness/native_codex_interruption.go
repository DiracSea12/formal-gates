package harness

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"

	"formal-gates/internal/atomicfile"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
)

// codexResultInterruption observes a completed invocation whose native result
// was already published. Its terminal identity is still bound to the raw turn.
func codexResultInterruption(directory string, result map[string]any) (string, string) {
	answer, err := readJSONFile(filepath.Join(directory, "answer.json"))
	if err != nil || !codexMaterialInterruption(answer) {
		return "", ""
	}
	source, err := readJSONFile(filepath.Join(directory, "native-source.json"))
	if err != nil || jsondoc.Get(source, "threadId") != result["identity"] {
		return "", ""
	}
	thread := jsondoc.Text(result["identity"])
	turn := jsondoc.Text(result["native_turn"])
	if thread == "" || turn == "" {
		return "", ""
	}
	var evidence codexReadEvidence
	if err := forEachNativeEvent(directory, func(frame any) error {
		params := jsondoc.Get(frame, "params")
		if jsondoc.Get(params, "threadId") == thread && jsondoc.Get(params, "turnId") == turn {
			evidence.observe(frame)
		}
		return nil
	}); err != nil {
		return "", ""
	}
	if evidence.submissions != 1 || !jsondoc.ValuesEqual(answer, jsondoc.Get(evidence.last.request, "arguments")) {
		return "", ""
	}
	if reason := evidence.interruption(newCodexReadProof(directory, source, atomicfile.ReadFile)); reason != "" {
		return turn, reason
	}
	return "", ""
}

func codexMaterialInterruption(value any) bool {
	if interruptionOnlyAnswer(value) {
		return true
	}
	answer := jsondoc.Object(value)
	reason, _ := answer["interruptionReason"].(string)
	return len(answer) == 2 && answer["blockingFact"] == worker.BlockingMaterialContamination && strings.TrimSpace(reason) != ""
}

type codexCompletedTool struct{ request, item any }

type codexReadEvidence struct {
	requests       map[string]any
	previous, last codexCompletedTool
	delivered      []codexContextPage
	submissions    int
}

// observe reports a successful dynamic tool completion matched to its request.
func (r *codexReadEvidence) observe(frame any) bool {
	params := jsondoc.Get(frame, "params")
	switch jsondoc.Get(frame, "method") {
	case "item/tool/call":
		if id := jsondoc.Text(jsondoc.Get(params, "callId")); id != "" && jsondoc.Get(frame, "id") != nil {
			if r.requests == nil {
				r.requests = make(map[string]any)
			}
			r.requests[id] = params
		}
	case "item/completed":
		item := jsondoc.Get(params, "item")
		switch jsondoc.Get(item, "type") {
		case "agentMessage", "reasoning":
			return false
		}
		id := jsondoc.Text(jsondoc.Get(item, "id"))
		r.previous, r.last = r.last, codexCompletedTool{request: r.requests[id], item: item}
		delete(r.requests, id)
		if !codexMatchingCompletedTool(r.last.request, item) || jsondoc.Get(item, "success") != true || jsondoc.Get(item, "status") != "completed" {
			return false
		}
		switch jsondoc.Get(item, "tool") {
		case nativeWorkspaceTool:
			if codexRequiredRead(jsondoc.Get(item, "arguments")) {
				if page, ok := readCodexContextPage(item); ok {
					r.delivered = append(r.delivered, page)
				}
			}
		case nativeSemanticTool:
			r.submissions++
		}
		return true
	}
	return false
}

// A semantic interruption alone never establishes the cause. A later completed
// task or reread keeps its original effect.
func (r codexReadEvidence) interruption(prove codexReadProof) string {
	read, submit := r.previous.request, r.last.request
	if prove == nil || len(r.requests) != 0 ||
		!codexMatchingCompletedTool(read, r.previous.item) || !codexMatchingCompletedTool(submit, r.last.item) ||
		jsondoc.Get(read, "tool") != nativeWorkspaceTool || jsondoc.Get(r.previous.item, "status") != "failed" || jsondoc.Get(r.previous.item, "success") != false ||
		jsondoc.Get(submit, "tool") != nativeSemanticTool {
		return ""
	}
	answer := jsondoc.Get(submit, "arguments")
	switch r.submissions {
	case 0:
		if !interruptionOnlyAnswer(answer) || codexContractRejection(r.last.item) == "" {
			return ""
		}
	case 1:
		if jsondoc.Get(r.last.item, "status") != "completed" || jsondoc.Get(r.last.item, "success") != true || !codexMaterialInterruption(answer) {
			return ""
		}
	default:
		return ""
	}
	return prove(read, r.last, r.delivered)
}

type codexReadProof func(read any, submit codexCompletedTool, delivered []codexContextPage) string

// One journal read uses one sample of its matching tool replies and rollout.
// The live runner samples at the current turn boundary.
func newCodexReadProof(directory string, source any, read func(string) ([]byte, error)) codexReadProof {
	type toolReply struct{ params, result any }
	type toolKey struct{ turn, call string }
	key := func(params any) toolKey {
		return toolKey{jsondoc.Text(jsondoc.Get(params, "turnId")), jsondoc.Text(jsondoc.Get(params, "callId"))}
	}
	thread := jsondoc.Text(jsondoc.Get(source, "threadId"))
	type evidence struct {
		replies map[toolKey]toolReply
		ended   map[string]bool
		calls   map[string]map[string]host.CodexDynamicToolCall
	}
	readEvidence := sync.OnceValue(func() *evidence {
		rollout, err := host.ReadCodexThreadFrom(jsondoc.Text(jsondoc.Get(jsondoc.Get(source, "thread"), "path")), read)
		if err != nil || rollout.ValidateIdentity(thread, "") != nil {
			return nil
		}
		ended := make(map[string]bool, len(rollout.Turns))
		for _, turn := range rollout.Turns {
			ended[turn.ID] = turn.State == "completed"
		}
		body, err := read(filepath.Join(directory, worker.ToolCallsFile))
		if err != nil {
			return nil
		}
		replies := make(map[toolKey]toolReply)
		if err := forEachEventLineReader(bytes.NewReader(body), func(line string) error {
			row, err := jsondoc.Decode([]byte(line))
			if err != nil {
				return err
			}
			request, result := jsondoc.Get(row, "request"), jsondoc.Get(row, "result")
			params := jsondoc.Get(request, "params")
			if jsondoc.Get(params, "threadId") == thread && jsondoc.Get(request, "method") == "item/tool/call" {
				replies[key(params)] = toolReply{params, result}
			}
			return nil
		}); err != nil {
			return nil
		}
		return &evidence{replies, ended, rollout.DynamicCalls}
	})
	return func(read any, submit codexCompletedTool, delivered []codexContextPage) string {
		args := jsondoc.Get(read, "arguments")
		if !codexRequiredRead(args) {
			return ""
		}
		original := readEvidence()
		if original == nil {
			return ""
		}
		readKey := key(read)
		readReply, submitReply := original.replies[readKey], original.replies[key(submit.request)]
		if !jsondoc.ValuesEqual(submitReply.params, submit.request) || jsondoc.Get(submitReply.result, "success") != jsondoc.Get(submit.item, "success") ||
			!jsondoc.ValuesEqual(jsondoc.Get(submitReply.result, "contentItems"), jsondoc.Get(submit.item, "contentItems")) {
			return ""
		}
		lost, ok := readCodexContextPage(readReply.result)
		if !original.ended[readKey.turn] || !jsondoc.ValuesEqual(readReply.params, read) || jsondoc.Get(readReply.result, "success") != true ||
			!ok || codexContextDelivered(lost, delivered) {
			return ""
		}
		call := original.calls[readKey.turn][readKey.call]
		arguments, err := jsondoc.Decode(call.Arguments)
		if err != nil || call.Tool != nativeWorkspaceTool || call.Status != "failed" || call.Success == nil || *call.Success ||
			call.Error != "dynamic tool call was cancelled before receiving a response" || !jsondoc.ValuesEqual(arguments, args) {
			return ""
		}
		return "required context: " + call.Error
	}
}

// A context read without a section delivers what the duty has to read.
func codexRequiredRead(arguments any) bool {
	return jsondoc.Get(arguments, "action") == "context" && jsondoc.Get(arguments, "section") == nil
}

type codexContextPage struct {
	From, To int
	Lines    []string
}

func readCodexContextPage(result any) (codexContextPage, bool) {
	items := jsondoc.List(jsondoc.Get(result, "contentItems"))
	var page codexContextPage
	if len(items) != 1 || jsondoc.Get(items[0], "type") != "inputText" ||
		json.Unmarshal([]byte(jsondoc.Text(jsondoc.Get(items[0], "text"))), &page) != nil ||
		page.From < 1 || page.To < page.From || len(page.Lines) != page.To-page.From+1 {
		return codexContextPage{}, false
	}
	return page, true
}

// A different page cannot establish receipt of the lost original lines.
func codexContextDelivered(lost codexContextPage, history []codexContextPage) bool {
	received := make([]bool, len(lost.Lines))
	for _, page := range history {
		for line := max(page.From, lost.From); line <= min(page.To, lost.To); line++ {
			if page.Lines[line-page.From] == lost.Lines[line-lost.From] {
				received[line-lost.From] = true
			}
		}
	}
	for _, delivered := range received {
		if !delivered {
			return false
		}
	}
	return true
}

func codexMatchingCompletedTool(request, item any) bool {
	return request != nil && jsondoc.Get(item, "type") == "dynamicToolCall" &&
		jsondoc.Get(request, "callId") == jsondoc.Get(item, "id") && jsondoc.Get(request, "tool") == jsondoc.Get(item, "tool") &&
		jsondoc.ValuesEqual(jsondoc.Get(request, "arguments"), jsondoc.Get(item, "arguments"))
}
