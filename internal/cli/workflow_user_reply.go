package cli

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
)

// User replies belong to the current invocation. Accepted events remain their
// authority; this result preserves the host's original optional text.
type workflowUserReply struct {
	RunID     string `json:"runId"`
	RequestID string `json:"requestId"`
	Revision  uint64 `json:"revision"`
	EventID   string `json:"eventId,omitempty"`
	CallID    string `json:"callId,omitempty"`
	Action    string `json:"action,omitempty"`
	Choice    string `json:"choice"`
	Decision  string `json:"decision,omitempty"`
	Reason    string `json:"reason"`
	Content   string `json:"content,omitempty"`
	Delivery  string `json:"delivery,omitempty"`
	Accepted  bool   `json:"accepted"`
}

type workflowNativeReplyEvidence struct {
	Provider  string          `json:"provider"`
	Session   string          `json:"session"`
	Metadata  json.RawMessage `json:"metadata"`
	RunID     string          `json:"runId"`
	RequestID string          `json:"requestId"`
	Revision  uint64          `json:"revision"`
	CallID    string          `json:"callId"`
	Action    string          `json:"action,omitempty"`
	Choice    string          `json:"choice"`
	Text      string          `json:"text"`
	Content   string          `json:"content,omitempty"`
}

type workflowNativeReplyObservation struct {
	Session string            `json:"session"`
	CallID  string            `json:"callId"`
	Results []json.RawMessage `json:"results"`
}

func workflowNativeReplyCallID(metadata json.RawMessage) (string, error) {
	var identity struct {
		ItemID     string `json:"itemId"`
		CallID     string `json:"callId"`
		ClaudeCall string `json:"claudecode/toolUseId"`
		HostCall   string `json:"formal-gates/call-id"`
	}
	if len(metadata) == 0 {
		return "", nil
	}
	if err := json.Unmarshal(metadata, &identity); err != nil {
		return "", err
	}
	if identity.ItemID != "" && identity.CallID != "" {
		return identity.CallID, nil
	}
	if identity.ClaudeCall != "" {
		return identity.ClaudeCall, nil
	}
	return identity.HostCall, nil
}

func workflowNativeReplySession(streams IO) (string, error) {
	session, err := host.ConversationSession(streams.nativeMetadata)
	if err != nil {
		return "", err
	}
	if session == "" && streams.nativeSource != nil {
		session = streams.nativeSource.Session
	}
	if session == "" && streams.owner != nil {
		session = streams.owner.Session
	}
	if session != "" && (streams.nativeSource != nil && streams.nativeSource.Session != "" && streams.nativeSource.Session != session || streams.owner != nil && streams.owner.Session != "" && streams.owner.Session != session) {
		return "", fmt.Errorf("HOST_CONTEXT_UNAVAILABLE: 原生回复缺少匹配的真实宿主会话")
	}
	return session, nil
}

func workflowReplyFromInput(runID, request string, revision uint64, input protocol.ControlUserInput) workflowUserReply {
	return workflowUserReply{RunID: runID, RequestID: request, Revision: revision, CallID: input.CallID, Action: input.Action, Choice: input.Choice, Reason: input.Text}
}

func (reply workflowUserReply) withAcceptedDecision(eventID string, choice protocol.AskOptionID) workflowUserReply {
	reply.EventID, reply.Decision, reply.Accepted = eventID, string(choice), true
	return reply
}

func assignWorkflowUserReply(streams IO, candidate facade.ControlCandidate, choice, reason string) {
	if streams.userReply == nil {
		return
	}
	request := string(candidate.Event.ID)
	if candidate.Event.Request != nil && candidate.Event.Request.Request != "" {
		request = string(candidate.Event.Request.Request)
	}
	if candidate.Event.Decide != nil {
		request = string(candidate.Event.Decide.Request)
	}
	*streams.userReply = workflowReplyFromInput(candidate.Run.RunID, request, candidate.Run.Revision, protocol.ControlUserInput{Choice: choice, Text: reason})
}

