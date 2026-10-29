package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/host"
)

func workflowCodeModeFeedbackCaller(streams IO) bool {
	var metadata struct{ ItemID, CallID string }
	return json.Unmarshal(streams.nativeMetadata, &metadata) == nil && metadata.ItemID != "" && metadata.CallID != ""
}

func workflowFindCodexThread(run facade.Run, session string) (host.CodexThread, error) {
	var roots []string
	if run.Settings != nil && run.Settings.Values.Native["codexConfigRoot"] != "" {
		roots = append(roots, run.Settings.Values.Native["codexConfigRoot"])
	}
	if root := os.Getenv("CODEX_HOME"); root != "" {
		roots = append(roots, root)
	}
	if home, err := os.UserHomeDir(); err == nil {
		roots = append(roots, filepath.Join(home, ".codex"))
	}
	var last error
	for index, root := range roots {
		duplicate := false
		for _, earlier := range roots[:index] {
			duplicate = duplicate || root == earlier
		}
		if duplicate {
			continue
		}
		thread, err := host.FindCodexThread(root, session)
		if err == nil {
			return thread, nil
		}
		if !errors.Is(err, host.ErrInvocationPending) {
			return host.CodexThread{}, err
		}
		last = err
	}
	if last == nil {
		last = fmt.Errorf("Codex conversation root is unavailable")
	}
	return host.CodexThread{}, last
}

// Replies and calling-item completion come from one original-thread observation.
// Current replies retain the invoking item's output boundary.
type workflowCodeModeObservation struct {
	session        string
	replies        []workflowUserReply
	currentReplies []workflowUserReply
	settled        map[[2]string]bool
}

func readWorkflowCodeModeObservation(streams IO, run facade.Run) (workflowCodeModeObservation, error) {
	parent, err := host.ConversationSession(streams.nativeMetadata)
	if err != nil {
		return workflowCodeModeObservation{}, err
	}
	turn, err := host.ConversationTurn(streams.nativeMetadata)
	if err != nil {
		return workflowCodeModeObservation{}, err
	}
	var metadata struct{ ItemID, CallID string }
	if err := json.Unmarshal(streams.nativeMetadata, &metadata); err != nil {
		return workflowCodeModeObservation{}, err
	}
	if parent == "" || turn == "" || metadata.ItemID == "" || metadata.CallID == "" || streams.nativeSource != nil && streams.nativeSource.Session != parent {
		return workflowCodeModeObservation{}, fmt.Errorf("HOST_CONTEXT_UNAVAILABLE: original conversation and turn are required for native reply recovery")
	}
	thread, err := workflowFindCodexThread(run, parent)
	if errors.Is(err, host.ErrInvocationPending) {
		return workflowCodeModeObservation{}, fmt.Errorf("HOST_CONTEXT_UNAVAILABLE: 原会话输出尚不可判定，未将用户回复视为已送达或缺失")
	}
	if err != nil {
		return workflowCodeModeObservation{}, err
	}
	before := 0
	for _, original := range thread.Turns {
		if original.ID == turn {
			for _, call := range original.Tools {
				if call.Type == "custom_tool_call" && call.ItemID == metadata.ItemID {
					before = call.SourceLine
				}
			}
		}
	}
	if before == 0 {
		return workflowCodeModeObservation{}, fmt.Errorf("HOST_CONTEXT_UNAVAILABLE: current native tool item is not yet identifiable in the original conversation")
	}
	return observeWorkflowCodeModeThread(thread, before, [2]string{turn, metadata.ItemID}), nil
}

func workflowReplyObservationAvailable(streams IO) bool {
	return workflowCodeModeConfirmation(streams) || workflowCodeModeFeedbackCaller(streams) || streams.nativeReplySource != nil || streams.owner != nil || streams.nativeSource != nil
}

