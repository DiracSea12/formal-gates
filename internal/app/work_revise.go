package app

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/requirement"
)

const (
	WorkRevise = "REVISE"
	// RevisionProceed adopts the prepared revision.
	RevisionProceed = "proceed"
)

// RevisionStatement answers one listed correction, or the user's own request,
// with the edit made for it and whether that edit changed the meaning. For the
// development plan it states whether the findings or the user's note asked for
// another plan.
type RevisionStatement struct {
	Change         string   `json:"change"`
	MeaningChanged *bool    `json:"meaningChanged,omitempty"`
	Meaning        string   `json:"meaning,omitempty"`
	Points         []string `json:"points,omitempty"`
	PlanChanged    *bool    `json:"planChanged,omitempty"`
}

// ReviewCorrectionFace is an adopted finding whose revision is still owed.
type ReviewCorrectionFace struct {
	Action string `json:"action"`
	ReviewFindingFace
}

func (correction ReviewCorrectionFace) Blocking() bool {
	return correction.Severity == "P0" || correction.Severity == "P1"
}

// RevisionPrompt is the packaged instruction for editing the confirmed materials.
func (f *Application) RevisionPrompt() (string, error) {
	prompt, err := os.ReadFile(filepath.Join(f.admission.Target, "prompts", "actions", "requirement-edit.md"))
	return string(prompt), err
}

// revisionDigest identifies what the pending revision has to carry out.
// The severity of a finding decides what its answer has to state.
func (run Run) revisionDigest() string {
	var owed []string
	for _, correction := range run.ReviewCorrections {
		owed = append(owed, correction.Digest+" "+correction.Severity)
	}
	if plan := run.Review.PlanRevision; plan != nil {
		owed = append(owed, plan.Action)
	}
	if len(owed) == 0 {
		owed = append(owed, run.PendingRequirementAsk.RequestID)
	}
	return definition.Digest([]byte(strings.Join(owed, "\n")))
}

// revisionsOwed lists what the answer to the pending revision has to state in
// order: whether each entry changes the meaning by rule, and whether the
// development plan follows them.
func (run Run) revisionsOwed() (blocking []bool, plan bool) {
	for _, correction := range run.ReviewCorrections {
		blocking = append(blocking, correction.Blocking())
	}
	plan = run.Review.PlanRevision != nil
	if len(blocking) == 0 && !plan {
		blocking = append(blocking, false)
	}
	return blocking, plan
}

func (run Run) correctionsOwed(state *workflow.State) []ReviewCorrectionFace {
	var corrections []ReviewCorrectionFace
	for source := range state.PendingReviewCorrections() {
		for _, action := range run.Review.Actions {
			if action.Action == string(source.Action) {
				finding := action.Candidates[source.CandidatePosition-1].Findings[source.FindingPosition-1]
				corrections = append(corrections, ReviewCorrectionFace{Action: action.Action, ReviewFindingFace: finding})
			}
		}
	}
	return corrections
}

// supplySuggestions completes the corrections whose remedy was supplied after
// the report, when the finding was shown to the user.
func (f *Application) supplySuggestions(run *Run, state *workflow.State) error {
	if !slices.ContainsFunc(run.ReviewCorrections, func(correction ReviewCorrectionFace) bool { return correction.Evidence.SuggestedChange == "" }) {
		return nil
	}
	saved, err := f.originalControlCandidates(*run, func(candidate ControlCandidate) bool { return candidate.SuggestedChange != "" }, false)
	if err != nil {
		return err
	}
	for _, candidate := range saved {
		source, _ := state.ReviewFindingBinding(string(candidate.Event.Decide.Request))
		for i := range run.ReviewCorrections {
			if correction := &run.ReviewCorrections[i]; correction.Action == string(source.Action) && correction.ID == source.FindingID && correction.Evidence.SuggestedChange == "" {
				correction.Evidence.SuggestedChange = candidate.SuggestedChange
			}
		}
	}
	return nil
}

// requestReviewRevision opens the one revision that carries out every adopted
// finding. The user's adoption already asked for it.
func (f *Application) requestReviewRevision(snapshot workflow.Snapshot) (bool, error) {
	_, _, admitted, err := f.submit(workflow.ReviewRevisionRequest(snapshot.Revision), "", false)
	return admitted, err
}

