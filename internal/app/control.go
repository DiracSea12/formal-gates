package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"

	"formal-gates/internal/atomicfile"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/requirement"
	"formal-gates/internal/settings"
)

// ControlInput contains choices and new semantic content. All positions are
// one-based in the current Show projection.
// It carries no event identity, freshness token, original digest or work binding.
type ControlInput struct {
	// UserInput comes only from the current native interaction owner.
	UserInput *workflow.ControlUserInput `json:"-"`

	ReviewVerification *ReviewVerificationInput `json:"reviewVerification,omitempty"`
	Adjudication       *AdjudicationControl     `json:"adjudication,omitempty"`
	Node               int                      `json:"node,omitempty"`
	Request            workflow.ControlKind     `json:"request,omitempty"`
	Ask                int                      `json:"ask,omitempty"`
	Choice             string                   `json:"choice,omitempty"`
	Reason             string                   `json:"reason,omitempty"`
	Review             int                      `json:"review,omitempty"`
	Candidate          int                      `json:"candidate,omitempty"`
	Finding            int                      `json:"finding,omitempty"`
	Severity           string                   `json:"severity,omitempty"`
	SeverityRationale  string                   `json:"severityRationale,omitempty"`
	Invalidity         string                   `json:"invalidity,omitempty"`
	Requirement        *RequirementChangeInput  `json:"requirement,omitempty"`
	Validation         *ValidationControlInput  `json:"validation,omitempty"`
}

// ReviewVerificationInput binds evidence to one original result.
type ReviewVerificationInput struct {
	Digest        string                               `json:"digest"`
	Verification  []string                             `json:"verification"`
	Findings      []workflow.ReviewFindingVerification `json:"findings"`
	InvalidReason string                               `json:"invalidReason,omitempty"`
}

// AdjudicationControl carries only the main agent's verified judgments, in the
// order of the displayed findings; the program supplies every original binding.
type AdjudicationControl struct {
	Findings []workflow.FindingJudgment `json:"findings"`
}

type WorkChoice struct {
	Disposition string `json:"disposition"`
	Reason      string `json:"reason"`
}

type ChildChoice struct {
	Work      []WorkChoice `json:"work"`
	Receipt   string       `json:"receipt,omitempty"`
	Candidate string       `json:"candidate,omitempty"`
	Route     string       `json:"route"`
	Reason    string       `json:"reason"`
}
type RequirementChangeInput struct {
	Classification string                     `json:"classification"`
	Redo           []string                   `json:"redo,omitempty"`
	Impact         workflow.RequirementImpact `json:"impact"`
	Work           []WorkChoice               `json:"work"`
	Children       []ChildChoice              `json:"children,omitempty"`
	// Revisions answer the pending REVISE item, which derives the meaning.
	Revisions []RevisionStatement `json:"revisions,omitempty"`
}
type ValidationControlInput struct {
	Kind            string        `json:"kind,omitempty"`
	Mode            qa.ReviewKind `json:"mode,omitempty"`
	Category        string        `json:"category,omitempty"`
	Target          int           `json:"target,omitempty"`
	Cases           []int         `json:"cases,omitempty"`
	Obligations     []string      `json:"obligations,omitempty"`
	TargetPositions []int         `json:"targetPositions,omitempty"`
	Remedies        []string      `json:"remedies,omitempty"`
}

// ControlCandidate is a read-only, complete confirmation object. Saving it
// neither records a decision nor authorizes a request. Submit retains the core's
// exact replay, freshness and typed authorization checks.
type ControlCandidate struct {
	nativeInput     *workflow.ControlUserInput
	SuggestedChange string                            `json:"suggestedChange,omitempty"`
	ReviewDelta     []MaterialDelta                   `json:"reviewDelta,omitempty"`
	Continuation    *workflow.NodeContinuationPreview `json:"continuation,omitempty"`
	Root            string                            `json:"root"`
	Input           ControlInput                      `json:"input"`
	Event           workflow.Event                    `json:"event"`
	Run             Run                               `json:"run"`
	Intake          *IntakePreview                    `json:"intake,omitempty"`
	Reset           *workflow.ResetPreview            `json:"reset,omitempty"`
	// Confirmation is the channel that confirmed this candidate; the caller
	// stamps it after loading, so a saved candidate file cannot claim it.
	Confirmation string `json:"confirmation,omitempty"`
}

// ForPersistence keeps the original control and the run facts used to show,
// rebind, and accept it. The current progress view is projected from state.
func (candidate ControlCandidate) ForPersistence() ControlCandidate {
	run := candidate.Run
	candidate.Run = Run{
		RunID:                     run.RunID,
		Revision:                  run.Revision,
		Status:                    run.Status,
		MasterRunID:               run.MasterRunID,
		Configuration:             run.Configuration,
		PromotedSnapshot:          run.PromotedSnapshot,
		IntakeConfirmationReceipt: run.IntakeConfirmationReceipt,
		PendingRequirementAsk:     run.PendingRequirementAsk,
		PendingAsks:               run.PendingAsks,
		ReviewCorrections:         run.ReviewCorrections,
		Review: ReviewFace{
			Actions:             run.Review.Actions,
			ReadinessProposal:   run.Review.ReadinessProposal,
			RequirementRevision: run.Review.RequirementRevision,
			PlanProposal:        run.Review.PlanProposal,
			PlanRevision:        run.Review.PlanRevision,
			PlanNotice:          run.Review.PlanNotice,
		},
		BusinessNodes:    run.BusinessNodes,
		FlowNodes:        run.FlowNodes,
		DispatchBindings: run.DispatchBindings,
		RecoveryRecords:  run.RecoveryRecords,
		Attempts:         run.Attempts,
		EndedAttempts:    run.EndedAttempts,
		DutyNames:        run.DutyNames,
	}
	if validation := run.Validation; validation != nil {
		candidate.Run.Validation = &workflow.Validation{
			Document: validation.Document,
			Findings: validation.Findings,
			Problems: validation.Problems,
		}
	}
	return candidate
}

func controlDigest(value any) string {
	data, _ := json.Marshal(value)
	return definition.Digest(data)
}

func position[T any](values []T, n int, label string) (T, error) {
	if n < 1 || n > len(values) {
		var zero T
		return zero, controlPositionError(label, n, len(values))
	}
	return values[n-1], nil
}

func controlPositionError(label string, selected, count int) error {
	if label == "Ask" {
		label = "待决定事项"
	}
	if count == 0 {
		return fmt.Errorf("当前没有可选择的%s，原流程未改变。请先调用 workflow next 查看当前进度；若要发起需求修订，请带 --request REQUEST_REQUIREMENT_CHANGE 准备修订候选", label)
	}
	if selected < 1 {
		return fmt.Errorf("尚未指定%s序号，当前有 %d 项可选。请先调用 workflow next 读取当前清单，再携带清单中的原序号提交", label, count)
	}
	return fmt.Errorf("所选%s序号 %d 不在当前清单中（共 %d 项），可能仍在使用已处理的待办序号。请重新调用 workflow next，按当前清单中的原序号提交", label, selected, count)
}
func selectStrings(values []string, positions []int, label string) ([]string, error) {
	out := make([]string, len(positions))
	for i, n := range positions {
		value, err := position(values, n, label)
		if err != nil {
			return nil, err
		}
		out[i] = value
	}
	return out, nil
}

func (f *Application) PrepareControl(input ControlInput) (ControlCandidate, error) {
	return f.prepareControlSelection(input, false)
}

type RequirementEvidenceUnavailable struct {
	Run       Run
	Confirmed IntakePreview
}

func (missing *RequirementEvidenceUnavailable) Error() string {
	return fmt.Sprintf("original complete requirement evidence is unavailable for %s", missing.Run.PendingRequirementAsk.RequestID)
}

