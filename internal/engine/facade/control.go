package facade

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"formal-gates/internal/engine/coverage"
	"formal-gates/internal/engine/encoder"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/requirement"
)

// ControlInput contains choices and new semantic content. All positions are
// one-based in the current Show projection; zero owner denotes master-merge.
// It carries no event identity, freshness token, original digest or work binding.
type ControlInput struct {
	// Gates retains the saved confirmation-candidate schema for exact replay.
	// New controls cannot use it to select a per-run subset.
	Gates              []int                    `json:"gates,omitempty"`
	ReviewVerification *ReviewVerificationInput `json:"reviewVerification,omitempty"`
	Node               int                      `json:"node,omitempty"`
	Request            protocol.ControlKind     `json:"request,omitempty"`
	Ask                int                      `json:"ask,omitempty"`
	Choice             string                   `json:"choice,omitempty"`
	Reason             string                   `json:"reason,omitempty"`
	Parallel           string                   `json:"parallel,omitempty"`
	Owners             []int                    `json:"owners,omitempty"`
	Review             int                      `json:"review,omitempty"`
	Candidate          int                      `json:"candidate,omitempty"`
	Finding            int                      `json:"finding,omitempty"`
	Severity           string                   `json:"severity,omitempty"`
	SeverityRationale  string                   `json:"severityRationale,omitempty"`
	Invalidity         string                   `json:"invalidity,omitempty"`
	Requirement        *RequirementChangeInput  `json:"requirement,omitempty"`
	Validation         *ValidationControlInput  `json:"validation,omitempty"`
}

// ReviewVerificationInput contains only a current result position and independent
// semantic evidence; the program supplies all original result bindings.
type ReviewVerificationInput struct {
	Result        int                                  `json:"result"`
	Verification  []string                             `json:"verification"`
	Findings      []protocol.ReviewFindingVerification `json:"findings"`
	InvalidReason string                               `json:"invalidReason,omitempty"`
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
	Impact         protocol.RequirementImpact `json:"impact"`
	Work           []WorkChoice               `json:"work"`
	Children       []ChildChoice              `json:"children,omitempty"`
	Review         int                        `json:"review,omitempty"`
	Candidate      int                        `json:"candidate,omitempty"`
	Finding        int                        `json:"finding,omitempty"`
}
type ValidationControlInput struct {
	Kind        string              `json:"kind,omitempty"`
	Mode        coverage.ReviewKind `json:"mode,omitempty"`
	Category    string              `json:"category,omitempty"`
	Target      int                 `json:"target,omitempty"`
	Cases       []int               `json:"cases,omitempty"`
	Obligations []int               `json:"obligations,omitempty"`
	Remedies    []string            `json:"remedies,omitempty"`
	Remedy      string              `json:"remedy,omitempty"`
}

// ControlCandidate is a read-only, complete confirmation object. Saving it
// neither records a decision nor authorizes a request. Submit retains the core's
// exact replay, freshness and typed authorization checks.
type ControlCandidate struct {
	FullTestInvocation *CheckInvocationFace              `json:"fullTestInvocation,omitempty"`
	ReviewDelta        []MaterialDelta                   `json:"reviewDelta,omitempty"`
	Continuation       *protocol.NodeContinuationPreview `json:"continuation,omitempty"`
	Root               string                            `json:"root"`
	Input              ControlInput                      `json:"input"`
	Event              protocol.Event                    `json:"event"`
	Run                Run                               `json:"run"`
	DevelopmentPlan    *protocol.DevelopmentPlanPreview  `json:"developmentPlan,omitempty"`
	Intake             *IntakePreview                    `json:"intake,omitempty"`
	Reset              *protocol.ResetPreview            `json:"reset,omitempty"`
	// Confirmation is the channel that confirmed this candidate; the caller
	// stamps it after loading, so a saved candidate file cannot claim it.
	Confirmation string `json:"confirmation,omitempty"`
}