// pendingRevision prepares the latest answer to the pending revision again.
// Materials edited or findings decided anew since that answer need a new one.
func (f *Application) pendingRevision(run Run) (*ControlCandidate, error) {
	pending := run.PendingRequirementAsk
	if pending == nil || pending.Package != nil {
		return nil, nil
	}
	saved, err := f.originalControlCandidates(run, func(candidate ControlCandidate) bool {
		request := candidate.Event.Request
		return request != nil && string(request.Request) == pending.RequestID && candidate.Input.Requirement != nil && len(candidate.Input.Requirement.Revisions) != 0 &&
			candidate.Run.revisionDigest() == run.revisionDigest()
	}, false)
	if err != nil || len(saved) == 0 {
		return nil, err
	}
	answer := saved[len(saved)-1]
	snapshot, err := f.engine.Load()
	if err != nil {
		return nil, err
	}
	current, err := f.currentIntake(snapshot.State)
	if err != nil || current.IntakeCandidate.Digest != answer.Event.Request.Package.Intake.Digest {
		return nil, nil
	}
	answer.Input.Ask = run.requirementAskPosition()
	revision, err := f.prepareControl(answer.Input, run)
	return &revision, err
}

func (run Run) requirementAskPosition() int {
	return slices.IndexFunc(run.PendingAsks, func(ask PendingAskFace) bool {
		return ask.RequestID == run.PendingRequirementAsk.RequestID
	}) + 1
}

// bindRevision turns the answers into the source, classification and changed
// meaning of the revision. A P0/P1 changes the meaning by rule, so its points
// come from the text; every other entry names its own.
func (run Run) bindRevision(pkg *workflow.RequirementDecisionPackage, statements []RevisionStatement, base, candidate *requirement.FrozenRequirementProjection) error {
	corrections, planOwed := run.ReviewCorrections, run.Review.PlanRevision != nil
	known := map[string]bool{}
	for _, document := range []*requirement.FrozenRequirementProjection{base, candidate} {
		if document == nil {
			continue
		}
		points, _ := requirement.ProjectPoints(*document)
		for _, id := range requirement.PointIDs(points) {
			known[id] = true
		}
	}
	impact := &workflow.RequirementImpact{}
	pkg.Impact, pkg.Classification = impact, workflow.RequirementClassificationPreserved
	if len(corrections) != 0 || planOwed {
		pkg.Source = workflow.RequirementSourceReviewFindingP2
	}
	var planChange string
	if planOwed {
		last := len(statements) - 1
		pkg.PlanChanged, planChange = statements[last].PlanChanged, strings.TrimSpace(statements[last].Change)
		statements = statements[:last]
	}
	for i, statement := range statements {
		change := strings.TrimSpace(statement.Change)
		if len(corrections) != 0 && corrections[i].Blocking() {
			pkg.Source, pkg.Classification = workflow.RequirementSourceReviewFindingP1, workflow.RequirementClassificationChanged
			reworded, _ := changedRequirementPoints(base, candidate)
			impact.ChangedPoints = append(impact.ChangedPoints, reworded...)
		} else if *statement.MeaningChanged {
			for _, id := range statement.Points {
				if !known[id] {
					return fmt.Errorf("findings 第 %d 项：points 中的 %s 不是需求文件里的验收条件编号", i+1, id)
				}
			}
			pkg.Classification = workflow.RequirementClassificationChanged
			impact.ChangedPoints = append(impact.ChangedPoints, statement.Points...)
			change = fmt.Sprintf("%s\n含义变化：%s（涉及 %s）", change, strings.TrimSpace(statement.Meaning), strings.Join(statement.Points, "、"))
		}
		if len(corrections) != 0 {
			pkg.FindingDigests = append(pkg.FindingDigests, corrections[i].Digest)
		}
		impact.ChangedItems = append(impact.ChangedItems, change)
	}
	if pkg.PlanChanged != nil && *pkg.PlanChanged {
		impact.ChangedItems = append(impact.ChangedItems, planChange)
	}
	return nil
}
