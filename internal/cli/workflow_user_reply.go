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

// workflowUserReply is the user's own answer to a native form. Native answers
// are saved with their run before the decision is submitted and are returned
// until a later call presents their feedback source, so an interrupted call
// delivers them again instead of losing them. The engine Decide remains the
// authority for what was accepted.
type workflowUserReply struct {
	RunID     string `json:"runId"`
	RequestID string `json:"requestId"`
	Revision  uint64 `json:"revision"`
	EventID   string `json:"eventId,omitempty"`
	Action    string `json:"action,omitempty"`
	Choice    string `json:"choice"`
	Decision  string `json:"decision,omitempty"`
	Reason    string `json:"reason"`
	Content   string `json:"content,omitempty"`
	Accepted  bool   `json:"accepted"`
}

const (
	workflowRepliesPayload          = "native-replies"
	workflowPresentedRepliesPayload = "native-replies-presented"
)

func workflowReplyRequest(candidate facade.ControlCandidate) string {
	switch {
	case candidate.Event.Decide != nil:
		return string(candidate.Event.Decide.Request)
	case candidate.Event.Request != nil && candidate.Event.Request.Request != "":
		return string(candidate.Event.Request.Request)
	}
	return string(candidate.Event.ID)
}

// captureWorkflowUserReply keeps the answer for this call and saves a native
// answer from an identified conversation before its decision is submitted.
func captureWorkflowUserReply(streams IO, candidate facade.ControlCandidate, choice, reason string, content json.RawMessage, action string) error {
	if streams.userReply == nil {
		return nil
	}
	reply := workflowUserReply{RunID: candidate.Run.RunID, RequestID: workflowReplyRequest(candidate), Revision: candidate.Run.Revision, Action: action, Choice: choice, Reason: reason, Content: string(content)}
	*streams.userReply = reply
	root := candidate.Root
	if root == "" {
		root = streams.replyRoot
	}
	if streams.nativeForm == nil || root == "" || reply.RunID == "" || reply.RequestID == "" || choice == "" && action == "" && len(content) == 0 {
		return nil
	}
	// Only a reply from an identified host conversation can be resumed there.
	if session, err := workflowNativeSession(streams); err != nil || session == "" {
		return err
	}
	body, err := json.Marshal(reply)
	if err != nil {
		return err
	}
	if _, _, err := facade.SaveOriginalPayload(workflowPayloadDirectory(root, reply.RunID, workflowRepliesPayload), body); err != nil {
		return fmt.Errorf("无法保存原生回复，决定尚未提交：%w", err)
	}
	return nil
}