// The closures share only this recovery's output snapshots. Current-source errors
// take precedence; an unreadable or unfinished original leaves delivery unknown.
func workflowReplyObservations(streams IO, run facade.Run) (readCurrent func() ([]workflowUserReply, error), observeReply func(workflowUserReply, *workflowNativeReplyEvidence) (workflowUserReply, bool, error), err error) {
	session, err := workflowNativeReplySession(streams)
	if err != nil || session == "" || streams.nativeSource != nil && streams.nativeSource.Session != session {
		return nil, nil, fmt.Errorf("HOST_CONTEXT_UNAVAILABLE: 无法核对原用户回复的真实会话；原决定保留")
	}
	var currentReplies []workflowUserReply
	currentRead := false
	originals := map[string]workflowCodeModeObservation{}
	readCurrent = func() ([]workflowUserReply, error) {
		if currentRead {
			return currentReplies, nil
		}
		if streams.nativeReplySource != nil {
			for _, result := range streams.nativeReplySource.Results {
				observeWorkflowOutputReplies(result, func(reply workflowUserReply) { currentReplies = append(currentReplies, reply) })
			}
		} else if workflowCodeModeConfirmation(streams) || workflowCodeModeFeedbackCaller(streams) {
			observation, err := readWorkflowCodeModeObservation(streams, run)
			if err != nil {
				return nil, err
			}
			originals[observation.session] = observation
			currentReplies = observation.currentReplies
		}
		currentRead = true
		return currentReplies, nil
	}
	observeReply = func(reply workflowUserReply, original *workflowNativeReplyEvidence) (workflowUserReply, bool, error) {
		current, err := readCurrent()
		if err != nil {
			return reply, false, err
		}
		if workflowReplySeen(current, reply) {
			return reply, true, nil
		}
		if workflowCodexReplyEvidence(original) {
			observation, read := originals[original.Session]
			if !read {
				thread, readErr := workflowFindCodexThread(run, original.Session)
				if readErr == nil {
					observation = observeWorkflowCodeModeThread(thread, 0, [2]string{})
					originals[original.Session] = observation
				}
				read = readErr == nil
			}
			if read {
				if workflowReplySeen(observation.replies, reply) {
					return reply, true, nil
				}
				if settled, err := observation.originalSettled(*original); err == nil && settled {
					return reply, false, nil
				}
			}
		}
		reply.Delivery = "unknown"
		return reply, false, nil
	}
	return readCurrent, observeReply, nil
}

func (observation workflowCodeModeObservation) originalSettled(evidence workflowNativeReplyEvidence) (bool, error) {
	turnID, err := host.ConversationTurn(evidence.Metadata)
	if err != nil {
		return false, err
	}
	var identity struct {
		ItemID string `json:"itemId"`
	}
	if err := json.Unmarshal(evidence.Metadata, &identity); err != nil {
		return false, err
	}
	if turnID == "" || identity.ItemID == "" {
		return false, fmt.Errorf("原生回复缺少原调用的轮次或项目身份")
	}
	settled, found := observation.settled[[2]string{turnID, identity.ItemID}]
	if !found {
		return false, fmt.Errorf("原生回复的原调用在宿主记录中不可核对")
	}
	return settled, nil
}

func workflowCodexReplyEvidence(evidence *workflowNativeReplyEvidence) bool {
	if evidence == nil {
		return false
	}
	if evidence.Provider != "" {
		provider, err := host.Lookup(evidence.Provider)
		return err == nil && provider.ID == host.Codex
	}
	if !workflowCodeModeFeedbackCaller(IO{nativeMetadata: evidence.Metadata}) {
		return false
	}
	session, sessionErr := host.ConversationSession(evidence.Metadata)
	turn, turnErr := host.ConversationTurn(evidence.Metadata)
	return sessionErr == nil && turnErr == nil && session != "" && session == evidence.Session && turn != ""
}

