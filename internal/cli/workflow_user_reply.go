package cli

import (
	"cmp"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"formal-gates/internal/app"
	"formal-gates/internal/coordination"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
)

// workflowUserReply is the user's own answer to a native form. Native answers
// are saved with their run before the decision is submitted. A note is returned
// until the main conversation has shown it and a choice until one reply has
// told it, so an interrupted call delivers them again. The engine decision
// record owns what was accepted for a decision; an answer to a worker's
// question is saved once it is queued for that worker.
type workflowUserReply struct {
	RunID       string `json:"runId"`
	RequestID   string `json:"requestId"`
	Revision    uint64 `json:"revision"`
	EventID     string `json:"eventId,omitempty"`
	Action      string `json:"action,omitempty"`
	GroupDigest string `json:"groupDigest,omitempty"`
	Choice      string `json:"choice"`
	Decision    string `json:"decision,omitempty"`
	Reason      string `json:"reason"`
	// Answer states the user's choices in the form's own words. An answer to a
	// worker's question leaves out the question itself.
	Answer   string                `json:"answer,omitempty"`
	Content  string                `json:"content,omitempty"`
	Accepted bool                  `json:"accepted"`
	Control  *workflowControlReply `json:"control,omitempty"`

	SubmissionError string `json:"submissionError,omitempty"`
	// WorkerSession is the conversation that answered a worker's question. A
	// decision's session comes from its engine record instead.
	WorkerSession string `json:"workerSession,omitempty"`
	session       string
	presented     bool
}

type workflowControlReply struct {
	Session           string `json:"session"`
	CandidateRun      string `json:"candidateRun"`
	CandidateIndex    int    `json:"candidateIndex"`
	CandidateDigest   string `json:"candidateDigest"`
	OriginalCandidate int    `json:"originalCandidate,omitempty"`
}

const (
	workflowRepliesPayload          = "native-replies"
	workflowPresentedRepliesPayload = "native-replies-presented"
)

func workflowNativeReplyDirectory(root, runID, kind string) string {
	return filepath.Join(root, app.EngineNamespace, runID, "native", kind)
}

