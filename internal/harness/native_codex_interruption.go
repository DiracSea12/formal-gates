package harness

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"

	"formal-gates/internal/atomicfile"
	"formal-gates/internal/engine/worker"
	proofcodec "formal-gates/internal/harness/proof"
	"formal-gates/internal/host"
)

// codexResultInterruption observes a completed invocation whose native result
// was already published. Its terminal identity is still bound to the raw turn.
func codexResultInterruption(directory string, result map[string]any) (string, string) {
	answer, err := readJSONFile(filepath.Join(directory, "answer.json"))
	if err != nil || !codexMaterialInterruption(answer) {
		return "", ""
	}
	source, err := readJSONFile(filepath.Join(directory, "native-source.json"))
	if err != nil || getOf(source, "threadId") != result["identity"] {
		return "", ""
	}
	thread := textOf(result["identity"])
	turn := textOf(result["native_turn"])
	if thread == "" || turn == "" {
		return "", ""
	}
	var evidence codexReadEvidence
	if err := forEachNativeEvent(directory, func(frame any) error {
		params := getOf(frame, "params")
		if getOf(params, "threadId") == thread && getOf(params, "turnId") == turn {
			evidence.observe(frame)
		}
		return nil
	}); err != nil {
		return "", ""
	}
	if evidence.submissions != 1 || !proofcodec.ValuesEqual(answer, getOf(evidence.last.request, "arguments")) {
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
	answer := objectOrEmpty(value)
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
	params := getOf(frame, "params")
	switch getOf(frame, "method") {
	case "item/tool/call":
		if id := textOf(getOf(params, "callId")); id != "" && getOf(frame, "id") != nil {
			if r.requests == nil {
				r.requests = make(map[string]any)
			}
			r.requests[id] = params
		}
	case "item/completed":
		item := getOf(params, "item")
		switch getOf(item, "type") {
		case "agentMessage", "reasoning":
			return false
		}
		id := textOf(getOf(item, "id"))
		r.previous, r.last = r.last, codexCompletedTool{request: r.requests[id], item: item}
		delete(r.requests, id)
		if !codexMatchingCompletedTool(r.last.request, item) || getOf(item, "success") != true || getOf(item, "status") != "completed" {
			return false
		}
		switch getOf(item, "tool") {
		case nativeWorkspaceTool:
			if codexRequiredRead(getOf(item, "arguments")) {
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
		getOf(read, "tool") != nativeWorkspaceTool || getOf(r.previous.item, "status") != "failed" || getOf(r.previous.item, "success") != false ||
		getOf(submit, "tool") != nativeSemanticTool {
		return ""
	}
	answer := getOf(submit, "arguments")
	switch r.submissions {
	case 0:
		if !interruptionOnlyAnswer(answer) || codexContractRejection(r.last.item) == "" {
			return ""
		}
	case 1:
		if getOf(r.last.item, "status") != "completed" || getOf(r.last.item, "success") != true || !codexMaterialInterruption(answer) {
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
		return toolKey{textOf(getOf(params, "turnId")), textOf(getOf(params, "callId"))}
	}
	thread := textOf(getOf(source, "threadId"))
	type evidence struct {
		replies map[toolKey]toolReply
		ended   map[string]bool
		calls   map[string]map[string]host.CodexDynamicToolCall
	}
	readEvidence := sync.OnceValue(func() *evidence {
		rollout, err := host.ReadCodexThreadFrom(textOf(getOf(getOf(source, "thread"), "path")), read)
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
			row, err := decodeNativeJSON([]byte(line))
			if err != nil {
				return err
			}
			request, result := getOf(row, "request"), getOf(row, "result")
			params := getOf(request, "params")
			if getOf(params, "threadId") == thread && getOf(request, "method") == "item/tool/call" {
				replies[key(params)] = toolReply{params, result}
			}
			return nil
		}); err != nil {
			return nil
		}
		return &evidence{replies, ended, rollout.DynamicCalls}
	})
	return func(read any, submit codexCompletedTool, delivered []codexContextPage) string {
		args := getOf(read, "arguments")
		if !codexRequiredRead(args) {
			return ""
		}
		original := readEvidence()
		if original == nil {
			return ""
		}
		readKey := key(read)
		readReply, submitReply := original.replies[readKey], original.replies[key(submit.request)]
		if !proofcodec.ValuesEqual(submitReply.params, submit.request) || getOf(submitReply.result, "success") != getOf(submit.item, "success") ||
			!proofcodec.ValuesEqual(getOf(submitReply.result, "contentItems"), getOf(submit.item, "contentItems")) {
			return ""
		}
		lost, ok := readCodexContextPage(readReply.result)
		if !original.ended[readKey.turn] || !proofcodec.ValuesEqual(readReply.params, read) || getOf(readReply.result, "success") != true ||
			!ok || codexContextDelivered(lost, delivered) {
			return ""
		}
		call := original.calls[readKey.turn][readKey.call]
		arguments, err := decodeNativeJSON(call.Arguments)
		if err != nil || call.Tool != nativeWorkspaceTool || call.Status != "failed" || call.Success == nil || *call.Success ||
			call.Error != "dynamic tool call was cancelled before receiving a response" || !proofcodec.ValuesEqual(arguments, args) {
			return ""
		}
		return "required context: " + call.Error
	}
}

// A context read without a section delivers what the duty has to read.
func codexRequiredRead(arguments any) bool {
	return getOf(arguments, "action") == "context" && getOf(arguments, "section") == nil
}

type codexContextPage struct {
	From, To int
	Lines    []string
}

func readCodexContextPage(result any) (codexContextPage, bool) {
	items := listOf(getOf(result, "contentItems"))
	var page codexContextPage
	if len(items) != 1 || getOf(items[0], "type") != "inputText" ||
		json.Unmarshal([]byte(textOf(getOf(items[0], "text"))), &page) != nil ||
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
	return request != nil && getOf(item, "type") == "dynamicToolCall" &&
		getOf(request, "callId") == getOf(item, "id") && getOf(request, "tool") == getOf(item, "tool") &&
		proofcodec.ValuesEqual(getOf(request, "arguments"), getOf(item, "arguments"))
}