// PendingRequirementPreview reads original evidence or exactly bound workspace
// materials without accepting a requirement change.
func (f *Application) PendingRequirementPreview() (ControlCandidate, error) {
	run, err := f.Show()
	if err != nil {
		return ControlCandidate{}, err
	}
	pending := run.PendingRequirementAsk
	if pending == nil || pending.Package == nil {
		return ControlCandidate{}, fmt.Errorf("there is no pending complete requirement package")
	}
	candidates, err := f.originalControlCandidates(run, func(candidate ControlCandidate) bool {
		return candidate.Intake != nil && answersPendingRequirementAsk(candidate, pending)
	}, true)
	if err != nil {
		return ControlCandidate{}, err
	}
	if len(candidates) != 0 {
		return candidates[0], nil
	}
	if pending.Package.Intake != nil {
		snapshot, err := f.engine.Load()
		if err != nil {
			return ControlCandidate{}, err
		}
		files, err := f.runIntakeFiles(snapshot.State)
		if err != nil {
			return ControlCandidate{}, err
		}
		intake, err := files.capture(f.root, pending.Package.Intake)
		if err == nil && validateIntakeEvidence(intake, *pending.Package.Intake) == nil {
			if changes, err := f.requirementControlDelta(intake, pending.Package, run); err == nil {
				return ControlCandidate{Root: f.root, Run: run, Intake: &intake, ReviewDelta: changes}, nil
			}
		}
	}
	confirmed, err := f.confirmedIntake(run)
	if err != nil {
		return ControlCandidate{}, err
	}
	return ControlCandidate{}, &RequirementEvidenceUnavailable{Run: run, Confirmed: confirmed}
}

func (f *Application) originalControlCandidates(run Run, matches func(ControlCandidate) bool, accepted bool) ([]ControlCandidate, error) {
	paths, err := OriginalPayloadPaths(f.controlPayloadDirectory(run))
	if err != nil {
		return nil, err
	}
	var candidates []ControlCandidate
	for _, path := range paths {
		body, err := atomicfile.ReadFile(path)
		if err != nil {
			return nil, err
		}
		var candidate ControlCandidate
		if err := json.Unmarshal(body, &candidate); err != nil {
			return nil, err
		}
		if candidate.Run.RunID != run.RunID || !matches(candidate) {
			continue
		}
		recorded := false
		if candidate.Event.ID != "" {
			_, recorded, err = f.recordedEvent(candidate.Event)
			if err != nil {
				return nil, err
			}
		}
		if recorded == accepted {
			candidate.Run = run
			candidates = append(candidates, candidate)
		}
	}
	return candidates, nil
}

// revisionLike writes revision in the form of reference, which a run records
// with or without the sha256: prefix.
func revisionLike(reference, revision string) string {
	if strings.HasPrefix(reference, "sha256:") {
		return "sha256:" + revision
	}
	return revision
}

// answersPendingRequirementAsk reports whether candidate is the requirement
// change request the pending ask names, carrying the same package.
func answersPendingRequirementAsk(candidate ControlCandidate, pending *PendingAskFace) bool {
	request := candidate.Event.Request
	return pending != nil && request != nil && request.Control == workflow.ControlRequestRequirementChange &&
		(string(candidate.Event.ID) == pending.RequestID || string(request.Request) == pending.RequestID) &&
		controlDigest(request.Package) == controlDigest(pending.Package)
}

func (f *Application) controlPayloadDirectory(run Run) string {
	directory := f.stateDir
	if run.MasterRunID != "" {
		directory = filepath.Join(f.root, EngineNamespace, run.MasterRunID)
	}
	return filepath.Join(directory, "payloads", "control")
}

func (f *Application) retainRequirementControlEvidence(candidate ControlCandidate) error {
	candidate.Confirmation = ""
	candidate.Input.UserInput = nil
	if candidate.Event.Request != nil && candidate.Event.Request.Adoption != nil {
		request, adoption := *candidate.Event.Request, *candidate.Event.Request.Adoption
		adoption.UserInput = nil
		request.Adoption = &adoption
		candidate.Event.Request = &request
	}
	return f.SaveWorkCandidate(candidate)
}

func (f *Application) SaveWorkCandidate(candidate ControlCandidate) error {
	return f.admission.write(func() error {
		_, err := SaveOriginalControlCandidate(f.controlPayloadDirectory(candidate.Run), candidate)
		return err
	})
}

func (f *Application) requirementControlDelta(intake IntakePreview, pkg *workflow.RequirementDecisionPackage, run Run) ([]MaterialDelta, error) {
	base, err := f.confirmedIntake(run)
	if err != nil {
		return nil, err
	}
	changes, digest := materialDelta(base, intake)
	if digest != pkg.DeltaDigest {
		return nil, fmt.Errorf("requirement confirmation differs from its complete original difference")
	}
	return changes, nil
}

func (f *Application) retainAcceptedRequirementControlEvidence(candidate ControlCandidate, admitted bool) error {
	request := candidate.Event.Request
	if request == nil || request.Control != workflow.ControlRequestRequirementChange || request.Package == nil {
		return nil
	}
	unlock, err := f.acquireWriteWindow()
	if err != nil {
		return err
	}
	defer unlock()
	if _, recorded, err := f.RecordedControl(candidate); err != nil {
		return err
	} else if !recorded {
		return fmt.Errorf("original material request has no accepted event")
	}
	if !admitted {
		if candidate.Intake == nil || request.Package.Intake == nil {
			return fmt.Errorf("original material request lacks its complete intake")
		}
		if err := validateIntakeEvidence(*candidate.Intake, *request.Package.Intake); err != nil {
			return err
		}
		changes, err := f.requirementControlDelta(*candidate.Intake, request.Package, candidate.Run)
		if err != nil {
			return err
		}
		if controlDigest(changes) != controlDigest(candidate.ReviewDelta) {
			return fmt.Errorf("original material evidence differs from its accepted difference")
		}
	}
	return f.retainRequirementControlEvidence(candidate)
}

func (f *Application) prepareControl(input ControlInput, run Run) (ControlCandidate, error) {
	reviewDecision := input.Request == workflow.ControlReviewFindingDecision
	if input.Ask > 0 && input.Ask <= len(run.PendingAsks) {
		reviewDecision = run.PendingAsks[input.Ask-1].Control == workflow.ControlReviewFindingDecision
	}
	if reviewDecision {
		input.Choice = strings.ToUpper(input.Choice)
	}

	candidate := ControlCandidate{Root: f.root, Input: input, Run: run}
	if input.ReviewVerification != nil {
		err := prepareReviewVerification(&candidate)
		return candidate, err
	}
	if input.Adjudication != nil {
		err := prepareAdjudication(&candidate)
		return candidate, err
	}
	prepare := f.prepareControlDecision
	if input.Request != "" {
		prepare = f.prepareControlRequest
	}
	event, err := prepare(&candidate)
	if err != nil {
		return candidate, err
	}
	if input.UserInput != nil {
		original := *input.UserInput
		candidate.nativeInput = &original
		payload := original
		if event.Decide != nil {
			event.Decide.UserInput = &payload
		} else if event.Request != nil && event.Request.Adoption != nil {
			event.Request.Adoption.UserInput = &payload
		}
	}
	identityEvent := event
	if event.Decide != nil {
		decision := *event.Decide
		decision.UserInput = nil
		identityEvent.Decide = &decision
	}
	if event.Request != nil && event.Request.Adoption != nil {
		request := *event.Request
		request.Adoption = &workflow.ControlAdoption{Reason: event.Request.Adoption.Reason}
		identityEvent.Request = &request
	}
	event.ID = workflow.EventID("control:" + controlDigest(struct {
		Run      string
		Revision uint64
		Event    workflow.Event
	}{run.RunID, run.Revision, identityEvent}))
	if event.Request != nil && event.Request.Control == workflow.ControlSelectRoute {
		event, err = workflow.NewRouteRequestEvent(event.ID, event.Request.RouteGates, event.Request.Options...)
	} else {
		err = event.Validate()
	}
	if err != nil {
		return candidate, err
	}
	candidate.Event = event
	return candidate, nil
}