func workflowReplyRequest(candidate app.ControlCandidate) string {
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
func captureWorkflowUserReply(streams IO, candidate app.ControlCandidate, reply workflowUserReply, preview ...*app.ControlCandidate) error {
	if streams.userReply == nil {
		return nil
	}
	reply.RunID, reply.Revision = candidate.Run.RunID, candidate.Run.Revision
	if reply.Action == "cancel" || reply.Action == "decline" || streams.reopened {
		reply.GroupDigest = streams.groupDigest
	}
	if reply.RequestID == "" {
		reply.RequestID = workflowReplyRequest(candidate)
	}
	*streams.userReply = reply
	root := candidate.Root
	if root == "" {
		root = streams.replyRoot
	}
	directTerminal := (reply.Accepted || reply.GroupDigest != "") && interactiveTerminal(streams)
	if streams.nativeForm == nil && !directTerminal || root == "" || reply.RunID == "" || reply.RequestID == "" || reply.Choice == "" && reply.Action == "" && reply.Content == "" {
		return nil
	}
	session, err := workflowNativeSession(streams)
	if !directTerminal && (err != nil || session == "") {
		return err
	}
	if reply.Control != nil {
		original := candidate.ForPersistence()
		original.Confirmation = ""
		archiveRun := original.Run.MasterRunID
		if archiveRun == "" {
			archiveRun = original.Run.RunID
		}
		directory := workflowPayloadDirectory(root, archiveRun, "control")
		if len(preview) != 0 && preview[0] != nil {
			displayed := preview[0].ForPersistence()
			displayed.Confirmation = ""
			position, err := app.SaveOriginalControlCandidate(directory, displayed)
			if err != nil {
				return err
			}
			reply.Control.OriginalCandidate = position
		}
		position, err := app.SaveOriginalControlCandidate(directory, original)
		if err != nil {
			return err
		}
		digest, err := reply.Control.candidateDigest(original)
		if err != nil {
			return err
		}
		reply.Control.Session, reply.Control.CandidateRun = session, archiveRun
		reply.Control.CandidateIndex, reply.Control.CandidateDigest = position, digest
	}
	if _, err := saveWorkflowUserReply(root, reply); err != nil {
		return fmt.Errorf("无法保存原生回复，决定尚未提交：%w", err)
	}
	if inline := streams.inlineConfirmation; inline != nil && inline.callback != nil &&
		inline.callback.run.id == reply.RunID && reply.hasPendingControl() {
		inline.callback.stored.Store(true)
	}
	return nil
}

// saveWorkflowWorkerReply saves the user's answer to a worker's question. The
// main conversation receives what the user wrote with every other native reply,
// and every answer once the run completes.
func saveWorkflowWorkerReply(streams IO, root string, run app.Run, form *harness.Form) error {
	if form.Action != "accept" {
		return nil
	}
	session, err := workflowNativeSession(streams)
	if err != nil {
		return err
	}
	answers, written := workflowFieldAnswers(form, "")
	if len(answers) == 0 {
		return nil
	}
	reply := workflowUserReply{
		RunID: run.RunID, RequestID: filepath.Base(form.RequestMaterial), Revision: run.Revision,
		Answer: strings.Join(answers, "；"), Action: form.Action, Content: string(form.Content), Accepted: true, WorkerSession: session,
	}
	if written {
		reply.Reason = workflowFormHeading(form) + "\n" + strings.Join(answers, "\n")
	}
	_, err = saveWorkflowUserReply(root, reply)
	return err
}

// workflowFormAnswer states what the user answered in the form's own words. A
// decision's note is left out: it travels as the reason.
func workflowFormAnswer(form *harness.Form, note string) string {
	if form.IsConfirmation() {
		choice := map[string]string{"accept": "同意", "decline": "不同意"}[form.Action]
		if choice == "" {
			return ""
		}
		return workflowFormHeading(form) + "\n" + choice
	}
	answers, _ := workflowFieldAnswers(form, note)
	if answers == nil {
		return ""
	}
	return strings.Join(append([]string{workflowFormHeading(form)}, answers...), "\n")
}

// workflowFieldAnswers lists the user's answer to each field but the note by the
// field's title, and whether any of it was written instead of chosen. An
// unanswered field keeps the default the user was shown.
func workflowFieldAnswers(form *harness.Form, note string) (lines []string, written bool) {
	var answers map[string]any
	if workflowFormHostAction(form) != "accept" || json.Unmarshal(workflowFormValues(form), &answers) != nil {
		return nil, false
	}
	for _, key := range workflowFormOrder(form) {
		field := form.RequestedSchema["properties"].(map[string]any)[key].(map[string]any)
		value, answered := answers[key]
		if !answered {
			value = field["default"]
		}
		if key == note || value == nil || value == "" {
			continue
		}
		text, entered := workflowAnswerLabel(field, value)
		written = written || entered
		if title, _ := field["title"].(string); title != "" && title != key {
			text = title + "：" + text
		}
		lines = append(lines, text)
	}
	return lines, written
}

// workflowWorkerAnswers lists what the user answered to the workers of a run
// and its slices.
func workflowWorkerAnswers(root string, run app.Run) ([]string, error) {
	var answers []string
	for _, id := range slices.Concat([]string{run.RunID}, run.ReplacedChildRunIDs, slices.Sorted(maps.Values(run.SliceChildren))) {
		replies, err := readPendingWorkflowUserReplies(root, id, false)
		if err != nil {
			return nil, err
		}
		for _, reply := range replies {
			if reply.WorkerSession != "" && reply.Answer != "" {
				answers = append(answers, reply.Answer)
			}
		}
	}
	return answers, nil
}

func workflowAnswerLabel(field map[string]any, value any) (text string, written bool) {
	for _, option := range harness.FormOptions(field) {
		choice := option.(map[string]any)
		if choice["value"] == value {
			return fmt.Sprint(choice["label"]), false
		}
	}
	switch value {
	case true:
		return "已勾选", false
	case false:
		return "未勾选", false
	}
	return fmt.Sprint(value), true
}

func workflowControlReplyDigest(candidate app.ControlCandidate) (string, error) {
	candidate = candidate.ForPersistence()
	candidate.Confirmation = ""
	body, err := json.Marshal(candidate)
	return definition.Digest(body), err
}

func (reply workflowControlReply) candidateDigest(candidate app.ControlCandidate) (string, error) {
	digest, err := workflowControlReplyDigest(candidate)
	if err != nil || reply.OriginalCandidate == 0 {
		return digest, err
	}
	return definition.Digest(fmt.Appendf(nil, "%s:%d", digest, reply.OriginalCandidate)), nil
}

func (reply workflowControlReply) candidateAt(root string, position int) (candidate app.ControlCandidate, err error) {
	path, _, err := selectOriginalPayload(workflowPayloadDirectory(root, reply.CandidateRun, "control"), position, io.Discard)
	if err != nil {
		return candidate, err
	}
	err = readJSONFileInto(path, &candidate)
	return candidate, err
}

func workflowFormReplyContent(form *harness.Form) json.RawMessage {
	if len(form.RawContent) != 0 {
		return form.RawContent
	}
	if len(form.UnacceptedContent) != 0 {
		return form.UnacceptedContent
	}
	return form.Content
}

// workflowFormValues is what the form received by field, accepted or not.
func workflowFormValues(form *harness.Form) json.RawMessage {
	if len(form.UnacceptedContent) != 0 {
		return form.UnacceptedContent
	}
	return form.Content
}

func workflowFormHostAction(form *harness.Form) string {
	if form.HostAction != "" {
		return form.HostAction
	}
	return form.Action
}

func captureWorkflowFormResponse(streams IO, candidate app.ControlCandidate, form *harness.Form, responseErr error) error {
	content := workflowFormValues(form)
	action := workflowFormHostAction(form)
	completed := action == "accept" || action == "cancel" || action == "decline"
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
	// A confirmation exposes a choice only after its original action is validated.
	if form.IsConfirmation() {
		answer.Choice = form.Action
	}
	if !completed {
		action = ""
	}
	reply := workflowUserReply{Choice: answer.Choice, Reason: answer.Reason, Content: string(workflowFormReplyContent(form)), Action: action}
	reply.Answer = workflowFormAnswer(form, "reason")
	reply.recordInvalidInput(responseErr)
	if candidate.AcceptsNativeControlReply() && form.IsConfirmation() && form.Action == "accept" && len(form.Content) != 0 && len(form.UnacceptedContent) == 0 {
		reply.Control = &workflowControlReply{}
	}
	return captureWorkflowUserReply(streams, candidate, reply)
}

// recordWorkflowUserReply marks this call's answer as accepted by candidate.
func recordWorkflowUserReply(streams IO, candidate app.ControlCandidate, choice, reason string) {
	reply := streams.userReply
	if reply == nil {
		return
	}
	if !reply.matchesRequest(candidate) || reply.Choice != choice || reply.Reason != reason {
		*reply = workflowUserReply{RunID: candidate.Run.RunID, RequestID: workflowReplyRequest(candidate), Revision: candidate.Run.Revision, Choice: choice, Reason: reason}
	}
	reply.EventID, reply.Accepted = string(candidate.Event.ID), true
	recordWorkflowInlineAdmission(streams, candidate.Run.RunID)
	for _, decision := range candidate.Event.ControlDecisions() {
		if string(decision.Request) == reply.RequestID {
			reply.Decision = string(decision.Choice)
			return
		}
	}
	if candidate.Event.Request.AdoptsQAArtifactRepair() {
		reply.Decision = "approve"
	} else if candidate.CorrectsFinding() {
		reply.Decision = string(candidate.Event.Request.Options[0].ID)
	} else if candidate.Event.Request != nil && candidate.Event.Request.Adoption != nil {
		reply.Decision = "proceed"
	}
}

func recordWorkflowInlineAdmission(streams IO, runID string) {
	if inline := streams.inlineConfirmation; inline != nil && inline.callback != nil &&
		inline.callback.run.id == runID && !inline.awaitingReceipt() {
		inline.callback.accepted.Store(true)
	}
}

func (reply workflowUserReply) matchesRequest(candidate app.ControlCandidate) bool {
	return reply.RequestID == workflowReplyRequest(candidate) || slices.ContainsFunc(candidate.Event.ControlDecisions(), func(decision workflow.DecidePayload) bool {
		return string(decision.Request) == reply.RequestID
	})
}

func (reply workflowUserReply) closedGroup() bool {
	return !reply.Accepted && reply.GroupDigest != "" && (reply.Action == "cancel" || reply.Action == "decline")
}

func (reply *workflowUserReply) hasPendingControl() bool {
	return reply != nil && reply.Control != nil && !reply.Accepted && reply.SubmissionError == ""
}

func (reply *workflowUserReply) recordInvalidInput(err error) {
	var invalid *harness.FormReplyRequired
	if reply.Action == "accept" && errors.As(err, &invalid) {
		reply.SubmissionError = invalid.Error()
	}
}

// Invalid input leaves the original question open. Delivery alone never
// holds up another interaction or authorizes a saved answer.
func resumeWorkflowSubmission(streams IO, f *app.Application) (bool, bool, error) {
	pending, err := pendingWorkflowUserReply(f, f.Root(), f.RunID())
	if err != nil || !pending.hasPendingControl() {
		return false, false, err
	}
	session, err := workflowNativeSession(streams)
	if err != nil || !streams.feedbackInChat() || session != pending.Control.Session {
		return true, false, err
	}
	candidate, err := pending.Control.candidateAt(f.Root(), pending.Control.CandidateIndex)
	if err != nil {
		return true, false, err
	}
	streams.userReply = pending
	_, _, err = submitWorkflowNativeControlReply(streams, f, candidate)
	return true, err == nil, err
}

// The run refuses an answer whose displayed content no longer holds. The saved
// answer is then kept for delivery and never submitted again, so the current
// question can open.
func recordRejectedWorkflowReply(streams IO, candidate app.ControlCandidate, err error) error {
	reply := streams.userReply
	var rejection *workflow.RejectedError
	if !reply.hasPendingControl() || !errors.As(err, &rejection) {
		return err
	}
	rejected := *reply
	rejected.SubmissionError = rejection.Error()
	if _, writeErr := saveWorkflowUserReply(candidate.Root, rejected); writeErr != nil {
		return errors.Join(err, writeErr)
	}
	if inline := streams.inlineConfirmation; inline != nil && inline.callback != nil {
		inline.callback.stored.Store(false)
	}
	*reply = rejected
	return err
}

func workflowNativeSession(streams IO) (string, error) {
	caller, err := workflowCaller(streams)
	session := caller.Session
	if session == "" && streams.nativeSource != nil {
		session = streams.nativeSource.Session
	}
	if session == "" && streams.owner != nil {
		session = streams.owner.Session
	}
	return session, err
}

// workflowNativeUserInput is the native answer recorded with the engine Decide.
func workflowNativeUserInput(streams IO) (*workflow.ControlUserInput, error) {
	reply := streams.userReply
	if !streams.feedbackInChat() || reply == nil || reply.Choice == "" {
		return nil, nil
	}
	session, err := workflowNativeSession(streams)
	if err != nil || session == "" {
		return nil, err
	}
	return &workflow.ControlUserInput{Session: session, Choice: reply.Choice, Text: reply.Reason, Action: reply.Action}, nil
}

// workflowReplySource identifies a reply independently of its later acceptance.
func workflowReplySource(reply workflowUserReply) map[string]string {
	reply.EventID, reply.Decision, reply.Accepted = "", "", false
	reply.SubmissionError = ""
	body, _ := json.Marshal(reply)
	return map[string]string{"kind": "native-reply", "runId": reply.RunID, "requestId": reply.RequestID, "replyDigest": definition.Digest(body)}
}

func workflowReplyDigest(source map[string]string) string {
	digest, ok := strings.CutPrefix(source["replyDigest"], "sha256:")
	if !ok || len(digest) != 64 {
		return ""
	}
	if _, err := hex.DecodeString(digest); err != nil {
		return ""
	}
	return digest
}

func workflowReplyFileDigest(path string) string {
	name := filepath.Base(path)
	digest := name[strings.LastIndexByte(name, '-')+1:]
	if len(digest) != 64 {
		return ""
	}
	return digest
}

func saveWorkflowUserReply(root string, reply workflowUserReply) (string, error) {
	digest := workflowReplyDigest(workflowReplySource(reply))
	directory := workflowNativeReplyDirectory(root, reply.RunID, workflowRepliesPayload)
	unlock, err := coordination.AcquireRunWaiting(root, reply.RunID)
	if err != nil {
		return "", err
	}
	defer unlock()
	if err := os.MkdirAll(directory, 0700); err != nil {
		return "", err
	}
	paths, err := app.OriginalPayloadPaths(directory)
	if err != nil {
		return "", err
	}
	var path string
	for i, existing := range paths {
		if workflowReplyFileDigest(existing) == digest {
			if reply.GroupDigest != "" && i != len(paths)-1 {
				continue
			}
			if reply.SubmissionError == "" {
				return existing, nil
			}
			path = existing
			break
		}
	}
	body, err := json.Marshal(reply)
	if err != nil {
		return "", err
	}
	exclusive := path == ""
	if exclusive {
		path = filepath.Join(directory, fmt.Sprintf("payload-%09d-%s", len(paths)+1, digest))
	}
	return path, app.WriteOriginalPayload(path, body, exclusive)
}

func acknowledgeWorkflowReply(streams IO, f *app.Application, digest string) error {
	root, runID := f.Root(), f.RunID()
	replies, err := pendingWorkflowUserReplies(f, root, runID)
	if err != nil {
		return err
	}
	for _, reply := range replies {
		source := workflowReplySource(reply)
		if source["replyDigest"] != digest {
			continue
		}
		run, err := f.Show()
		if err != nil {
			return err
		}
		if workflowFinished(run.Status) {
			session, err := streams.terminalReplySession()
			if err != nil || !reply.acceptedFor(streams, session) {
				return err
			}
		}
		return recordWorkflowReplyDelivery(root, source)
	}
	return nil
}

// recordToldWorkflowReplies settles the choices a printed reply has told. A
// note stays open until the conversation has shown it.
func recordToldWorkflowReplies(root string, value workflowConsumption) error {
	for _, reply := range value.replies() {
		if !reply.hasPendingControl() && reply.deliveryText() == "" {
			if err := recordWorkflowReplyDelivery(root, workflowReplySource(reply)); err != nil {
				return err
			}
		}
	}
	for _, child := range value.Children {
		if err := recordToldWorkflowReplies(root, child); err != nil {
			return err
		}
	}
	return nil
}

func recordWorkflowReplyDelivery(root string, source map[string]string) error {
	directory := workflowNativeReplyDirectory(root, source["runId"], workflowPresentedRepliesPayload)
	if err := os.MkdirAll(directory, 0700); err != nil {
		return err
	}
	path := filepath.Join(directory, "payload-"+workflowReplyDigest(source))
	if err := app.WriteOriginalPayload(path, []byte(workflowFeedbackSourceKey(source)), true); err != nil && !os.IsExist(err) {
		return err
	}
	return nil
}

func readPendingWorkflowUserReplies(root, runID string, terminal bool) ([]workflowUserReply, error) {
	saved, err := app.OriginalPayloadPaths(workflowNativeReplyDirectory(root, runID, workflowRepliesPayload))
	if err != nil || len(saved) == 0 {
		return nil, err
	}
	presented, err := app.OriginalPayloadPaths(workflowNativeReplyDirectory(root, runID, workflowPresentedRepliesPayload))
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(presented))
	for _, path := range presented {
		seen[workflowReplyFileDigest(path)] = true
	}
	replies := make([]workflowUserReply, 0, len(saved))
	for _, path := range saved {
		digest := workflowReplyFileDigest(path)
		if digest == "" || terminal && seen[digest] {
			continue
		}
		var reply workflowUserReply
		if err := readJSONFileInto(path, &reply); err != nil {
			return nil, err
		}
		reply.presented = seen[digest]
		replies = append(replies, reply)
	}
	return replies, nil
}