func workflowCodeModeOutputStatus(call host.CodexToolCall, index int) string {
	if index >= len(call.Outputs) || index >= len(call.OutputNames) || call.OutputNames[index] != "" {
		return ""
	}
	var text string
	if json.Unmarshal(call.Outputs[index], &text) != nil {
		var blocks []struct{ Type, Text string }
		if json.Unmarshal(call.Outputs[index], &blocks) != nil || len(blocks) == 0 || blocks[0].Type != "input_text" {
			return ""
		}
		text = blocks[0].Text
	}
	line, rest, ok := strings.Cut(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	if !ok {
		return ""
	}
	wall, body, ok := strings.Cut(rest, "\n")
	duration := strings.TrimSuffix(strings.TrimPrefix(wall, "Wall time "), " seconds")
	if !ok || !strings.HasPrefix(wall, "Wall time ") || !strings.HasSuffix(wall, " seconds") || !strings.HasPrefix(body, "Output:\n") {
		return ""
	}
	if seconds, err := strconv.ParseFloat(duration, 64); err != nil || seconds < 0 {
		return ""
	}
	if line == "Script completed" || line == "Script failed" || line == "Script terminated" {
		return line
	}
	if cell, ok := strings.CutPrefix(line, "Script running with cell ID "); ok && cell != "" && !strings.ContainsAny(cell, " \t\r\n") {
		return line
	}
	return ""
}

// Exec yields associate each wait once. Delivery can be observed across turns;
// completion belongs only to the original calling item and its own turn.
func observeWorkflowCodeModeThread(thread host.CodexThread, before int, currentItem [2]string) workflowCodeModeObservation {
	type callStatus struct {
		turn, cell           string
		cellLine, latestLine int
		latestStatus         string
		invalid              bool
	}
	type cellSources struct {
		line, beforeLine int
		calls            []*callStatus
	}
	observation := workflowCodeModeObservation{session: thread.ID, settled: map[[2]string]bool{}}
	cells := map[string]*cellSources{}
	calls := map[[2]string]*callStatus{}
	var currentOutputs []workflowUserReply
	update := func(state *callStatus, call host.CodexToolCall, index int, status string) {
		if state.invalid {
			return
		}
		if index >= len(call.OutputLines) || index >= len(call.OutputNames) || call.OutputLines[index] <= call.SourceLine {
			state.invalid = true
			return
		}
		if call.OutputNames[index] != "" {
			return
		}
		if cell, ok := strings.CutPrefix(status, "Script running with cell ID "); ok {
			if state.cell != "" && state.cell != cell {
				state.invalid = true
				return
			}
			state.cell = cell
			if state.cellLine == 0 || call.OutputLines[index] < state.cellLine {
				state.cellLine = call.OutputLines[index]
			}
		}
		if call.OutputLines[index] > state.latestLine {
			state.latestLine, state.latestStatus = call.OutputLines[index], status
		}
	}
	for _, turn := range thread.Turns {
		for _, call := range turn.Tools {
			key := [2]string{turn.ID, call.ItemID}
			exec := call.Type == "custom_tool_call" && (call.Name == "exec" || call.Name == "functions.exec")
			var state *callStatus
			if exec {
				state = &callStatus{turn: turn.ID}
			}
			if _, found := calls[key]; !found {
				calls[key] = state
			}
			var linked *cellSources
			if call.Type == "function_call" && (call.Name == "wait" || call.Name == "functions.wait") {
				var input struct {
					CellID string `json:"cell_id"`
				}
				if json.Unmarshal([]byte(call.Arguments), &input) == nil {
					linked = cells[input.CellID]
				}
			}
			for index, output := range call.Outputs {
				status := ""
				if exec || linked != nil {
					status = workflowCodeModeOutputStatus(call, index)
				}
				if exec {
					update(state, call, index, status)
				} else if linked != nil {
					for _, original := range linked.calls {
						if original.turn == turn.ID && call.SourceLine > original.cellLine {
							update(original, call, index, status)
						}
					}
				}
				if index >= len(call.OutputLines) {
					continue
				}
				line := call.OutputLines[index]
				visible := before > 0 && line < before
				if exec {
					if cell, ok := strings.CutPrefix(status, "Script running with cell ID "); ok {
						if cells[cell] == nil {
							cells[cell] = &cellSources{}
						}
						cells[cell].line = line
						if visible {
							cells[cell].beforeLine = line
						}
					}
				}
				originalOutput := exec || linked != nil && linked.line != 0 && linked.line < call.SourceLine
				priorOutput := visible && (exec || linked != nil && linked.beforeLine != 0 && linked.beforeLine < call.SourceLine)
				currentOutput := exec && key == currentItem && line >= before
				if originalOutput || priorOutput || currentOutput {
					observeWorkflowOutputReplies(output, func(reply workflowUserReply) {
						if originalOutput {
							observation.replies = append(observation.replies, reply)
						}
						if priorOutput {
							observation.currentReplies = append(observation.currentReplies, reply)
						}
						if currentOutput {
							currentOutputs = append(currentOutputs, reply)
						}
					})
				}
			}
			if exec && state.cell != "" {
				if cells[state.cell] == nil {
					cells[state.cell] = &cellSources{}
				}
				cells[state.cell].calls = append(cells[state.cell].calls, state)
			}
		}
	}
	observation.currentReplies = append(observation.currentReplies, currentOutputs...)
	for key, state := range calls {
		observation.settled[key] = state != nil && !state.invalid && (state.latestStatus == "Script completed" || state.latestStatus == "Script failed" || state.latestStatus == "Script terminated")
	}
	return observation
}

// Read delivered native replies from original MCP output.
func observeWorkflowOutputReplies(raw json.RawMessage, observe func(workflowUserReply)) {
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return
	}
	var collect func(any)
	collect = func(value any) {
		switch v := value.(type) {
		case string:
			var decoded any
			if json.Unmarshal([]byte(v), &decoded) == nil {
				collect(decoded)
			}
		case []any:
			for _, item := range v {
				collect(item)
			}
		case map[string]any:
			status, hasStatus := v["isError"]
			if !hasStatus || status == false || status == true {
				if content, ok := v["structuredContent"].(map[string]any); ok {
					var read func(map[string]any)
					read = func(current map[string]any) {
						if current["userReply"] != nil {
							encoded, _ := json.Marshal(current["userReply"])
							var reply workflowUserReply
							if json.Unmarshal(encoded, &reply) == nil && reply.RunID != "" && reply.RequestID != "" && (reply.Accepted && reply.EventID != "" || !reply.Accepted && reply.CallID != "") {
								observe(reply)
							}
						}
						switch children := current["children"].(type) {
						case []any:
							for _, child := range children {
								if c, ok := child.(map[string]any); ok {
									read(c)
								}
							}
						case map[string]any:
							for _, child := range children {
								if c, ok := child.(map[string]any); ok {
									read(c)
								}
							}
						}
					}
					read(content)
					return
				}
			}
			if v["type"] == "input_text" || v["type"] == "text" {
				if body, ok := v["text"].(string); ok {
					var decoded any
					if json.Unmarshal([]byte(body), &decoded) == nil {
						collect(decoded)
					}
				}
			}
		}
	}
	collect(value)
}