// prepareReviewVerification turns an independent review verification into its observation event.
func prepareReviewVerification(candidate *ControlCandidate) error {
	input, run := candidate.Input, candidate.Run
	if input.Request != "" || input.Ask != 0 {
		return fmt.Errorf("a review verification is the operator's independent fact; it cannot also answer an Ask or make a request")
	}
	value := input.ReviewVerification
	index := slices.IndexFunc(run.ReviewVerifications, func(result workflow.WorkerResult) bool {
		return result.Digest == value.Digest
	})
	if index < 0 {
		return fmt.Errorf("review result is no longer pending")
	}
	result := run.ReviewVerifications[index]
	judgment := workflow.ReviewVerificationObservation{ResultDigest: result.Digest, Findings: value.Findings, InvalidReason: value.InvalidReason}
	if value.InvalidReason == "" {
		checks, evidence := review.RequiredVerificationChecks(), []string{}
		for i, check := range checks {
			evidence = append(evidence, check+": "+value.Verification[i])
		}
		judgment.Verification = review.OperatorVerification{Checks: checks, Evidence: strings.Join(evidence, "\n")}
	}
	candidate.Event = workflow.Event{ID: workflow.EventID("review-verification:" + controlDigest(struct {
		Revision         uint64
		Result, Judgment any
	}{run.Revision, result.Digest, judgment})), Kind: workflow.KindOperatorObservation, Observation: &workflow.OperatorObservationPayload{Subject: result.ActionID, Review: &judgment}}
	return candidate.Event.Validate()
}

// prepareAdjudication turns the main agent's verified judgments of the displayed
// findings into their observation event.
func prepareAdjudication(candidate *ControlCandidate) error {
	input, run := candidate.Input, candidate.Run
	if input.Request != "" || input.Ask != 0 {
		return fmt.Errorf("a finding adjudication is the operator's independent fact; it cannot also answer an Ask or make a request")
	}
	observation, err := workflow.AssembleAdjudication(run.Adjudication, input.Adjudication.Findings)
	if err != nil {
		return err
	}
	candidate.Event = workflow.Event{ID: workflow.EventID("adjudication:" + controlDigest(struct {
		Revision    uint64
		Observation workflow.ValidationObservation
	}{run.Revision, observation})), Kind: workflow.KindOperatorObservation, Observation: &workflow.OperatorObservationPayload{Subject: run.Adjudication.WaveID, Validation: &observation}}
	return candidate.Event.Validate()
}

// prepareControlRequest builds an operator request and records its previews on candidate.
func (f *Application) prepareControlRequest(candidate *ControlCandidate) (workflow.Event, error) {
	input, run := candidate.Input, candidate.Run
	event := workflow.Event{Kind: workflow.KindRequestControl, Request: &workflow.RequestPayload{Control: input.Request}}
	switch input.Request {
	case workflow.ControlAbort:
		event.Request.Adoption = &workflow.ControlAdoption{Reason: input.Reason}
		event.Request.Options = []workflow.AskOption{workflow.AbortOption(), {ID: "decline", Label: "保留当前流程"}}
	case workflow.ControlContinueNode:
		node, e := position(run.BusinessNodes, input.Node, "业务节点")
		if e != nil {
			return event, e
		}
		preview, e := f.engine.NodeContinuationPreview(node.ID)
		if e != nil {
			return event, e
		}
		event.Request.Continuation = &workflow.NodeContinuationRequest{Target: node.ID}
		event.Request.Adoption = &workflow.ControlAdoption{Reason: input.Reason}
		event.Request.Options = []workflow.AskOption{{ID: "approve", Label: "从所选节点继续"}, {ID: "decline", Label: "保留当前流程"}}
		candidate.Continuation = &preview
	case workflow.ControlReset:
		event.Request.Options = []workflow.AskOption{{ID: "proceed", Label: "重置流程"}, {ID: "decline", Label: "保留当前流程"}}
	case workflow.ControlRequestRequirementChange:
		if input.Requirement == nil && run.PendingRequirementAsk != nil {
			return event, errors.New(workflow.RequirementRevisionPending(run.PendingRequirementAsk.RequestID))
		}
		event.Request.Options = workflow.RequirementRevisionOptions()
		if input.Requirement != nil {
			pkg, intake, changes, e := f.prepareRequirementChange(run, *input.Requirement)
			if e != nil {
				return event, e
			}
			candidate.Intake = &intake
			candidate.ReviewDelta = changes
			event.Request.Package = &pkg
			event.Request.Adoption = &workflow.ControlAdoption{Reason: input.Reason}
			if input.Ask == 0 && run.PendingRequirementAsk != nil {
				input.Ask = run.requirementAskPosition()
			}
			if input.Ask != 0 {
				ask, e := position(run.PendingAsks, input.Ask, "Ask")
				if e != nil {
					return event, e
				}
				event.Request.Request = workflow.RequestID(ask.RequestID)
				event.Request.Token = ask.Token
				event.Request.Options = nil
			}
		}
	case workflow.ControlSelectRoute:
		request, e := f.engine.ChildPlanRequest(true)
		if e != nil {
			return event, e
		}
		if request == nil {
			return event, fmt.Errorf("route confirmation is not due for the current slice plan")
		}
		event.Request = request.Request
	case workflow.ControlReviewFindingDecision:
		correction, e := correctionFromRun(run, input)
		if e != nil {
			return event, e
		}
		event.Request.Options = []workflow.AskOption{{ID: workflow.AskOptionID(reviewFindingOption(correction)), Label: input.Choice}}
		event.Request.Review = &workflow.ReviewDecisionPayload{Correction: &correction}
		event.Request.Adoption = &workflow.ControlAdoption{Reason: input.Reason}
	case workflow.ControlValidation:
		request, e := validationRequestFromRun(run, input.Validation)
		if e != nil {
			return event, e
		}
		if request.IsQAArtifactRepair() || request.Kind == "QA_RETRY" && len(request.AffectedCases) > 0 {
			preview, err := f.engine.PreviewValidationRequest(request, run.Revision)
			if err != nil {
				return event, err
			}
			if request.IsQAArtifactRepair() {
				preview.Summary, preview.StateRevision = nil, run.Revision
				request = preview
				event.Request.Adoption = &workflow.ControlAdoption{}
			}
		}
		event.Request.Validation = request
		event.Request.Options = []workflow.AskOption{{ID: "approve", Label: request.ApprovalLabel()}}
	default:
		return event, fmt.Errorf("this request is issued by the engine, not the operator: %s", input.Request)
	}
	return event, nil
}

func reviewFindingOption(correction review.CorrectionInput) string {
	option := strings.ToLower(correction.Decision)
	if correction.FindingID != "" {
		option += ":" + correction.FindingID
	}
	return option
}