func qualifyWorkflowUserReplies(f *app.Application, saved []workflowUserReply) ([]workflowUserReply, error) {
	if len(saved) == 0 {
		return nil, nil
	}
	requests := make([]string, 0, len(saved))
	for _, reply := range saved {
		requests = append(requests, reply.RequestID)
	}
	resolved, err := f.ResolvedControls(requests)
	if err != nil {
		return nil, err
	}
	var replies []workflowUserReply
	for _, reply := range saved {
		control, settled := resolved[reply.RequestID]
		if settled {
			reply.matchAcceptance(control)
		}
		// Without a note, only an accepted choice still has something to tell.
		if (settled || reply.Accepted || reply.closedGroup()) && reply.deliveryText() == "" && (!reply.Accepted || reply.choiceText() == "") {
			continue
		}
		// Delivery does not settle a decision awaiting submission.
		if reply.presented && !reply.hasPendingControl() {
			continue
		}
		replies = append(replies, reply)
	}
	return replies, nil
}

func (reply *workflowUserReply) matchAcceptance(control app.ResolvedControl) {
	if reply.SubmissionError != "" {
		return
	}
	if control.Invalidation && reply.Choice == "accept" {
		reply.EventID, reply.Accepted = reply.RequestID, true
		return
	}
	decision := control.Decision
	input := decision.UserInput
	if input != nil && input.Choice == reply.Choice && input.Text == reply.Reason &&
		(input.ContentDigest == definition.Digest([]byte(reply.Content)) || reply.Control == nil && input.ContentDigest == "") &&
		(reply.Control == nil || input.Session == reply.Control.Session && input.Action == reply.Action) {
		reply.EventID, reply.Decision, reply.Accepted = decision.EventID, string(decision.Choice), true
		reply.session = input.Session
	}
}