// Native reply payloads are evidence only; the engine Decide remains the authority.
func captureWorkflowUserReply(streams IO, candidate facade.ControlCandidate, choice, reason string, content json.RawMessage, action ...string) error {
	assignWorkflowUserReply(streams, candidate, choice, reason)
	if streams.userReply == nil {
		return nil
	}
	streams.userReply.Content = string(content)
	if len(action) != 0 {
		streams.userReply.Action = action[0]
	}
	if choice == "" && streams.userReply.Action == "" && len(content) == 0 || streams.nativeForm == nil {
		return nil
	}
	root := candidate.Root
	if root == "" {
		root = streams.replyRoot
	}
	if root == "" || candidate.Run.RunID == "" || streams.userReply.RequestID == "" {
		return nil
	}
	session, err := workflowNativeReplySession(streams)
	if err != nil {
		return err
	}
	callID, err := workflowNativeReplyCallID(streams.nativeMetadata)
	if err != nil {
		return err
	}
	if session == "" || callID == "" {
		return nil
	}
	streams.userReply.CallID = callID
	provider := ""
	if streams.owner != nil {
		provider = streams.owner.Provider
	}
	if provider == "" {
		var metadata struct {
			Provider string `json:"formal-gates/provider"`
		}
		if err := json.Unmarshal(streams.nativeMetadata, &metadata); err != nil {
			return err
		}
		provider = metadata.Provider
	}
	if workflowCodeModeConfirmation(streams) || workflowCodeModeFeedbackCaller(streams) {
		provider = host.Codex
	} else if streams.nativeSource != nil && streams.nativeSource.Session != "" {
		provider = host.Claude
	}
	body, err := json.Marshal(workflowNativeReplyEvidence{Provider: provider, Session: session, Metadata: streams.nativeMetadata, RunID: streams.userReply.RunID, RequestID: streams.userReply.RequestID, Revision: streams.userReply.Revision, CallID: callID, Action: streams.userReply.Action, Choice: choice, Text: reason, Content: string(content)})
	if err != nil {
		return err
	}
	_, _, err = facade.SaveOriginalPayload(workflowPayloadDirectory(root, candidate.Run.RunID, "native-replies"), body)
	if err != nil {
		return fmt.Errorf("无法保存原生回复的原始证据，决定尚未提交：%w", err)
	}
	return nil
}

func captureWorkflowFormResponse(streams IO, candidate facade.ControlCandidate, form *harness.Form) error {
	content := form.UnacceptedContent
	if len(content) == 0 {
		content = form.Content
	}
	if form.Action != "accept" && form.Action != "cancel" && form.Action != "decline" && len(content) == 0 {
		return nil
	}
	var answer struct{ Choice, Reason, Action string }
	if len(content) != 0 {
		_ = json.Unmarshal(content, &answer)
	}
	if answer.Choice == "" {
		answer.Choice = answer.Action
	}
	if len(form.RawContent) != 0 {
		content = form.RawContent
	}
	if form.Action == "accept" || form.Action == "cancel" || form.Action == "decline" {
		return captureWorkflowUserReply(streams, candidate, answer.Choice, answer.Reason, content, form.Action)
	}
	return captureWorkflowUserReply(streams, candidate, answer.Choice, answer.Reason, content)
}

func recordWorkflowUserReply(streams IO, candidate facade.ControlCandidate, choice, reason string) {
	var previous workflowUserReply
	if streams.userReply != nil {
		previous = *streams.userReply
	}
	assignWorkflowUserReply(streams, candidate, choice, reason)
	if streams.userReply != nil {
		if previous.RequestID == streams.userReply.RequestID && previous.Choice == choice && previous.Reason == reason {
			streams.userReply.Content = previous.Content
			streams.userReply.Action = previous.Action
			streams.userReply.CallID = previous.CallID
		}
		var decision protocol.AskOptionID
		if candidate.Event.Decide != nil {
			decision = candidate.Event.Decide.Choice
		}
		*streams.userReply = streams.userReply.withAcceptedDecision(string(candidate.Event.ID), decision)
	}
}