// prepareControlDecision answers a pending Ask and records its previews on candidate.
func (f *Application) prepareControlDecision(candidate *ControlCandidate) (workflow.Event, error) {
	input, run := candidate.Input, candidate.Run
	event := workflow.Event{Kind: workflow.KindDecide}
	ask, e := position(run.PendingAsks, input.Ask, "Ask")
	if e != nil {
		return event, e
	}
	var choice workflow.AskOptionID
	for _, option := range ask.Options {
		if string(option.ID) == input.Choice {
			choice = option.ID
			break
		}
	}
	// Finding options include program-owned finding identities. The caller names
	// the semantic action; the program binds its selected current finding.
	if ask.Control == workflow.ControlReviewFindingDecision {
		snapshot, err := f.engine.Load()
		if err != nil {
			return event, err
		}
		correction, current := snapshot.State.ReviewFindingBinding(ask.RequestID)
		if !current {
			return event, fmt.Errorf("finding Ask no longer has its original current binding")
		}
		correction.Decision, correction.Reason = strings.ToUpper(input.Choice), input.Reason
		option := reviewFindingOption(correction)
		for _, o := range ask.Options {
			if strings.EqualFold(string(o.ID), option) {
				choice = o.ID
				break
			}
		}
		event.Decide = &workflow.DecidePayload{Review: &workflow.ReviewDecisionPayload{Correction: &correction}}
	} else {
		event.Decide = &workflow.DecidePayload{}
	}
	if choice == "" {
		return event, fmt.Errorf("choice %q is not offered by the current Ask", input.Choice)
	}
	obligations, e := ask.validationTargets(choice, input.Validation)
	if e != nil {
		return event, e
	}
	event.Decide.Request, event.Decide.Token, event.Decide.Choice = workflow.RequestID(ask.RequestID), ask.Token, choice
	switch ask.Control {
	case workflow.ControlContinueNode:
		if choice == "approve" {
			p := ask.Continuation
			if p == nil {
				return event, fmt.Errorf("节点继续缺少原影响预览")
			}
			work := append([]workflow.RequirementWorkDecision{}, p.Work...)
			if input.Requirement != nil {
				work, e = bindWork(work, input.Requirement.Work)
				if e != nil {
					return event, e
				}
			}
			event.Decide.Continuation = &workflow.NodeContinuationDecision{PreviewDigest: p.Digest, Reason: input.Reason, FreshnessToken: ask.Token, Work: work}
			candidate.Continuation = p
		}
	case workflow.ControlSelectRoute:
		route, e := f.engine.ChildPlanPreview(ask.RouteGates)
		if e != nil {
			return event, e
		}
		if route == nil {
			return event, fmt.Errorf("route confirmation is not due for the current slice plan")
		}
		event.Decide.Review = &workflow.ReviewDecisionPayload{Route: route}
	case workflow.ControlReviewRoundGrant:
		if choice == "grant" {
			if ask.RoundGrant == nil {
				return event, fmt.Errorf("review grant has no current offer")
			}
			event.Decide.Review = &workflow.ReviewDecisionPayload{RoundGrant: &workflow.RoundGrantDecision{Action: ask.RoundGrant.Action, Reason: input.Reason}}
		}
	case workflow.ControlRequestRequirementChange:
		if choice == "proceed" {
			face := run.PendingRequirementAsk
			if face == nil || face.RequestID != ask.RequestID || face.Package == nil {
				return event, fmt.Errorf("本次修订还没有交回，请按 drive 返回的 REVISE 工作项修改需求文件并逐条说明")
			}
			p := face.Package
			snapshot, e := f.engine.Load()
			if e != nil {
				return event, e
			}
			intake, e := f.currentIntake(snapshot.State)
			if e != nil {
				return event, e
			}
			revision := revisionLike(p.CandidateRevision, intake.Revision)
			if p.Intake == nil || intake.IntakeCandidate.Digest != p.Intake.Digest {
				return event, fmt.Errorf("prepared intake materials differ from the pending confirmation package")
			}
			if revision != p.CandidateRevision {
				return event, fmt.Errorf("prepared requirement bytes differ from the pending confirmation package")
			}
			candidate.Intake = &intake
			base, e := f.confirmedIntake(run)
			if e != nil {
				return event, e
			}
			var digest string
			candidate.ReviewDelta, digest = materialDelta(base, intake)
			if p.Source != workflow.RequirementSourceReset && digest != p.DeltaDigest {
				return event, fmt.Errorf("prepared difference differs from the pending confirmation package")
			}
			payload := p.Decision(face.BaseRevision, input.Reason)
			event.Decide.Requirement = &payload
		}
	case workflow.ControlReset:
		if choice == "proceed" {
			snap, e := f.engine.Load()
			if e != nil {
				return event, e
			}
			preview := snap.State.PendingAsks[ask.RequestID].Reset
			if preview == nil {
				return event, fmt.Errorf("reset Ask has no preservation preview")
			}
			candidate.Reset = preview
			event.Decide.Reset = &workflow.ResetDecision{PreviewDigest: preview.Digest, Reason: input.Reason}
		}
	case workflow.ControlValidation:
		if choice != "decline" {
			if ask.Validation == nil {
				return event, fmt.Errorf("validation Ask has no current facts")
			}
			ask.Validation.BindChoice(event.Decide)
			event.Decide.Validation.Reason = input.Reason
			event.Decide.Validation.Obligations = obligations
		}
	}
	return event, nil
}

// SubmitControl binds the saved original event to its project and run, then
// delegates replay, freshness and authorization to the original Submit owner.
// caller is the submitting host call, which may be a confined shell.
func (f *Application) SubmitControl(caller host.Call, candidate ControlCandidate, confirmation func(any) error) (workflow.Acceptance, Run, error) {
	return f.submitControl(caller, candidate, controlHost, confirmation)
}

// RecordedControl reads the original event receipt after a host executes the
// exact saved operation. Its digest and run binding are checked by the same
// replay owner used by SubmitControl.
func (f *Application) RecordedControl(candidate ControlCandidate) (workflow.Acceptance, bool, error) {
	if candidate.Run.RunID != f.runID || !vcs.SamePath(candidate.Root, f.root) {
		return workflow.Acceptance{}, false, fmt.Errorf("confirmation belongs to a different project or run")
	}
	return f.recordedEvent(candidate.Event)
}

type ResolvedControl struct {
	Decision     workflow.RecordedDecision
	Invalidation bool
}

// ResolvedControls includes superseded Asks as well as accepted decisions.
// A review invalidation is identified by its observation event.
func (f *Application) ResolvedControls(requests []string) (map[string]ResolvedControl, error) {
	snapshot, err := f.currentOrTerminalState()
	if err != nil || snapshot.State == nil {
		return nil, err
	}
	state := snapshot.State
	resolved := make(map[string]ResolvedControl, len(requests))
	for _, request := range requests {
		ask, offered := state.PendingAsks[request]
		decision, decided := state.Decisions[request]
		if decided || offered && !state.PendingAskCurrent(ask, f.definition) {
			resolved[request] = ResolvedControl{Decision: decision}
		}
	}
	for _, observation := range state.OperatorObservations {
		if observation.Review != nil && observation.Review.InvalidReason != "" {
			resolved[observation.EventID] = ResolvedControl{Invalidation: true}
		}
	}
	return resolved, nil
}

// SubmitUserControl submits a control that only direct user interaction may
// confirm. caller is the submitting host call, which may be a confined shell.
func (f *Application) SubmitUserControl(caller host.Call, candidate ControlCandidate, confirm func(any) error) (workflow.Acceptance, Run, error) {
	if confirm == nil {
		return workflow.Acceptance{}, Run{}, fmt.Errorf("USER_CONTROL_REQUIRED: direct user interaction is unavailable")
	}
	return f.submitControl(caller, candidate, controlUser, confirm)
}

// SubmitNativeControlReply binds a verified native response to its displayed
// control. caller is the submitting host call, which may be a confined shell.
func (f *Application) SubmitNativeControlReply(caller host.Call, candidate ControlCandidate, input *workflow.ControlUserInput, confirm func(any) error) (workflow.Acceptance, Run, error) {
	if input == nil || candidate.Event.Decide == nil && (candidate.Event.Request == nil || candidate.Event.Request.Adoption == nil) {
		return workflow.Acceptance{}, Run{}, fmt.Errorf("control requires its original candidate and native response")
	}
	answer := *input
	candidate.nativeInput = &answer
	if original := controlNativeInput(candidate.Event); original != nil {
		if *original != answer {
			return workflow.Acceptance{}, Run{}, fmt.Errorf("control reply differs from its original native input")
		}
		return f.SubmitUserControl(caller, candidate, confirm)
	}
	if original := candidate.Event.Request; original != nil {
		request, adoption := *original, *original.Adoption
		adoption.UserInput = &answer
		request.Adoption = &adoption
		candidate.Event.Request = &request
		return f.SubmitUserControl(caller, candidate, confirm)
	}
	decision := *candidate.Event.Decide
	decision.UserInput = &answer
	if decision.Requirement != nil {
		event, err := candidate.Event.WithOriginalRequest(candidate.Event)
		if err != nil {
			return workflow.Acceptance{}, Run{}, err
		}
		requirement := *decision.Requirement
		requirement.Reason = answer.Text
		decision.Requirement, candidate.Event = &requirement, event
	}
	candidate.Event.Decide = &decision
	return f.SubmitUserControl(caller, candidate, confirm)
}

// AcceptsNativeControlReply reports which single confirmations can consume their saved response.
func (candidate ControlCandidate) AcceptsNativeControlReply() bool {
	return controlNativeInput(candidate.Event) != nil || candidate.isNodeContinuationRequest() || candidate.CorrectsFinding() || candidate.Event.Request.AdoptsQAArtifactRepair() || candidate.IsValidationDecision()
}

func (candidate ControlCandidate) isNodeContinuationRequest() bool {
	request := candidate.Event.Request
	return request != nil && request.Control == workflow.ControlContinueNode && request.Continuation != nil && request.Adoption != nil && len(request.Additional) == 0
}