func (reply workflowUserReply) acceptedIn(session string) bool {
	return reply.Accepted && session != "" && cmp.Or(reply.session, reply.WorkerSession) == session
}

func (streams IO) terminalReplySession() (string, error) {
	if streams.nativeTool == "" {
		return "", nil
	}
	return workflowNativeSession(streams)
}

func (reply workflowUserReply) acceptedFor(streams IO, session string) bool {
	if streams.nativeTool == "" {
		return reply.Accepted
	}
	return reply.acceptedIn(session)
}

// pendingWorkflowUserReplies reads originals awaiting submission or delivery.
func pendingWorkflowUserReplies(f *app.Application, root, runID string) ([]workflowUserReply, error) {
	saved, err := readPendingWorkflowUserReplies(root, runID, false)
	if err != nil {
		return nil, err
	}
	return qualifyWorkflowUserReplies(f, saved)
}

func pendingWorkflowUserReply(f *app.Application, root, runID string) (*workflowUserReply, error) {
	replies, err := pendingWorkflowUserReplies(f, root, runID)
	if err != nil || len(replies) == 0 {
		return nil, err
	}
	for _, reply := range replies {
		if reply.hasPendingControl() {
			return &reply, nil
		}
	}
	return &replies[0], nil
}

// collectWorkflowUserReplies reads original saved replies for delivery.
// userReply is the first reply; userReplies contains only additional replies.
func collectWorkflowUserReplies(value *workflowConsumption, streams IO, f *app.Application, root, runID string) error {
	var replies []workflowUserReply
	var err error
	terminal := workflowFinished(value.Run.Status)
	if root != "" {
		saved, err := readPendingWorkflowUserReplies(root, runID, terminal)
		if err != nil {
			return err
		}
		// The last slice completion can return its parent's response.
		if len(saved) != 0 && (f == nil || f.RunID() != runID) {
			f, err = streams.Application.Open(root, runID)
			if err != nil {
				return err
			}
		}
		replies, err = qualifyWorkflowUserReplies(f, saved)
		if err != nil {
			return err
		}
	}
	session := ""
	if terminal {
		session, err = streams.terminalReplySession()
		if err != nil {
			return err
		}
	}
	for _, reply := range replies {
		if terminal && !reply.acceptedFor(streams, session) {
			continue
		}
		value.appendUserReply(reply)
	}
	if reply := streams.userReply; reply != nil && reply.RunID == runID && (!terminal || reply.Accepted) {
		value.appendUserReply(*reply)
	}
	return nil
}