func workflowNativeUserInput(streams IO) (*protocol.ControlUserInput, error) {
	if streams.nativeForm == nil || streams.userReply == nil || streams.userReply.Choice == "" {
		return nil, nil
	}
	session, err := workflowNativeReplySession(streams)
	if err != nil {
		return nil, err
	}
	callID, err := workflowNativeReplyCallID(streams.nativeMetadata)
	if err != nil {
		return nil, err
	}
	if session == "" || callID == "" {
		if !workflowCodeModeConfirmation(streams) && !workflowCodeModeFeedbackCaller(streams) {
			return nil, nil
		}
		return nil, fmt.Errorf("HOST_CONTEXT_UNAVAILABLE: 原生回复缺少匹配的真实宿主会话，决定尚未提交")
	}
	return &protocol.ControlUserInput{Session: session, Choice: streams.userReply.Choice, Text: streams.userReply.Reason, CallID: callID, Action: streams.userReply.Action, ContentDigest: workflowReplyContentDigest(streams.userReply.Content)}, nil
}

func workflowReplyContentDigest(content string) string {
	if content == "" {
		return ""
	}
	return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(content)))
}

func workflowEvidenceMatchesDecision(original workflowNativeReplyEvidence, decision protocol.RecordedDecision) bool {
	input := decision.UserInput
	if input == nil || original.RequestID != decision.RequestID || original.Session != input.Session || original.Choice != input.Choice || original.Text != input.Text || original.Action == "cancel" || original.Action == "decline" {
		return false
	}
	return (input.CallID == "" || original.CallID == input.CallID) && (input.Action == "" || original.Action == input.Action) && (input.ContentDigest == "" || workflowReplyContentDigest(original.Content) == input.ContentDigest)
}

func workflowReplySeen(replies []workflowUserReply, reply workflowUserReply) bool {
	reply.Delivery = ""
	for _, actual := range replies {
		actual.Delivery = ""
		if actual == reply {
			return true
		}
	}
	return false
}

func workflowReplyFeedbackSource(reply workflowUserReply) map[string]string {
	reply.Delivery = ""
	body, _ := json.Marshal(reply)
	return map[string]string{"kind": "native-reply", "runId": reply.RunID, "requestId": reply.RequestID, "replyDigest": fmt.Sprintf("sha256:%x", sha256.Sum256(body))}
}

func readWorkflowNativeReplyEvidence(root, runID string) ([]workflowNativeReplyEvidence, error) {
	paths, err := facade.OriginalPayloadPaths(workflowPayloadDirectory(root, runID, "native-replies"))
	if err != nil {
		return nil, err
	}
	var evidence []workflowNativeReplyEvidence
	for _, path := range paths {
		body, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		var original workflowNativeReplyEvidence
		if err := json.Unmarshal(body, &original); err != nil {
			return nil, err
		}
		originalSession, err := host.ConversationSession(original.Metadata)
		if err != nil {
			return nil, err
		}
		originalCall, err := workflowNativeReplyCallID(original.Metadata)
		if err != nil {
			return nil, err
		}
		if originalSession != "" && originalSession != original.Session || originalCall != original.CallID {
			return nil, fmt.Errorf("原生回复证据与原宿主调用不一致")
		}
		evidence = append(evidence, original)
	}
	return evidence, nil
}