func workflowFeedbackSourceKey(source map[string]string) string {
	body, _ := json.Marshal(source)
	return string(body)
}

type workflowPresentation struct {
	Source  map[string]string `json:"source"`
	Problem string            `json:"problem"`
	Fix     string            `json:"fix"`
}

// One invocation continues one displayed interaction, including when child
// consumers run concurrently. This is a routing choice, not approval evidence.
type workflowPresentationStep struct {
	mu           sync.Mutex
	key          string
	replySources []map[string]string
}

func workflowReplyPresentationContinues(streams IO, reply workflowUserReply) bool {
	if streams.replyRecoveryOnly {
		return false
	}
	source := workflowReplyFeedbackSource(reply)
	for _, item := range streams.presentation {
		if workflowFeedbackSourceKey(item.Source) != workflowFeedbackSourceKey(source) {
			continue
		}
		if streams.presentationStep != nil {
			streams.presentationStep.mu.Lock()
			streams.presentationStep.replySources = appendUniqueWorkflowSource(streams.presentationStep.replySources, source)
			streams.presentationStep.mu.Unlock()
		}
		return true
	}
	return false
}

func appendUniqueWorkflowSource(sources []map[string]string, source map[string]string) []map[string]string {
	for _, existing := range sources {
		if workflowFeedbackSourceKey(existing) == workflowFeedbackSourceKey(source) {
			return sources
		}
	}
	return append(sources, source)
}

func workflowReplyPresentationSources(streams IO, runID string) []map[string]string {
	if streams.presentationStep == nil {
		return nil
	}
	streams.presentationStep.mu.Lock()
	defer streams.presentationStep.mu.Unlock()
	var result []map[string]string
	for _, source := range streams.presentationStep.replySources {
		if runID == "" || source["runId"] == runID {
			result = append(result, source)
		}
	}
	return result
}

func workflowFeedbackReplySources(streams IO, sources []map[string]string) []map[string]string {
	result := append([]map[string]string(nil), sources...)
	for _, source := range sources {
		for _, reply := range workflowReplyPresentationSources(streams, source["runId"]) {
			result = appendUniqueWorkflowSource(result, reply)
		}
	}
	return result
}