func (value *workflowConsumption) appendUserReply(reply workflowUserReply) {
	source := workflowReplySource(reply)
	if slices.ContainsFunc(value.FeedbackSources, func(existing map[string]string) bool { return maps.Equal(existing, source) }) {
		return
	}
	value.FeedbackSources = append(value.FeedbackSources, source)
	if value.UserReply == nil {
		value.UserReply = &reply
	} else {
		value.UserReplies = append(value.UserReplies, reply)
	}
	if text := reply.deliveryText(); text != "" {
		item := (app.Run{RunID: reply.RunID}).ReplyDelivery(source["replyDigest"])
		value.Work = append(value.Work, workflowShowText(item, text))
	}
}

func (reply workflowUserReply) deliveryText() string {
	if reply.hasPendingControl() || reply.SubmissionError != "" {
		return ""
	}
	return reply.Reason
}

// collectReplacedChildReplies adds only previously accepted replies from former
// members, without reopening them as controls.
func collectReplacedChildReplies(value *workflowConsumption, streams IO, root string) error {
	ids := value.Run.ReplacedChildRunIDs
	if len(ids) == 0 {
		return nil
	}
	session, err := streams.terminalReplySession()
	if err != nil || streams.nativeTool != "" && session == "" {
		return err
	}
	for _, id := range ids {
		saved, err := readPendingWorkflowUserReplies(root, id, true)
		if err != nil {
			return err
		}
		if len(saved) == 0 {
			continue
		}
		owner, err := streams.Application.Open(root, id)
		if err != nil {
			return err
		}
		replies, err := qualifyWorkflowUserReplies(owner, saved)
		if err != nil {
			return err
		}
		child := workflowConsumption{}
		for _, reply := range replies {
			if reply.acceptedFor(streams, session) {
				child.appendUserReply(reply)
			}
		}
		if child.UserReply != nil {
			run, err := owner.Show()
			if err != nil {
				return err
			}
			child.Run = app.Run{RunID: run.RunID, MasterRunID: run.MasterRunID, Status: run.Status, Revision: run.Revision}
			child.Boundary = run.Status
			value.Children[id] = child
		}
	}
	return nil
}

// choiceText tells the conversation what the user decided. A worker receives
// the answers to its own questions.
func (reply workflowUserReply) choiceText() string {
	if reply.Answer == "" || reply.WorkerSession != "" {
		return ""
	}
	return "用户在表单中的回答：\n" + reply.Answer
}

// text tells everything the user answered, including a decision that was not
// accepted.
func (reply workflowUserReply) text() string {
	text := reply.choiceText()
	if reply.Reason == "" {
		return text
	}
	return strings.TrimPrefix(text+"\n附言："+reply.Reason, "\n")
}

// resumeWorkflowUserReply reports a reply the conversation has yet to receive.
// Only an answer awaiting submission becomes this call's own answer; any other
// leaves its question open to be asked again.
func resumeWorkflowUserReply(streams IO, f *app.Application, root, runID string) (bool, error) {
	reply, err := pendingWorkflowUserReply(f, root, runID)
	if err != nil || reply == nil || streams.userReply == nil {
		return false, err
	}
	*streams.userReply = workflowUserReply{}
	if reply.hasPendingControl() {
		*streams.userReply = *reply
	}
	return true, nil
}