// Recovery reads the same accepted Decide input used by normal delivery.
// Only actual tool output in the original or current session establishes delivery.
func recoverWorkflowUserReply(streams IO, f *facade.Facade, root, request string) (bool, error) {
	if !workflowReplyObservationAvailable(streams) {
		return false, nil
	}
	runs, err := f.ControlRuns()
	if err != nil {
		return false, err
	}
	if len(runs) == 0 {
		return false, fmt.Errorf("HOST_CONTEXT_UNAVAILABLE: 原流程投影不可得，未判定用户回复送达状态")
	}
	if request != "" {
		runs = runs[:1]
	}
	for _, run := range runs {
		owner := f
		if run.RunID != runs[0].RunID {
			owner, err = facade.Open(root, run.RunID)
			if err != nil {
				return false, err
			}
		}
		decisions, err := owner.RecordedUserDecisions(request)
		if err != nil {
			return false, err
		}
		evidence, err := readWorkflowNativeReplyEvidence(root, run.RunID)
		if err != nil {
			return false, err
		}
		if len(decisions) == 0 && len(evidence) == 0 {
			continue
		}
		originalInputs := map[string]*workflowNativeReplyEvidence{}
		ambiguousEvidence := map[int]bool{}
		for _, decision := range decisions {
			var matches []int
			for index, original := range evidence {
				if workflowEvidenceMatchesDecision(original, decision) {
					matches = append(matches, index)
				}
			}
			if len(matches) == 1 {
				originalInputs[decision.RequestID] = &evidence[matches[0]]
			} else if len(matches) > 1 {
				for _, index := range matches {
					ambiguousEvidence[index] = true
				}
			}
		}
		readCurrentReplies, observeReply, err := workflowReplyObservations(streams, run)
		if err != nil {
			return false, err
		}
		recoverUnseenReply := func(reply workflowUserReply, original *workflowNativeReplyEvidence) (bool, error) {
			reply, seen, err := observeReply(reply, original)
			if err != nil || seen {
				return false, err
			}
			if reply.Delivery == "unknown" && workflowReplyPresentationContinues(streams, reply) {
				return false, nil
			}
			*streams.userReply = reply
			return true, nil
		}
		legacy := false
		for _, decision := range decisions {
			originalEvidence := originalInputs[decision.RequestID]
			if decision.UserInput == nil {
				delivered, err := readCurrentReplies()
				if err != nil {
					return false, err
				}
				seen := false
				for _, actual := range delivered {
					seen = seen || actual.RunID == run.RunID && actual.RequestID == decision.RequestID && actual.EventID == decision.EventID
				}
				legacy = legacy || !seen
				continue
			}
			input := decision.UserInput
			reply := workflowReplyFromInput(run.RunID, decision.RequestID, decision.Revision-1, *input).withAcceptedDecision(decision.EventID, decision.Choice)
			if originalEvidence != nil {
				reply.Content = originalEvidence.Content
				reply.Action = originalEvidence.Action
			}
			if found, err := recoverUnseenReply(reply, originalEvidence); err != nil || found {
				return found, err
			}
		}
		if legacy {
			return false, fmt.Errorf("USER_INPUT_UNAVAILABLE: 原 Decide 已接纳，但旧记录未保存原生输入，无法逐字恢复原补充；原决定保留")
		}
		for index := len(evidence) - 1; index >= 0; index-- {
			original := evidence[index]
			reply := workflowReplyFromInput(original.RunID, original.RequestID, original.Revision, protocol.ControlUserInput{CallID: original.CallID, Action: original.Action, Choice: original.Choice, Text: original.Text})
			reply.Content = original.Content
			if reply.RunID != run.RunID || reply.RequestID == "" || reply.CallID == "" || request != "" && reply.RequestID != request {
				continue
			}
			if originalInputs[original.RequestID] == &evidence[index] {
				continue
			}
			if ambiguousEvidence[index] {
				return false, fmt.Errorf("USER_INPUT_UNAVAILABLE: 原决定未保存足够的调用身份，无法区分同内容的多次原生回复；原决定与回复均保留")
			}
			if found, err := recoverUnseenReply(reply, &original); err != nil || found {
				return found, err
			}
		}
	}
	return false, nil
}

func acceptedWorkflowUserReply(streams IO) *workflowUserReply {
	if streams.userReply == nil || !streams.userReply.Accepted {
		return nil
	}
	return streams.userReply
}

func workflowConsumptionUserReply(value workflowConsumption) bool {
	if value.UserReply != nil {
		return true
	}
	for _, child := range value.Children {
		if workflowConsumptionUserReply(child) {
			return true
		}
	}
	return false
}

func workflowResultUserReply(value map[string]any) bool {
	if value["userReply"] != nil {
		return true
	}
	switch children := value["children"].(type) {
	case []any:
		for _, item := range children {
			if child, ok := item.(map[string]any); ok && workflowResultUserReply(child) {
				return true
			}
		}
	case map[string]any:
		for _, item := range children {
			if child, ok := item.(map[string]any); ok && workflowResultUserReply(child) {
				return true
			}
		}
	}
	return false
}