// CorrectsFinding reports a new disposition for a finding the user already decided.
func (candidate ControlCandidate) CorrectsFinding() bool {
	return candidate.Event.Request != nil && candidate.Event.Request.Control == workflow.ControlReviewFindingDecision
}

func (candidate ControlCandidate) IsValidationDecision() bool {
	decision := candidate.Event.Decide
	return decision != nil && len(decision.Additional) == 0 && slices.ContainsFunc(candidate.Run.PendingAsks, func(ask PendingAskFace) bool {
		return ask.RequestID == string(decision.Request) && ask.Control == workflow.ControlValidation
	})
}

// SubmitConversationControl accepts an original candidate after the user has
// made the corresponding decision in chat. Like conversational startup, the
// program does not inspect the conversation. A complete requirement revision
// is one decision: the program opens its barrier, binds the package and adopts
// exactly that package in the same submission. caller is the submitting host
// call, which may be a confined shell.
func (f *Application) SubmitConversationControl(caller host.Call, candidate ControlCandidate) (workflow.Acceptance, Run, error) {
	return f.submitControl(caller, candidate, controlConversation, nil)
}

// requirementPackageRequest returns the complete requirement package an event
// requests or binds to an existing requirement Ask.
func requirementPackageRequest(event workflow.Event) *workflow.RequirementDecisionPackage {
	if request := event.Request; request != nil && request.Control == workflow.ControlRequestRequirementChange {
		return request.Package
	}
	return nil
}

func (f *Application) requirementConversationEligible(state *workflow.State, request string) (bool, error) {
	ask, exists := state.PendingAsks[request]
	if !exists || ask.Control != workflow.ControlRequestRequirementChange || !state.PendingAskCurrent(ask, f.definition) {
		return false, fmt.Errorf("requirement Ask is no longer current")
	}
	if ask.Package == nil {
		return true, nil
	}
	required, err := f.requirementNeedsUserWindow(state, ask.Package)
	return !required, err
}

func completedRequirementWork(state *workflow.State, definition *definition.CompiledDefinition, choices []workflow.RequirementWorkDecision) bool {
	for _, choice := range choices {
		if choice.Disposition == workflow.RequirementWorkRedo && state.RequirementWorkCompleted(choice.Work, definition) {
			return true
		}
	}
	return false
}

func (f *Application) requirementNeedsUserWindow(state *workflow.State, change *workflow.RequirementDecisionPackage) (bool, error) {
	if change == nil {
		return false, nil
	}
	if change.Source == workflow.RequirementSourceReviewFindingP1 || change.Source == workflow.RequirementSourceReviewFindingP2 {
		// Revisions carrying out adopted findings use a conversation decision
		// for discarded work and further redo, including child work.
		return !state.RequirementFindingsAdopted(change), nil
	}
	// Reconfirming the route or topology and the reviews the revision itself
	// requires follow from the decision; only reopening other completed
	// results, or redoing started work against the program's derivation,
	// needs the user's window.
	required := state.RequiredRequirementRedo(*change)
	reopens := func(item review.Action, redo, passed bool) bool {
		return redo && passed && !slices.Contains(required, string(item))
	}
	if reopens(review.ProductReview, change.RedoProductReview, state.ReviewSeries.ProductReview.FirstPass) || reopens(review.StartReadiness, change.RedoStartReadiness, state.ReviewSeries.StartReadiness.FirstPass) {
		return true, nil
	}
	reopensWork := func(state *workflow.State, definition *definition.CompiledDefinition, choices []workflow.RequirementWorkDecision) bool {
		if completedRequirementWork(state, definition, choices) {
			return true
		}
		work := make([]workflow.RequirementWork, len(choices))
		for i, choice := range choices {
			work[i] = choice.Work
		}
		for i, derived := range state.DerivedRequirementWork(work, change.Impact.Points(), definition) {
			if choices[i].Disposition == workflow.RequirementWorkRedo && derived.Disposition != workflow.RequirementWorkRedo && work[i].IssuedRevision != 0 {
				return true
			}
		}
		return false
	}
	if reopensWork(state, f.definition, change.WorkDecisions) {
		return true, nil
	}
	for _, choice := range change.Children {
		if !choice.Redoes() {
			continue
		}
		child, _, err := f.openRelated(choice.ChildRunID)
		if err != nil {
			return false, err
		}
		actual, err := child.currentOrTerminalState()
		if err != nil || actual.State == nil {
			return false, fmt.Errorf("child requirement impact is unavailable: %v", err)
		}
		if choice.RouteDisposition == workflow.RequirementWorkRedo && actual.State.RouteConfirmed || choice.ReceiptDisposition == workflow.RequirementWorkRedo && actual.State.SliceReceipt != nil || reopensWork(actual.State, child.definition, choice.WorkDecisions) {
			return true, nil
		}
		if choice.CandidateDisposition == workflow.RequirementWorkRedo && actual.State.Validation != nil && actual.State.Validation.Candidate != nil {
			return true, nil
		}
	}
	return false, nil
}

// UserWindowRequired identifies an effect that must be decided by the actual
// user through the native form. Its candidate and pending Ask stay unchanged.
const (
	reviewDecisionWindow      = "审核意见的处置须使用原用户确认窗口"
	completedNodeWindow       = "回到已完成节点须使用原用户确认窗口"
	requirementDecisionWindow = "需求修订涉及审核意见或回到已完成节点，请使用原用户确认窗口"
	userControlRequired       = "USER_CONTROL_REQUIRED: submit the original candidate through MCP confirm_control or confirm_conversation for the current host's native user confirmation window, or use an interactive terminal; ordinary host permission cannot replace this decision"
)

type UserWindowRequired struct{ Detail string }

func (required *UserWindowRequired) Error() string {
	return "USER_WINDOW_REQUIRED: " + required.Detail
}

// ConversationControlEligible classifies this exact candidate, including its
// chosen option, against the original current state without accepting it.
func (f *Application) ConversationControlEligible(candidate ControlCandidate) (bool, error) {
	snapshot, err := f.engine.Load()
	if err != nil {
		return false, err
	}
	if err := currentControlDecisions(snapshot, candidate.Event); err != nil {
		return false, err
	}
	err = f.validateConversationControl(snapshot.State, candidate.Event)
	var required *UserWindowRequired
	if errors.As(err, &required) {
		return false, nil
	}
	return err == nil, err
}

func currentControlDecisions(snapshot workflow.Snapshot, event workflow.Event) error {
	if err := snapshot.State.ValidateRequirementFindingScope(requirementPackageRequest(event)); err != nil {
		return err
	}
	for _, decision := range event.ControlDecisions() {
		if _, err := snapshot.Freshness(decision.Request); err != nil {
			return err
		}
	}
	return nil
}