func captureWorkflowFormResponse(streams IO, candidate facade.ControlCandidate, form *harness.Form) error {
	content := form.UnacceptedContent
	if len(content) == 0 {
		content = form.Content
	}
	completed := form.Action == "accept" || form.Action == "cancel" || form.Action == "decline"
	if !completed && len(content) == 0 {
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
	action := ""
	if completed {
		action = form.Action
	}
	return captureWorkflowUserReply(streams, candidate, answer.Choice, answer.Reason, content, action)
}

// recordWorkflowUserReply marks this call's answer as accepted by candidate.
func recordWorkflowUserReply(streams IO, candidate facade.ControlCandidate, choice, reason string) {
	reply := streams.userReply
	if reply == nil {
		return
	}
	if reply.RequestID != workflowReplyRequest(candidate) || reply.Choice != choice || reply.Reason != reason {
		*reply = workflowUserReply{RunID: candidate.Run.RunID, RequestID: workflowReplyRequest(candidate), Revision: candidate.Run.Revision, Choice: choice, Reason: reason}
	}
	reply.EventID, reply.Accepted = string(candidate.Event.ID), true
	if candidate.Event.Decide != nil {
		reply.Decision = string(candidate.Event.Decide.Choice)
	}
}

func workflowNativeSession(streams IO) (string, error) {
	session, err := host.ConversationSession(streams.nativeMetadata)
	if session == "" && streams.nativeSource != nil {
		session = streams.nativeSource.Session
	}
	if session == "" && streams.owner != nil {
		session = streams.owner.Session
	}
	return session, err
}

// workflowNativeUserInput is the native answer recorded with the engine Decide.
func workflowNativeUserInput(streams IO) (*protocol.ControlUserInput, error) {
	reply := streams.userReply
	if streams.nativeForm == nil || reply == nil || reply.Choice == "" {
		return nil, nil
	}
	session, err := workflowNativeSession(streams)
	if err != nil || session == "" {
		return nil, err
	}
	return &protocol.ControlUserInput{Session: session, Choice: reply.Choice, Text: reply.Reason, Action: reply.Action}, nil
}

// workflowReplySource identifies a reply independently of its later acceptance.
func workflowReplySource(reply workflowUserReply) map[string]string {
	reply.EventID, reply.Decision, reply.Accepted = "", "", false
	body, _ := json.Marshal(reply)
	return map[string]string{"kind": "native-reply", "runId": reply.RunID, "requestId": reply.RequestID, "replyDigest": fmt.Sprintf("sha256:%x", sha256.Sum256(body))}
}

// presentWorkflowUserReplies records the native replies whose sources the
// caller presented, so they are not returned again.
func presentWorkflowUserReplies(streams IO, root string) error {
	for _, item := range streams.presentation {
		if item.Source["kind"] != "native-reply" || item.Source["runId"] == "" {
			continue
		}
		directory := workflowPayloadDirectory(root, item.Source["runId"], workflowPresentedRepliesPayload)
		if _, _, err := facade.SaveOriginalPayload(directory, []byte(workflowFeedbackSourceKey(item.Source))); err != nil {
			return err
		}
	}
	return nil
}

func readWorkflowPayloads(directory string) ([][]byte, error) {
	paths, err := facade.OriginalPayloadPaths(directory)
	if err != nil {
		return nil, err
	}
	bodies := make([][]byte, 0, len(paths))
	for _, path := range paths {
		body, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		bodies = append(bodies, body)
	}
	return bodies, nil
}

// pendingWorkflowUserReply returns the earliest saved reply of the run that
// has not been presented, with its accepted decision when there is one.
func pendingWorkflowUserReply(f *facade.Facade, root, runID string) (*workflowUserReply, error) {
	saved, err := readWorkflowPayloads(workflowPayloadDirectory(root, runID, workflowRepliesPayload))
	if err != nil || len(saved) == 0 {
		return nil, err
	}
	presented, err := readWorkflowPayloads(workflowPayloadDirectory(root, runID, workflowPresentedRepliesPayload))
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, key := range presented {
		seen[string(key)] = true
	}
	for _, body := range saved {
		var reply workflowUserReply
		if err := json.Unmarshal(body, &reply); err != nil {
			return nil, err
		}
		if seen[workflowFeedbackSourceKey(workflowReplySource(reply))] {
			continue
		}
		decision, err := f.RecordedUserDecision(reply.RequestID)
		if err != nil {
			return nil, err
		}
		if decision != nil && decision.UserInput.Choice == reply.Choice && decision.UserInput.Text == reply.Reason {
			reply.EventID, reply.Decision, reply.Accepted = decision.EventID, string(decision.Choice), true
		}
		return &reply, nil
	}
	return nil, nil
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
	var children []any
	switch items := value["children"].(type) {
	case []any:
		children = items
	case map[string]any:
		for _, item := range items {
			children = append(children, item)
		}
	}
	for _, item := range children {
		if child, ok := item.(map[string]any); ok && workflowResultUserReply(child) {
			return true
		}
	}
	return false
}

// resumeWorkflowUserReply records the replies the caller presented and loads
// the run's pending reply into this call. It reports whether one is pending.
func resumeWorkflowUserReply(streams IO, f *facade.Facade, root, runID string) (bool, error) {
	if err := presentWorkflowUserReplies(streams, root); err != nil {
		return false, err
	}
	reply, err := pendingWorkflowUserReply(f, root, runID)
	if err != nil || reply == nil || streams.userReply == nil {
		return false, err
	}
	*streams.userReply = *reply
	return true, nil
}