func workflowPresentationContinues(streams IO, sources []map[string]string, key string) bool {
	if len(streams.presentation) == 0 || len(sources) == 0 {
		return false
	}
	for _, source := range sources {
		matched := false
		for _, item := range streams.presentation {
			if workflowFeedbackSourceKey(item.Source) == workflowFeedbackSourceKey(source) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	if streams.presentationStep == nil {
		return true
	}
	streams.presentationStep.mu.Lock()
	defer streams.presentationStep.mu.Unlock()
	if streams.presentationStep.key == "" {
		streams.presentationStep.key = key
	}
	return streams.presentationStep.key == key
}

// The source envelope carries native scope; the original MCP metadata and
// transcript remain the tool-call evidence.
type workflowNativeSource struct {
	Session              string                            `json:"session"`
	Agent                string                            `json:"agent,omitempty"`
	Transport            string                            `json:"transport,omitempty"`
	ObserveInterruptions []workflowInterruptionObservation `json:"observeInterruptions,omitempty"`
	home                 string
}

func workflowClaudeSource(name string, raw, metadata json.RawMessage) (json.RawMessage, *workflowNativeSource, *facade.OwnerBinding, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, nil, nil, err
	}
	if fields["source"] == nil {
		return raw, nil, nil, nil
	}
	var source workflowNativeSource
	if err := json.Unmarshal(fields["source"], &source); err != nil {
		return nil, nil, nil, err
	}
	delete(fields, "source")
	body, err := json.Marshal(fields)
	if err != nil {
		return nil, nil, nil, err
	}
	if source.Transport != "" {
		if source.Transport != "codex-code-mode" || name != "drive" || source.Session != "" || source.Agent != "" {
			return nil, nil, nil, fmt.Errorf("select the Codex Code Mode transport only for the controlling drive call; native identity comes from host metadata")
		}
		source.Session, err = host.ConversationSession(metadata)
		if err != nil {
			return nil, nil, nil, err
		}
		turn, err := host.ConversationTurn(metadata)
		if err != nil {
			return nil, nil, nil, err
		}
		if source.Session == "" || turn == "" {
			return nil, nil, nil, fmt.Errorf("HOST_CONTEXT_UNAVAILABLE: actual Codex calling conversation and turn are required")
		}
		return body, &source, &facade.OwnerBinding{Session: source.Session, Provider: host.Codex}, nil
	}
	if len(source.ObserveInterruptions) != 0 {
		return nil, nil, nil, fmt.Errorf("interruption observation requires the controlling Codex Code Mode drive call")
	}
	source.home = os.Getenv("CLAUDE_CONFIG_DIR")
	if source.home == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, nil, nil, err
		}
		source.home = filepath.Join(home, ".claude")
	}
	parent, _, err := host.ClaudeTranscript(source.home, source.Session, "")
	if err != nil {
		return nil, nil, nil, err
	}
	owner := &facade.OwnerBinding{Session: source.Session, Transcript: parent, Provider: host.Claude}
	if source.Agent != "" {
		if name != "worker" {
			return nil, nil, nil, fmt.Errorf("managed native child requires its original worker tool")
		}
		var input workflowWorkerInput
		if err := json.Unmarshal(body, &input); err != nil {
			return nil, nil, nil, err
		}
		if input.Material == "" {
			return nil, nil, nil, fmt.Errorf("native child requires its original material")
		}
		f, material, err := facade.OpenWorkerMaterial(input.Material)
		if err != nil {
			return nil, nil, nil, err
		}
		run, err := f.Show()
		if err != nil {
			return nil, nil, nil, err
		}
		resume := ""
		for _, intent := range run.AdapterIntents {
			if intent.Resume != nil && intent.Resume.WorkerActionID == material.ActionID {
				resume = intent.ActionID
			}
		}
		request, _, _, _, err := f.WorkerExecutionRequest(material, resume)
		if err != nil {
			return nil, nil, nil, err
		}
		var ref host.Invocation
		reference, err := json.Marshal(request["host"])
		if err == nil {
			err = json.Unmarshal(reference, &ref)
		}
		if err != nil {
			return nil, nil, nil, err
		}
		if ref.Provider != host.Claude || ref.Parent != source.Session {
			return nil, nil, nil, fmt.Errorf("Claude caller differs from its original reservation")
		}
		if ref.Turn == "" {
			ref, err = host.FindClaudeInvocation(source.home, ref)
			if err != nil {
				return nil, nil, nil, err
			}
		}
		if ref.Session != source.Agent {
			return nil, nil, nil, fmt.Errorf("Claude caller differs from its original child")
		}
		var meta struct {
			CallID string `json:"claudecode/toolUseId"`
		}
		if err := json.Unmarshal(metadata, &meta); err != nil {
			return nil, nil, nil, err
		}
		if meta.CallID == "" {
			return nil, nil, nil, fmt.Errorf("Claude original MCP tool-use identity is unavailable")
		}
		if err := host.VerifyClaudeTool(ref, meta.CallID, name, body); err != nil {
			return nil, nil, nil, err
		}
	}
	return body, &source, owner, nil
}