func (f *Application) validateConversationControl(state *workflow.State, event workflow.Event) error {
	if event.Request != nil {
		for _, decision := range event.Request.Additional {
			if err := f.validateConversationControl(state, workflow.Event{Decide: &decision}); err != nil {
				return err
			}
		}
	}
	if event.Decide != nil {
		for _, decision := range event.Decide.Additional {
			if err := f.validateConversationControl(state, workflow.Event{Decide: &decision}); err != nil {
				return err
			}
		}
	}
	if observation := event.Observation; observation != nil && observation.Review != nil && observation.Review.InvalidReason != "" {
		return &UserWindowRequired{Detail: "作废审查结果须使用原用户确认窗口"}
	}
	if request := event.Request; request != nil {
		if controlNativeInput(event) != nil {
			return fmt.Errorf("conversation control requires an original candidate without native input")
		}
		if request.Control == workflow.ControlReviewFindingDecision {
			return &UserWindowRequired{Detail: reviewDecisionWindow}
		}
		if request.AdoptsQAArtifactRepair() {
			return &UserWindowRequired{Detail: "修正测试材料须使用原用户确认窗口"}
		}
		if request.Control == workflow.ControlContinueNode && request.Adoption != nil {
			preview, err := f.engine.NodeContinuationPreview(request.Continuation.Target)
			if err != nil {
				return err
			}
			if state.NodeCompleted(preview.To) || completedRequirementWork(state, f.definition, preview.Work) {
				return &UserWindowRequired{Detail: completedNodeWindow}
			}
		}
		// The chat decision also adopts the package; an effect that needs the
		// user's window is classified before the barrier opens.
		required, err := f.requirementNeedsUserWindow(state, requirementPackageRequest(event))
		if err != nil {
			return err
		}
		if required {
			return &UserWindowRequired{Detail: requirementDecisionWindow}
		}
		return nil
	}
	decision := event.Decide
	if decision == nil || decision.UserInput != nil {
		return fmt.Errorf("conversation control requires an original candidate without native input")
	}
	ask, exists := state.PendingAsks[string(decision.Request)]
	if !exists {
		return fmt.Errorf("conversation control requires the original pending Ask")
	}
	switch ask.Control {
	case workflow.ControlReviewFindingDecision:
		return &UserWindowRequired{Detail: reviewDecisionWindow}
	case workflow.ControlReset:
		if decision.Choice == "proceed" {
			return &UserWindowRequired{Detail: completedNodeWindow}
		}
	case workflow.ControlContinueNode:
		if decision.Choice == "approve" {
			if ask.Continuation == nil || decision.Continuation == nil {
				return fmt.Errorf("节点继续缺少原影响预览")
			}
			if completedRequirementWork(state, f.definition, decision.Continuation.Work) || state.NodeCompleted(ask.Continuation.To) {
				return &UserWindowRequired{Detail: completedNodeWindow}
			}
		}
	case workflow.ControlRequestRequirementChange:
		if decision.Review != nil {
			return &UserWindowRequired{Detail: reviewDecisionWindow}
		}
		if decision.Requirement != nil {
			required, err := f.requirementNeedsUserWindow(state, ask.Package)
			if err != nil {
				return err
			}
			if required {
				return &UserWindowRequired{Detail: requirementDecisionWindow}
			}
		}
	case workflow.ControlValidation:
		if ask.Validation == nil {
			return fmt.Errorf("validation decision has no original request")
		}
		reopensArtifact := ask.Validation.Kind == "THAW" || ask.Validation.IsQAArtifactRepair()
		if state.Validation != nil && reopensArtifact {
			if set := state.Validation.Sets[ask.Validation.Mode]; set != nil && (set.Status == "REVIEW" || set.Status == "FROZEN") {
				return &UserWindowRequired{Detail: completedNodeWindow}
			}
			if state.Validation.Candidate != nil {
				return &UserWindowRequired{Detail: completedNodeWindow}
			}
		}
	}
	return nil
}

type controlAuthority uint8

const (
	controlHost controlAuthority = iota
	controlUser
	controlConversation
)

func (f *Application) UserControlRequired(candidate ControlCandidate) (bool, error) {
	return f.userControlPreview(&candidate, false)
}

// UserControlPreview returns the same authority as UserControlRequired and
// supplies current display facts on the original candidate's transient view.
func (f *Application) UserControlPreview(candidate *ControlCandidate) (bool, error) {
	return f.userControlPreview(candidate, true)
}

func (f *Application) userControlPreview(candidate *ControlCandidate, display bool) (bool, error) {
	if _, recorded, err := f.recordedEvent(candidate.Event); err != nil || recorded {
		return false, err
	}
	snapshot, err := f.engine.Load()
	if err != nil {
		return false, err
	}
	if err := currentControlDecisions(snapshot, candidate.Event); err != nil {
		return false, err
	}
	if display {
		if _, err := f.rebindControl(snapshot, *candidate); err != nil {
			return false, err
		}
		candidate.Run.Settings = stateSettings(snapshot.State)
		candidate.Run.Validation = snapshot.State.Validation
	}
	return snapshot.State.UserControlRequired(candidate.Event), nil
}

// The current Ask and its original accepted event authorize a direct request.
func (f *Application) pendingUserControlRequest(state *workflow.State, requestID string) bool {
	ask, exists := state.PendingAsks[requestID]
	if !exists || !state.PendingAskCurrent(ask, f.definition) || ask.RequestID != requestID {
		return false
	}
	record, exists := state.Events[requestID]
	return exists && record.Acceptance.EventID == requestID && record.Acceptance.Kind == string(workflow.KindRequestControl) && record.Acceptance.Status == "ACCEPTED" && record.Acceptance.RequestID == requestID
}

func (f *Application) validateControlConfiguration(candidate ControlCandidate) error {
	snapshot, err := f.engine.Load()
	if err != nil {
		return err
	}
	if snapshot.State.RequirementBarrierActive() || snapshot.State.ResetPending() {
		return nil
	}

	original := candidate.Run.Configuration
	configuration, err := StartConfiguration(f.root, original.Name)
	if err != nil {
		return err
	}
	current := workflow.ConfigurationSelection{Name: configuration.ConfigurationName, Configuration: configuration.Configuration}
	before, after := candidate.controlConfiguration(original), candidate.controlConfiguration(current)
	if before.Name != snapshot.State.ConfigurationName() || before.Name != after.Name || !reflect.DeepEqual(before.Configuration, after.Configuration) {
		return fmt.Errorf("保存配置已变化，本次决定未提交；请先执行 workflow drive 同步当前配置，再重新准备")
	}
	return nil
}

func controlNativeInput(event workflow.Event) *workflow.ControlUserInput {
	if event.Request != nil && event.Request.Adoption != nil {
		return event.Request.Adoption.UserInput
	}
	for _, decision := range event.ControlDecisions() {
		if decision.UserInput != nil {
			return decision.UserInput
		}
	}
	return nil
}

func (f *Application) admitControl(candidate ControlCandidate, authority controlAuthority, confirmation func(any) error) (workflow.Acceptance, Run, bool, error) {
	if candidate.Run.RunID != f.runID || !vcs.SamePath(candidate.Root, f.root) {
		return workflow.Acceptance{}, Run{}, false, fmt.Errorf("confirmation belongs to a different project or run")
	}
	if authority != controlConversation && candidate.Event.Request == nil && candidate.Event.Decide == nil && (candidate.Event.Observation == nil || candidate.Event.Observation.Review == nil && candidate.Event.Observation.Validation.Kind != "ADJUDICATE") {
		return workflow.Acceptance{}, Run{}, false, fmt.Errorf("confirmation contains no program-generated control")
	}
	accepted, recorded, err := f.recordedEvent(candidate.Event)
	if err != nil {
		return workflow.Acceptance{}, Run{}, false, err
	}
	if recorded {
		if err := f.retainAcceptedRequirementControlEvidence(candidate, false); err != nil {
			return workflow.Acceptance{}, Run{}, false, err
		}
		if err := f.verifyRequirementControl(&candidate, true, nil); err != nil {
			return workflow.Acceptance{}, Run{}, false, err
		}
		run, err := f.Show()
		return accepted, run, false, err
	}
	if input := controlNativeInput(candidate.Event); authority != controlConversation && input != nil && (candidate.nativeInput == nil || *candidate.nativeInput != *input) {
		return workflow.Acceptance{}, Run{}, false, fmt.Errorf("NATIVE_INPUT_REQUIRED: 原生输入只能来自当前真实表单，保存候选或普通输入不能提供宿主回复")
	}
	protected, err := f.UserControlRequired(candidate)
	if err != nil {
		return workflow.Acceptance{}, Run{}, false, err
	}
	if protected && authority == controlHost {
		return workflow.Acceptance{}, Run{}, false, errors.New(userControlRequired)
	}
	// The displayed content is compared before the user confirms and again
	// inside the commit, so no other commit can intervene.
	displayed := candidate
	bind := func() (workflow.Event, error) {
		snapshot, err := f.engine.Load()
		if err != nil {
			return workflow.Event{}, err
		}
		event, err := f.rebindControl(snapshot, displayed)
		if err == nil && authority == controlConversation {
			err = f.validateConversationControl(snapshot.State, event)
		}
		return event, err
	}
	if _, err := bind(); err != nil {
		return workflow.Acceptance{}, Run{}, false, err
	}
	source := ""
	if authority != controlConversation && (candidate.Event.Decide != nil || protected) {
		if err := f.verifyRequirementControl(&candidate, false, nil); err != nil {
			return workflow.Acceptance{}, Run{}, false, err
		}
		if confirmation == nil {
			return workflow.Acceptance{}, Run{}, false, fmt.Errorf("NATIVE_CONFIRMATION_UNAVAILABLE: a user decision requires confirmation from the current host")
		}
		if err := confirmation(candidate); err != nil {
			return workflow.Acceptance{}, Run{}, false, err
		}
		source = candidate.Confirmation
	}
	if authority == controlHost {
		if !protected && requirementPackageRequest(candidate.Event) != nil {
			source = string(host.ConfirmationAdoptedFindings)
		}
		return f.submitBound(candidate.Event, source, false, bind, &candidate)
	}
	// A user decision is checked against the saved configuration under its
	// lock, held through the commit; the host carries on with the
	// configuration the run applies.
	release, err := f.lockCurrentConfiguration(candidate)
	if err != nil {
		return workflow.Acceptance{}, Run{}, false, err
	}
	defer release()
	source = "USER_INTERACTION"
	if authority == controlConversation {
		source = "conversation"
	}
	acceptance, run, changed, err := f.submitBound(candidate.Event, source, true, bind, &candidate)
	if err != nil {
		return acceptance, run, changed, err
	}
	if err := f.retainAcceptedRequirementControlEvidence(candidate, changed); err != nil {
		return acceptance, run, changed, err
	}
	return acceptance, run, changed, nil
}