func controlDigest(value any) string { data, _ := json.Marshal(value); return encoder.Digest(data) }
func position[T any](values []T, n int, label string) (T, error) {
	if n < 1 || n > len(values) {
		var zero T
		return zero, fmt.Errorf("%s position %d is outside the current %d choices", label, n, len(values))
	}
	return values[n-1], nil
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

func (f *Facade) PrepareControl(input ControlInput) (ControlCandidate, error) {
	if input.Node != 0 && input.Request == "" {
		input.Request = protocol.ControlContinueNode
	}
	unlock, err := f.acquireControlReadWindow()
	if err != nil {
		return ControlCandidate{}, err
	}
	defer unlock()
	run, err := f.Show()
	if err != nil {
		return ControlCandidate{}, err
	}
	return f.prepareControl(input, run)
}

func (f *Facade) prepareControl(input ControlInput, run Run) (ControlCandidate, error) {
	candidate := ControlCandidate{Root: f.root, Input: input, Run: run}
	if input.Gates != nil {
		return candidate, fmt.Errorf("per-run gate subsets are not supported; edit the bound configuration")
	}
	if input.ReviewVerification != nil {
		if input.Request != "" || input.Ask != 0 {
			return candidate, fmt.Errorf("review verification cannot submit a user decision")
		}
		value := input.ReviewVerification
		result, err := position(run.ReviewVerifications, value.Result, "review verification")
		if err != nil {
			return candidate, err
		}
		checks := review.RequiredVerificationChecks()
		if value.InvalidReason == "" && len(value.Verification) != len(checks) {
			return candidate, fmt.Errorf("independent review verification requires evidence for each of %d checks", len(checks))
		}
		judgment := protocol.ReviewVerificationObservation{ResultDigest: result.Digest, Findings: value.Findings, InvalidReason: value.InvalidReason}
		if value.InvalidReason == "" {
			evidence := []string{}
			for i, check := range checks {
				if strings.TrimSpace(value.Verification[i]) == "" {
					return candidate, fmt.Errorf("independent review verification evidence is empty: %s", check)
				}
				evidence = append(evidence, check+": "+value.Verification[i])
			}
			judgment.Verification = review.OperatorVerification{Checks: checks, Evidence: strings.Join(evidence, "\n")}
		}
		candidate.Event = protocol.Event{ID: protocol.EventID("review-verification:" + controlDigest(struct {
			Revision         uint64
			Result, Judgment any
		}{run.Revision, result.Digest, judgment})), Kind: protocol.KindOperatorObservation, Observation: &protocol.OperatorObservationPayload{Subject: result.ActionID, Review: &judgment}}
		return candidate, candidate.Event.Validate()
	}
	event := protocol.Event{Kind: protocol.KindDecide}
	if input.Request != "" {
		event.Kind = protocol.KindRequestControl
		event.Request = &protocol.RequestPayload{Control: input.Request}
		switch input.Request {
		case protocol.ControlAbort:
			event.Request.Options = []protocol.AskOption{{ID: "abort", Label: "Abort the run"}, {ID: "decline", Label: "Keep the run"}}
		case protocol.ControlContinueNode:
			node, e := position(run.BusinessNodes, input.Node, "业务节点")
			if e != nil {
				return candidate, e
			}
			parent, e := f.nodeParentSnapshot()
			if e != nil {
				return candidate, e
			}
			preview, e := f.engine.NodeContinuationPreview(node.ID, parent)
			if e != nil {
				return candidate, e
			}
			event.Request.Continuation = &protocol.NodeContinuationRequest{Target: node.ID, StateRevision: run.Revision, PreviewDigest: preview.Digest}
			event.Request.Options = []protocol.AskOption{{ID: "approve", Label: "从所选节点继续，确认展示的处置"}, {ID: "decline", Label: "保留当前流程"}}
			candidate.Continuation = &preview
		case protocol.ControlReset:
			event.Request.Options = []protocol.AskOption{{ID: "proceed", Label: "Reset"}, {ID: "decline", Label: "Keep the run"}}
		case protocol.ControlRequestRequirementChange:
			event.Request.Options = []protocol.AskOption{{ID: "proceed", Label: "Confirm the complete changed requirement"}, {ID: "abort", Label: "Keep the confirmed requirement"}}
			if input.Requirement != nil {
				pkg, intake, changes, e := f.prepareRequirementChange(run, *input.Requirement)
				if e != nil {
					return candidate, e
				}
				candidate.Intake = &intake
				candidate.ReviewDelta = changes
				event.Request.Package = &pkg
				if input.Ask != 0 {
					ask, e := position(run.PendingAsks, input.Ask, "Ask")
					if e != nil {
						return candidate, e
					}
					event.Request.Request = protocol.RequestID(ask.RequestID)
					event.Request.Token = ask.Token
					event.Request.Options = nil
				}
			}
		case protocol.ControlSelectRoute:
			snapshot, e := f.engine.Load()
			if e != nil {
				return candidate, e
			}
			if !snapshot.State.RouteConfirmationDue(f.definition) || snapshot.State.NextWorkflowChoice(f.definition) != protocol.ControlSelectRoute {
				return candidate, fmt.Errorf("initial route confirmation is not due")
			}
			request, e := f.routeRequestPayload(run.MasterRunID != "")
			if e != nil {
				return candidate, e
			}
			event.Request = request
		case protocol.ControlReviewFindingDecision:
			correction, e := correctionFromRun(run, input)
			if e != nil {
				return candidate, e
			}
			option := strings.ToLower(correction.Decision)
			if correction.FindingID != "" {
				option += ":" + correction.FindingID
			}
			event.Request.Options = []protocol.AskOption{{ID: protocol.AskOptionID(option), Label: input.Choice}}
		case protocol.ControlValidation:
			request, e := validationRequestFromRun(run, input.Validation)
			if e != nil {
				return candidate, e
			}
			event.Request.Validation = request
			event.Request.Options = []protocol.AskOption{{ID: "approve", Label: "Approve the displayed action"}, {ID: "decline", Label: "Keep the current obligations"}}
		default:
			return candidate, fmt.Errorf("this request is issued by the engine, not the operator: %s", input.Request)
		}
	} else {
		ask, e := position(run.PendingAsks, input.Ask, "Ask")
		if e != nil {
			return candidate, e
		}
		var choice protocol.AskOptionID
		for _, option := range ask.Options {
			if string(option.ID) == input.Choice {
				choice = option.ID
				break
			}
		}
		// Finding options include program-owned finding identities. The caller names
		// the semantic action; the program binds its selected current finding.
		if ask.Control == protocol.ControlReviewFindingDecision {
			correction, e := correctionFromRun(run, input)
			if strings.HasPrefix(ask.RequestID, "review-finding:") {
				snapshot, err := f.engine.Load()
				if err != nil {
					return candidate, err
				}
				var current bool
				correction, current = snapshot.State.ReviewFindingBinding(ask.RequestID)
				if !current {
					return candidate, fmt.Errorf("finding Ask no longer has its original current binding")
				}
				correction.Decision, correction.Reason = strings.ToUpper(input.Choice), input.Reason
				e = nil
			}
			if e != nil {
				return candidate, e
			}
			option := strings.ToLower(correction.Decision)
			if correction.FindingID != "" {
				option += ":" + correction.FindingID
			}
			for _, o := range ask.Options {
				if strings.EqualFold(string(o.ID), option) {
					choice = o.ID
					break
				}
			}
			event.Decide = &protocol.DecidePayload{Review: &protocol.ReviewDecisionPayload{Correction: &correction}}
		} else {
			event.Decide = &protocol.DecidePayload{}
		}
		if choice == "" {
			return candidate, fmt.Errorf("choice %q is not offered by the current Ask", input.Choice)
		}
		event.Decide.Request, event.Decide.Token, event.Decide.Choice = protocol.RequestID(ask.RequestID), ask.Token, choice
		switch ask.Control {
		case protocol.ControlContinueNode:
			if choice == "approve" {
				p := ask.Continuation
				if p == nil {
					return candidate, fmt.Errorf("节点继续缺少原影响预览")
				}
				work := append([]protocol.RequirementWorkDecision{}, p.Work...)
				if input.Requirement != nil && len(input.Requirement.Work) != 0 {
					original := make([]protocol.RequirementWork, len(work))
					for i, w := range work {
						original[i] = w.Work
					}
					work, e = bindWork(original, input.Requirement.Work)
					if e != nil {
						return candidate, e
					}
				}
				event.Decide.Continuation = &protocol.NodeContinuationDecision{PreviewDigest: p.Digest, Reason: input.Reason, FreshnessToken: ask.Token, Work: work}
				candidate.Continuation = p
			}
		case protocol.ControlConfirmTopology:
			topology := protocol.TopologyDecision{Decision: string(choice), Note: input.Reason}
			if choice == "split" {
				owners := map[string]bool{}
				if run.Review.ReadinessProposal != nil {
					for _, batch := range run.Review.ReadinessProposal.Batches {
						if batch.Owner != "" && batch.Owner != "master-merge" && !owners[batch.Owner] {
							owners[batch.Owner] = true
							topology.Slices = append(topology.Slices, batch.Owner)
						}
					}
				}
				count := len(topology.Slices)
				topology.SplitCount, topology.Parallel = count, input.Parallel
				if run.Validation == nil {
					return candidate, fmt.Errorf("split needs the confirmed acceptance conditions")
				}
				var conditions []string
				for _, req := range run.Validation.Document.Requirements {
					for _, ac := range req.AcceptanceConditions {
						conditions = append(conditions, ac.ID)
					}
				}
				if len(input.Owners) != len(conditions) {
					return candidate, fmt.Errorf("split needs one owner selection for each of the %d acceptance conditions", len(conditions))
				}
				for i, n := range input.Owners {
					owner := "master-merge"
					if n != 0 {
						owner, e = position(topology.Slices, n, "slice owner")
						if e != nil {
							return candidate, e
						}
					}
					topology.ACOwners = append(topology.ACOwners, protocol.ACOwner{AC: conditions[i], Owner: owner})
				}
				plan, e := f.DevelopmentPlan(protocol.RouteDecision{}, topology)
				if e != nil {
					return candidate, e
				}
				candidate.DevelopmentPlan = plan
				if plan != nil {
					topology.DevelopmentPlan = &plan.Confirmation
				}
			}
			event.Decide.Review = &protocol.ReviewDecisionPayload{Topology: &topology}
		case protocol.ControlSelectRoute:
			route := protocol.RouteDecision{Gates: append([]string{}, ask.RouteGates...)}
			snapshot, err := f.engine.Load()
			if err != nil {
				return candidate, err
			}
			configuration, err := configurationLibrary(f.root)(snapshot.State.ConfigurationName())
			if err != nil {
				return candidate, err
			}
			route.Selected = (protocol.ConfigurationSelection{Configuration: configuration}).SelectedGates(route.Gates)
			plan, e := f.DevelopmentPlan(route)
			if e != nil {
				return candidate, e
			}
			candidate.DevelopmentPlan = plan
			if plan != nil {
				route.DevelopmentPlan = &plan.Confirmation
			}
			event.Decide.Review = &protocol.ReviewDecisionPayload{Route: &route}
		case protocol.ControlReviewRoundGrant:
			if choice == "grant" {
				if ask.RoundGrant == nil {
					return candidate, fmt.Errorf("review grant has no current offer")
				}
				event.Decide.Review = &protocol.ReviewDecisionPayload{RoundGrant: &protocol.RoundGrantDecision{Action: ask.RoundGrant.Action, Reason: input.Reason}}
			}
		case protocol.ControlRequestRequirementChange:
			if choice == "proceed" {
				face := run.PendingRequirementAsk
				if face == nil || face.RequestID != ask.RequestID || face.Package == nil {
					return candidate, fmt.Errorf("requirement change needs its complete prepared package")
				}
				p := face.Package
				intake, e := prepareConfirmedIntake(f.root, run.IntakeConfirmationReceipt, true)
				if e != nil {
					return candidate, e
				}
				revision := intake.Revision
				if strings.HasPrefix(p.CandidateRevision, "sha256:") {
					revision = "sha256:" + revision
				}
				if p.Intake == nil || intake.IntakeCandidate.Digest != p.Intake.Digest {
					return candidate, fmt.Errorf("prepared intake materials differ from the pending confirmation package")
				}
				if revision != p.CandidateRevision {
					return candidate, fmt.Errorf("prepared requirement bytes differ from the pending confirmation package")
				}
				candidate.Intake = &intake
				base, e := f.confirmedIntake(run)
				if e != nil {
					return candidate, e
				}
				var digest string
				candidate.ReviewDelta, digest = materialDelta(base, intake)
				if p.Source != protocol.RequirementSourceReset && digest != p.DeltaDigest {
					return candidate, fmt.Errorf("prepared difference differs from the pending confirmation package")
				}
				event.Decide.Requirement = &protocol.RequirementDecisionPayload{Intake: p.Intake, Coverage: p.Coverage, BaseRevision: face.BaseRevision, CandidateRevision: p.CandidateRevision, DeltaDigest: p.DeltaDigest, ImpactDigest: p.ImpactDigest, Source: p.Source, Classification: p.Classification, RedoProductReview: p.RedoProductReview, RedoStartReadiness: p.RedoStartReadiness, RedoTopology: p.RedoTopology, RedoRoute: p.RedoRoute, WorkDecisions: p.WorkDecisions, Children: p.Children, Impact: p.Impact, ResetRequestID: p.ResetRequestID, FindingDigest: p.FindingDigest, Reason: input.Reason}
			}
		case protocol.ControlReset:
			if choice == "proceed" {
				snap, e := f.engine.Load()
				if e != nil {
					return candidate, e
				}
				preview := snap.State.PendingAsks[ask.RequestID].Reset
				if preview == nil {
					return candidate, fmt.Errorf("reset Ask has no preservation preview")
				}
				candidate.Reset = preview
				event.Decide.Reset = &protocol.ResetDecision{PreviewDigest: preview.Digest, Reason: input.Reason}
			}
		case protocol.ControlValidation:
			if choice != "decline" {
				if ask.Validation == nil {
					return candidate, fmt.Errorf("validation Ask has no current facts")
				}
				v := input.Validation
				if v == nil {
					v = &ValidationControlInput{}
				}
				obligations, e := selectStrings(ask.Validation.Obligations, v.Obligations, "obligation")
				if e != nil {
					return candidate, e
				}
				event.Decide.Validation = &protocol.ValidationDecision{Digest: ask.Validation.Digest, StateRevision: run.Revision, Reason: input.Reason, Obligations: obligations, Remedy: v.Remedy}
			}
		}
	}
	event.ID = protocol.EventID("control:" + controlDigest(struct {
		Run      string
		Revision uint64
		Event    protocol.Event
	}{run.RunID, run.Revision, event}))
	if event.Request != nil && event.Request.Control == protocol.ControlSelectRoute {
		var err error
		event, err = protocol.NewRouteRequestEvent(event.ID, event.Request.RouteGates, event.Request.Options...)
		if err != nil {
			return candidate, err
		}
	} else if err := event.Validate(); err != nil {
		return candidate, err
	}
	candidate.Event = event
	var previewErr error
	candidate.FullTestInvocation, previewErr = f.fullTestInvocation(candidate)
	if previewErr != nil {
		return candidate, previewErr
	}
	return candidate, nil
}

// SubmitControl binds the saved original event to its project and run, then
// delegates replay, freshness and authorization to the original Submit owner.
func (f *Facade) SubmitControl(candidate ControlCandidate, confirmation ...func(any) error) (protocol.Acceptance, Run, error) {
	return f.submitControl(candidate, false, confirmation...)
}

// SubmitUserControl is used by the panel and interactive terminal after a user
// explicitly initiates the displayed operation. The callback presents its exact
// candidate and reads the user's response independently of host permission mode.
func (f *Facade) SubmitUserControl(candidate ControlCandidate, confirm func(any) error) (protocol.Acceptance, Run, error) {
	if confirm == nil {
		return protocol.Acceptance{}, Run{}, fmt.Errorf("USER_CONTROL_REQUIRED: direct user interaction is unavailable")
	}
	return f.submitControl(candidate, true, confirm)
}

func (f *Facade) UserControlRequired(candidate ControlCandidate) (bool, error) {
	if _, recorded, err := f.recordedEvent(candidate.Event); err != nil || recorded {
		return false, err
	}
	snapshot, err := f.engine.Load()
	if err != nil {
		return false, err
	}
	return snapshot.State.UserControlRequired(candidate.Event), nil
}

func (f *Facade) submitControl(candidate ControlCandidate, userControl bool, confirmation ...func(any) error) (protocol.Acceptance, Run, error) {
	if candidate.Run.RunID != f.runID || !vcs.SamePath(candidate.Root, f.root) {
		return protocol.Acceptance{}, Run{}, fmt.Errorf("confirmation belongs to a different project or run")
	}
	if candidate.Event.Request == nil && candidate.Event.Decide == nil && (candidate.Event.Observation == nil || candidate.Event.Observation.Review == nil) {
		return protocol.Acceptance{}, Run{}, fmt.Errorf("confirmation contains no program-generated control")
	}
	_, recorded, err := f.recordedEvent(candidate.Event)
	if err != nil {
		return protocol.Acceptance{}, Run{}, err
	}
	snapshot, err := f.engine.Load()
	if err != nil {
		return protocol.Acceptance{}, Run{}, err
	}
	protected := snapshot.State.UserControlRequired(candidate.Event)
	if !recorded && protected && !userControl {
		return protocol.Acceptance{}, Run{}, fmt.Errorf("USER_CONTROL_REQUIRED: initiate and confirm this operation in the panel or interactive terminal; an agent cannot request its confirmation")
	}
	if !recorded {
		preview, err := f.fullTestInvocation(candidate)
		if err != nil {
			return protocol.Acceptance{}, Run{}, err
		}
		if controlDigest(preview) != controlDigest(candidate.FullTestInvocation) {
			return protocol.Acceptance{}, Run{}, fmt.Errorf("full test confirmation differs from its original executable request")
		}
	}
	if request := candidate.Event.Request; request != nil && request.Package != nil && request.Package.Intake != nil {
		digest, err := IntakeDigest(*request.Package.Intake)
		if err != nil || candidate.Intake == nil || digest != candidate.Intake.IntakeCandidate.Digest {
			return protocol.Acceptance{}, Run{}, fmt.Errorf("requirement package differs from its complete material preview")
		}
		if !recorded {
			if err := validateArtifactBindings(f.root, candidate.Intake.IntakeCandidate); err != nil {
				return protocol.Acceptance{}, Run{}, err
			}
		}
	}
	if decision := candidate.Event.Decide; decision != nil && decision.Requirement != nil && decision.Choice == "proceed" {
		if candidate.Intake == nil || candidate.Intake.Revision != strings.TrimPrefix(decision.Requirement.CandidateRevision, "sha256:") || candidate.Intake.IntakeCandidate.RequirementRevision != candidate.Intake.Revision {
			return protocol.Acceptance{}, Run{}, fmt.Errorf("requirement confirmation lacks its original complete intake binding")
		}
		if decision.Requirement.Intake == nil {
			return protocol.Acceptance{}, Run{}, fmt.Errorf("requirement confirmation lacks its complete material package")
		}
		materialDigest, err := IntakeDigest(*decision.Requirement.Intake)
		if err != nil || materialDigest != candidate.Intake.IntakeCandidate.Digest {
			return protocol.Acceptance{}, Run{}, fmt.Errorf("requirement confirmation differs from its complete material package")
		}
		if err := validateConfirmation(candidate.Intake.IntakeCandidate); err != nil {
			return protocol.Acceptance{}, Run{}, err
		}
		if candidate.Intake.RequirementDocument == nil {
			return protocol.Acceptance{}, Run{}, fmt.Errorf("requirement confirmation lacks its original full projection")
		}
		projection, err := requirement.ParseRequirementProjection(candidate.Intake.IntakeCandidate.RequirementSource, []byte(candidate.Intake.Content))
		if err != nil || projection.ContentDigest != candidate.Intake.Revision || controlDigest(projection) != controlDigest(candidate.Intake.RequirementDocument) {
			return protocol.Acceptance{}, Run{}, fmt.Errorf("requirement confirmation content differs from its original revision or projection")
		}
		digest, err := IntakeDigest(candidate.Intake.IntakeCandidate)
		if err != nil || digest != candidate.Intake.IntakeCandidate.Digest {
			return protocol.Acceptance{}, Run{}, fmt.Errorf("requirement confirmation intake digest differs")
		}
		if !recorded {
			if err := validateArtifactBindings(f.root, candidate.Intake.IntakeCandidate); err != nil {
				return protocol.Acceptance{}, Run{}, err
			}
		}
		candidate.Event = candidate.Event.WithRequirementDocument(candidate.Intake.Content)
	}
	var pkg *protocol.RequirementDecisionPackage
	if candidate.Event.Request != nil {
		pkg = candidate.Event.Request.Package
	}
	if decision := candidate.Event.Decide; decision != nil && decision.Requirement != nil {
		r := decision.Requirement
		pkg = &protocol.RequirementDecisionPackage{Source: r.Source, DeltaDigest: r.DeltaDigest}
	}
	if !recorded && pkg != nil && pkg.Source != protocol.RequirementSourceReset && candidate.Intake != nil {
		base, err := f.confirmedIntake(candidate.Run)
		if err != nil {
			return protocol.Acceptance{}, Run{}, err
		}
		changes, digest := materialDelta(base, *candidate.Intake)
		if digest != pkg.DeltaDigest || controlDigest(changes) != controlDigest(candidate.ReviewDelta) {
			return protocol.Acceptance{}, Run{}, fmt.Errorf("requirement confirmation differs from its complete original difference")
		}
	}
	confirmed := ""
	if !recorded && (candidate.Event.Decide != nil || protected) {
		if len(confirmation) != 1 || confirmation[0] == nil {
			return protocol.Acceptance{}, Run{}, fmt.Errorf("NATIVE_CONFIRMATION_UNAVAILABLE: a user decision requires confirmation from the current host")
		}
		if err := confirmation[0](candidate); err != nil {
			return protocol.Acceptance{}, Run{}, err
		}
		confirmed = candidate.Confirmation
	}
	if protected && userControl {
		expected, err := candidate.Event.Digest()
		if err != nil {
			return protocol.Acceptance{}, Run{}, err
		}
		return f.submit(candidate.Event, "USER_INTERACTION", func(event protocol.Event) error {
			actual, err := event.Digest()
			if err != nil || actual != expected {
				return fmt.Errorf("user confirmation differs from its original control event")
			}
			return nil
		})
	}
	return f.submit(candidate.Event, confirmed)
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

func bindWork(work []protocol.RequirementWork, choices []WorkChoice) ([]protocol.RequirementWorkDecision, error) {
	if len(work) != len(choices) {
		return nil, fmt.Errorf("decide each of the %d current work obligations", len(work))
	}
	out := make([]protocol.RequirementWorkDecision, len(work))
	for i, w := range work {
		out[i] = protocol.RequirementWorkDecision{Work: w, Disposition: choices[i].Disposition, Reason: choices[i].Reason}
	}
	return out, nil
}

func (f *Facade) prepareRequirementChange(run Run, input RequirementChangeInput) (protocol.RequirementDecisionPackage, IntakePreview, []MaterialDelta, error) {
	intake, e := prepareConfirmedIntake(f.root, run.IntakeConfirmationReceipt, true)
	if e != nil {
		return protocol.RequirementDecisionPackage{}, intake, nil, e
	}
	revision := intake.Revision
	if strings.HasPrefix(run.Review.RequirementRevision, "sha256:") {
		revision = "sha256:" + revision
	}
	p := protocol.RequirementDecisionPackage{Intake: &intake.IntakeCandidate, CandidateRevision: revision, Classification: input.Classification, Source: protocol.RequirementSourceUserInitiated, Impact: &input.Impact}
	base, e := f.confirmedIntake(run)
	if e != nil {
		return p, intake, nil, e
	}
	changes, digest := materialDelta(base, intake)
	p.DeltaDigest = digest
	p.ImpactDigest = controlDigest(input.Impact)
	for _, name := range input.Redo {
		switch name {
		case "product-review":
			p.RedoProductReview = true
		case "start-readiness":
			p.RedoStartReadiness = true
		case "topology":
			p.RedoTopology = true
		case "route":
			p.RedoRoute = true
		default:
			return p, intake, nil, fmt.Errorf("unknown requirement redo choice %q", name)
		}
	}
	p.WorkDecisions, e = bindWork(run.RequirementWork, input.Work)
	if e != nil {
		return p, intake, nil, e
	}
	if len(run.RequirementChildren) != len(input.Children) {
		return p, intake, nil, fmt.Errorf("decide every current child")
	}
	for i, original := range run.RequirementChildren {
		choice := input.Children[i]
		work := make([]protocol.RequirementWork, len(original.WorkDecisions))
		for j, w := range original.WorkDecisions {
			work[j] = w.Work
		}
		original.WorkDecisions, e = bindWork(work, choice.Work)
		if e != nil {
			return p, intake, nil, e
		}
		original.ReceiptDisposition, original.CandidateDisposition, original.RouteDisposition, original.Reason = choice.Receipt, choice.Candidate, choice.Route, choice.Reason
		p.Children = append(p.Children, original)
	}
	if input.Finding != 0 {
		action, e := position(run.Review.Actions, input.Review, "review")
		if e != nil {
			return p, intake, nil, e
		}
		cand, e := position(action.Candidates, input.Candidate, "candidate")
		if e != nil {
			return p, intake, nil, e
		}
		finding, e := position(cand.Findings, input.Finding, "finding")
		if e != nil {
			return p, intake, nil, e
		}
		p.FindingDigest = finding.Digest
		p.Source = protocol.RequirementSourceReviewFindingP2
		if finding.Severity == "P0" || finding.Severity == "P1" {
			p.Source = protocol.RequirementSourceReviewFindingP1
		}
	}
	snap, e := f.engine.Load()
	if e != nil {
		return p, intake, nil, e
	}
	for id, d := range snap.State.Decisions {
		if d.Reset != nil && d.Reset.Applied && !d.Reset.Confirmed {
			p.Source = protocol.RequirementSourceReset
			p.ResetRequestID = id
			break
		}
	}
	return p, intake, changes, nil
}

func validationRequestFromRun(run Run, input *ValidationControlInput) (*protocol.ValidationRequest, error) {
	if input == nil || run.Validation == nil {
		return nil, fmt.Errorf("validation request needs its semantic choice and an active pipeline")
	}
	out := &protocol.ValidationRequest{Kind: input.Kind, Mode: input.Mode, Category: input.Category, Remedies: input.Remedies}
	if input.Kind == protocol.CheckFullTests {
		check, err := position(FullTestChecks(run), input.Target, "完整测试调用")
		if err != nil {
			return nil, err
		}
		out.Target = check.ActionID
		return out, nil
	}
	if len(run.Validation.Waves) > 0 {
		wave := run.Validation.Waves[len(run.Validation.Waves)-1]
		out.Target = wave.ID
		out.Binding = protocol.WorkBinding{RequirementRevision: wave.RequirementRevision, Generation: wave.Generation, Candidate: wave.Candidate.Identity, WaveID: wave.ID}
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