// lockCurrentConfiguration holds the configuration library while the saved
// configuration still matches the one the candidate was prepared with.
func (f *Application) lockCurrentConfiguration(candidate ControlCandidate) (func(), error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	release, err := settings.LockConfigurations(f.root, home)
	if err != nil {
		return nil, err
	}
	if err := f.validateControlConfiguration(candidate); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

// verifyRequirementControl checks that a requirement request or decision still matches
// its complete material preview and binds the confirmed document to the event.
func (f *Application) verifyRequirementControl(candidate *ControlCandidate, recorded bool, captured *IntakePreview) error {
	intake := candidate.Intake
	if captured != nil && intake != nil {
		digest, err := IntakeDigest(intake.IntakeCandidate)
		if err != nil || digest != intake.IntakeCandidate.Digest || digest != captured.IntakeCandidate.Digest {
			return fmt.Errorf("requirement confirmation intake digest differs")
		}
		if intake.Content != captured.Content || intake.Revision != captured.Revision || !slices.Equal(intake.Materials, captured.Materials) ||
			controlDigest(intake.RequirementDocument) != controlDigest(captured.RequirementDocument) {
			return fmt.Errorf("requirement confirmation content differs from its original revision or projection")
		}
		intake = captured
	}
	if request := candidate.Event.Request; request != nil && request.Package != nil && request.Package.Intake != nil {
		digest, err := IntakeDigest(*request.Package.Intake)
		if err != nil || candidate.Intake == nil || digest != candidate.Intake.IntakeCandidate.Digest {
			return fmt.Errorf("requirement package differs from its complete material preview")
		}
		if !recorded && captured == nil {
			if err := validateIntakeEvidence(*candidate.Intake, *request.Package.Intake); err != nil {
				return err
			}
			if err := f.validateMaterials(candidate.Intake.IntakeCandidate); err != nil {
				return err
			}
		}
		if request.Adoption != nil {
			candidate.Event = candidate.Event.WithRequirementDocument(intake.Content)
		}
	}
	for _, decision := range candidate.Event.ControlDecisions() {
		if decision.Requirement == nil || decision.Choice != "proceed" {
			continue
		}
		if candidate.Intake == nil || candidate.Intake.Revision != strings.TrimPrefix(decision.Requirement.CandidateRevision, "sha256:") || candidate.Intake.IntakeCandidate.RequirementRevision != candidate.Intake.Revision {
			return fmt.Errorf("requirement confirmation lacks its original complete intake binding")
		}
		if decision.Requirement.Intake == nil {
			return fmt.Errorf("requirement confirmation lacks its complete material package")
		}
		materialDigest, err := IntakeDigest(*decision.Requirement.Intake)
		if err != nil || materialDigest != candidate.Intake.IntakeCandidate.Digest {
			return fmt.Errorf("requirement confirmation differs from its complete material package")
		}
		if err := validateConfirmation(candidate.Intake.IntakeCandidate); err != nil {
			return err
		}
		if candidate.Intake.RequirementDocument == nil {
			return fmt.Errorf("requirement confirmation lacks its original full projection")
		}
		if captured == nil {
			projection, err := requirement.ParseRequirementProjection(candidate.Intake.IntakeCandidate.RequirementSource, []byte(candidate.Intake.Content))
			if err != nil || projection.ContentDigest != candidate.Intake.Revision || controlDigest(projection) != controlDigest(candidate.Intake.RequirementDocument) {
				return fmt.Errorf("requirement confirmation content differs from its original revision or projection")
			}
			digest, err := IntakeDigest(candidate.Intake.IntakeCandidate)
			if err != nil || digest != candidate.Intake.IntakeCandidate.Digest {
				return fmt.Errorf("requirement confirmation intake digest differs")
			}
			if !recorded {
				if err := f.validateMaterials(candidate.Intake.IntakeCandidate); err != nil {
					return err
				}
			}
		}
		candidate.Event = candidate.Event.WithRequirementDocument(intake.Content)
	}
	var pkg *workflow.RequirementDecisionPackage
	if candidate.Event.Request != nil {
		pkg = candidate.Event.Request.Package
	}
	for _, decision := range candidate.Event.ControlDecisions() {
		if r := decision.Requirement; r != nil {
			pkg = &workflow.RequirementDecisionPackage{Source: r.Source, DeltaDigest: r.DeltaDigest}
		}
	}
	if !recorded && pkg != nil && pkg.Source != workflow.RequirementSourceReset && intake != nil {
		changes, err := f.requirementControlDelta(*intake, pkg, candidate.Run)
		if err != nil {
			return err
		}
		if controlDigest(changes) != controlDigest(candidate.ReviewDelta) {
			return fmt.Errorf("requirement confirmation differs from its complete original difference")
		}
	}
	return nil
}

func correctionFromRun(run Run, input ControlInput) (review.CorrectionInput, error) {
	action, e := position(run.Review.Actions, input.Review, "review")
	if e != nil {
		return review.CorrectionInput{}, e
	}
	c, e := position(action.Candidates, input.Candidate, "review candidate")
	if e != nil {
		return review.CorrectionInput{}, e
	}
	out := review.CorrectionInput{Action: review.Action(action.Action), DispatchID: c.DispatchID, ResultDigest: c.ResultDigest, RequirementRevision: c.RequirementRevision, Decision: strings.ToUpper(input.Choice), Reason: input.Reason, Severity: input.Severity, SeverityRationale: input.SeverityRationale, Invalidity: input.Invalidity, ExpectedEffectiveRevision: action.EffectiveRevision}
	if out.Decision != "INVALIDATE_RESULT" {
		finding, e := position(c.Findings, input.Finding, "finding")
		if e != nil {
			return out, e
		}
		out.FindingID = finding.ID
		out.Supersedes = finding.EffectiveDecisionID
	}
	return out, nil
}

// bindWork keeps each program disposition unless the operator names a
// deviation for that work position; a deviation states its reason.
func bindWork(derived []workflow.RequirementWorkDecision, choices []WorkChoice) ([]workflow.RequirementWorkDecision, error) {
	if len(choices) > len(derived) {
		return nil, fmt.Errorf("there are only %d current work obligations", len(derived))
	}
	out := slices.Clone(derived)
	for i, choice := range choices {
		if choice.Disposition == "" || choice.Disposition == out[i].Disposition {
			continue
		}
		if !statesDisposition(choice.Disposition) {
			return nil, fmt.Errorf("work %d must be decided as CARRY or REDO", i+1)
		}
		if strings.TrimSpace(choice.Reason) == "" {
			return nil, fmt.Errorf("work %d deviates from the program disposition %s and needs its reason", i+1, out[i].Disposition)
		}
		out[i].Disposition, out[i].Reason = choice.Disposition, choice.Reason
	}
	if slices.ContainsFunc(out, func(choice workflow.RequirementWorkDecision) bool { return choice.Disposition == "" }) {
		return nil, fmt.Errorf("decide each of the %d current work obligations", len(out))
	}
	return out, nil
}

func statesDisposition(chosen string) bool {
	return chosen == workflow.RequirementWorkCarry || chosen == workflow.RequirementWorkRedo
}

// bind keeps the dispositions that follow from the child's work unless the
// operator names a deviation, which states its reason.
func (choice ChildChoice) bind(child *workflow.ChildRequirementDecision) error {
	deviates := false
	for _, item := range []struct {
		derived *string
		chosen  string
	}{{&child.RouteDisposition, choice.Route}, {&child.ReceiptDisposition, choice.Receipt}, {&child.CandidateDisposition, choice.Candidate}} {
		if item.chosen == "" || item.chosen == *item.derived {
			continue
		}
		if !statesDisposition(item.chosen) {
			return fmt.Errorf("a child disposition must be CARRY or REDO")
		}
		*item.derived, deviates = item.chosen, true
	}
	if deviates && strings.TrimSpace(choice.Reason) == "" {
		return fmt.Errorf("a deviation from the program disposition needs its reason")
	}
	if choice.Reason != "" {
		child.Reason = choice.Reason
	}
	return nil
}

func (f *Application) prepareRequirementChange(run Run, input RequirementChangeInput) (workflow.RequirementDecisionPackage, IntakePreview, []MaterialDelta, error) {
	snap, e := f.engine.Load()
	if e != nil {
		return workflow.RequirementDecisionPackage{}, IntakePreview{}, nil, e
	}
	intake, e := f.currentIntake(snap.State)
	if e != nil {
		return workflow.RequirementDecisionPackage{}, intake, nil, e
	}
	revision := revisionLike(run.Review.RequirementRevision, intake.Revision)
	p := workflow.RequirementDecisionPackage{Intake: &intake.IntakeCandidate, CandidateRevision: revision, Classification: input.Classification, Source: workflow.RequirementSourceUserInitiated, Impact: &input.Impact}
	base, e := f.confirmedIntake(run)
	if e != nil {
		return p, intake, nil, e
	}
	changes, digest := materialDelta(base, intake)
	p.DeltaDigest = digest
	redo := requirementRedoTargets(&p)
	for _, name := range input.Redo {
		target, ok := redo[name]
		if !ok {
			return p, intake, nil, fmt.Errorf("unknown requirement redo choice %q", name)
		}
		*target = true
	}
	if input.Revisions != nil {
		if len(changes) == 0 && (len(run.ReviewCorrections) != 0 || run.Review.PlanRevision == nil) {
			return p, intake, nil, fmt.Errorf("需求与方案文件还没有改动，请先修改文件再交回")
		}
		if e := run.bindRevision(&p, input.Revisions, base.RequirementDocument, intake.RequirementDocument); e != nil {
			return p, intake, nil, e
		}
	} else if p.Impact.ChangedPoints = nil; p.Classification == workflow.RequirementClassificationChanged {
		p.Impact.ChangedPoints, _ = changedRequirementPoints(base.RequirementDocument, intake.RequirementDocument)
	}
	draftUsed := !snap.State.PlanSettled()
	if p.PlanChanged != nil {
		draftUsed = *p.PlanChanged
	}
	if draftUsed && len(changes) != 0 {
		if e := intake.validateRouteDraft(); e != nil {
			return p, intake, nil, e
		}
	}
	var inventory []string
	p.Impact.RewordedPoints, inventory = changedRequirementPoints(base.RequirementDocument, intake.RequirementDocument)
	// Gaining or losing a point changes the meaning, whatever the answers state.
	if len(inventory) != 0 {
		p.Classification = workflow.RequirementClassificationChanged
		p.Impact.ChangedPoints = append(p.Impact.ChangedPoints, inventory...)
	}
	slices.Sort(p.Impact.ChangedPoints)
	p.Impact.ChangedPoints = slices.Compact(p.Impact.ChangedPoints)

	ids := make([]string, 0, len(snap.State.Decisions))
	for id := range snap.State.Decisions {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		d := snap.State.Decisions[id]
		if d.Reset != nil && d.Reset.Applied && !d.Reset.Confirmed {
			p.Source = workflow.RequirementSourceReset
			p.ResetRequestID = id
			break
		}
	}
	if p.Classification == "" {
		p.Classification = workflow.RequirementClassificationPreserved
	}
	p.ImpactDigest = controlDigest(*p.Impact)
	p.WorkDecisions, e = bindWork(snap.State.DerivedRequirementWork(run.RequirementWork, p.Impact.Points(), f.definition), input.Work)
	if e != nil {
		return p, intake, nil, e
	}
	p.Children, e = f.requirementChildren(snap.State, &p, input.Children, nil)
	if e != nil {
		return p, intake, nil, e
	}
	if err := snap.State.ValidateRequirementFindingScope(&p); err != nil {
		return p, intake, nil, err
	}
	// The program includes every redo the revision requires, so the
	// operator never learns them one rejection at a time.
	if p.Source != workflow.RequirementSourceReset {
		for _, name := range snap.State.RequiredRequirementRedo(p) {
			*redo[name] = true
		}
	}
	return p, intake, changes, nil
}

// changedRequirementPoints compares two projections: the points whose text
// differs, and the points only one of them has. The source of a requirement
// records where it came from and is no part of its meaning.
func changedRequirementPoints(base, candidate *requirement.FrozenRequirementProjection) (reworded, inventory []string) {
	before := map[string]requirement.Point{}
	if base != nil {
		points, _ := requirement.ProjectPoints(*base)
		for _, point := range points {
			before[point.ID] = point
		}
	}
	if candidate != nil {
		points, _ := requirement.ProjectPoints(*candidate)
		for _, point := range points {
			if prior, kept := before[point.ID]; !kept {
				inventory = append(inventory, point.ID)
			} else if prior.Source = point.Source; prior != point {
				reworded = append(reworded, point.ID)
			}
			delete(before, point.ID)
		}
	}
	return reworded, slices.AppendSeq(inventory, maps.Keys(before))
}

func validationRequestFromRun(run Run, input *ValidationControlInput) (*workflow.ValidationRequest, error) {
	if input == nil || run.Validation == nil {
		return nil, fmt.Errorf("validation request needs its semantic choice and an active pipeline")
	}
	out := &workflow.ValidationRequest{Kind: input.Kind, Mode: input.Mode, Category: input.Category, Remedies: input.Remedies}
	caseSetWaiver := input.Kind == "DISPOSE" && input.Mode != ""
	if len(run.Validation.Waves) > 0 && !caseSetWaiver {
		wave := run.Validation.Waves[len(run.Validation.Waves)-1]
		out.Target = wave.ID
		out.Binding = workflow.WorkBinding{RequirementRevision: wave.RequirementRevision, Generation: wave.Generation, Candidate: wave.Candidate.Identity, WaveID: wave.ID}
		if input.Kind == "DISPOSE" {
			var targets []string
			for id := range wave.Targets {
				targets = append(targets, id)
			}
			sort.Strings(targets)
			id, e := position(targets, input.Target, "validation target")
			if e != nil {
				return nil, e
			}
			out.Target = id
			out.Binding.Task = wave.Targets[id].Task
		}
	}
	if len(input.Cases) > 0 {
		set := run.Validation.Sets[input.Mode]
		if set == nil {
			return nil, fmt.Errorf("unknown current QA case set")
		}
		var cases []string
		for _, c := range set.Manifest.Cases {
			cases = append(cases, c.CaseID)
		}
		selected, e := selectStrings(cases, input.Cases, "case")
		if e != nil {
			return nil, e
		}
		out.AffectedCases = selected
	}
	return out, nil
}

// submitControl advances an admitted control of an active run through the
// common consumer, which reports an advancement failure as the run's
// diagnostic. The advance runs as the submitting caller: a confined shell's
// accepted control leaves its native work to the MCP entry.
func (f *Application) submitControl(caller host.Call, candidate ControlCandidate, authority controlAuthority, confirmation func(any) error) (workflow.Acceptance, Run, error) {
	accepted, run, changed, err := f.admitControl(candidate, authority, confirmation)
	if err != nil || !changed || run.Status != "ACTIVE" {
		return accepted, run, err
	}
	result, err := f.AdmitAndAdvance(context.Background(), Session{ObserveOnly: true, Caller: caller})
	if errors.As(err, new(ShellConfinement)) {
		err = nil
	}
	return accepted, result.Run, err
}
