package workflow

import (
	"cmp"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"formal-gates/internal/engine/qa"
)

// CaseStanding is what holds for one place of a case set.
type CaseStanding string

const (
	// CasePending places are owed a judgment.
	CasePending CaseStanding = "PENDING"
	// CaseCarried places keep the approval they have.
	CaseCarried CaseStanding = "CARRIED"
	// CaseOpen places were rejected and wait for a revised design.
	CaseOpen CaseStanding = "OPEN"
	// CaseWaived places were rejected and judged to stay unverified.
	CaseWaived CaseStanding = "WAIVED"
)

// CasePosition is one place of a case set with what holds for it. Decision is
// the conclusion in force; a pending place has none.
type CasePosition struct {
	Group    qa.ReviewGroup
	ID       string
	Standing CaseStanding
	Decision qa.ReviewDecision
}

// casePositions states what holds for every place of a case set. Issuing,
// freezing, the round limit, the revision scope and the final result
// all follow from it.
//
// An approval lasts until the reviewed design or the meaning of its acceptance
// points changes, a rejection until the design is submitted again or the text of
// its points changes, and a judgment that settled it until that meaning changes.
// A shared step ends with the cases that use it and stands again with them.
func (s *State) casePositions(mode qa.ReviewKind) []CasePosition {
	set := s.Validation.Sets[mode]
	if set == nil {
		return nil
	}
	last := set.lastReview()
	var evidence map[string][]qa.CandidateReviewContent
	if qa.NeedsReviewEvidence(mode, set.Candidate, set.ReviewHistory) {
		evidence = candidateReviewEvidence(s.acceptedCandidateReceipts())
	}
	reworded, changed := s.pointsRevisedSince(last)
	issued := s.caseReviewIssued(mode)
	owed := s.reassigned(mode)
	var positions []CasePosition
	for _, group := range qa.ReviewGroups() {
		for _, id := range set.Manifest.ReviewIDs(group) {
			position := CasePosition{Group: group, ID: id, Standing: CasePending}
			points := append(set.Manifest.PointsOf(group, id), last.Manifest.PointsOf(group, id)...)
			row, judged := last.Review.Decision(group, id)
			settled := s.settledRuling(mode, group, id)
			switch {
			case !judged || containsAny(points, changed):
			case group == qa.ReviewSource && slices.ContainsFunc(owed[id], func(ruling qa.CaseRuling) bool { return ruling.Revision > issued }):
			case settled != nil:
				// A ruling other than a dismissal leaves the place unverified by
				// this kind of case; a deferred one is verified by no kind.
				position.Standing = CaseCarried
				row = qa.ReviewDecision{ID: id, Status: qa.StatusPass, Reason: settled.Reason}
				row.Waived = settled.Decision != FindingDismissed
				if settled.Decision == FindingDeferred {
					position.Standing = CaseWaived
					row.Status = qa.StatusFail
				}
			case s.stepUnneeded(mode, group, id):
				// The judgments of its cases account for what stays unverified.
				position.Standing = CaseCarried
				row = qa.ReviewDecision{ID: id, Status: qa.StatusPass, Reason: "用到它的用例都已裁决为不由本类用例验证", Waived: true}
			case row.Waived:
				// It rested on judgments that no longer hold.
			case row.Status == qa.StatusPass:
				if last.StillJudges(set.Manifest, set.Candidate, group, id, evidence) {
					position.Standing = CaseCarried
				}
			case set.Status != validationReview && !containsAny(points, reworded) && concludes(last, group, id):
				position.Standing = CaseOpen
			}
			if position.Standing != CasePending {
				position.Decision = row
			}
			positions = append(positions, position)
		}
	}
	return positions
}

// lastReview is the latest review of the case set, or an empty one that judges
// no place.
func (set *CaseSet) lastReview() qa.CaseReviewEvidence {
	if len(set.ReviewHistory) == 0 {
		return qa.CaseReviewEvidence{}
	}
	return set.ReviewHistory[len(set.ReviewHistory)-1]
}

// concludes reports whether a review settles anything on a place. It settles
// nothing on a case while it rejects a shared step that the case uses.
func concludes(reviewed qa.CaseReviewEvidence, group qa.ReviewGroup, id string) bool {
	return group != qa.ReviewCase || !slices.ContainsFunc(reviewed.Review.SharedStepDecisions, func(step qa.ReviewDecision) bool {
		rejected := step.Status == qa.StatusFail && !step.Waived
		return rejected && slices.Contains(reviewed.Manifest.CasesOf(qa.ReviewSharedStep, step.ID), id)
	})
}

func containsAny(values, wanted []string) bool {
	return slices.ContainsFunc(values, func(value string) bool { return slices.Contains(wanted, value) })
}

// pointsRevisedSince lists the acceptance points the confirmations after a
// review changed: every one whose text changed, and those whose meaning did.
func (s *State) pointsRevisedSince(reviewed qa.CaseReviewEvidence) (reworded, changed []string) {
	for i := len(s.RequirementRevisions) - 1; i >= 0 && s.RequirementRevisions[i].Revision != reviewed.Manifest.Binding.RequirementRevision; i-- {
		if impact := s.RequirementRevisions[i].Impact; impact != nil {
			reworded, changed = append(reworded, impact.RewordedPoints...), append(changed, impact.ChangedPoints...)
		}
	}
	return append(reworded, changed...), changed
}

// caseReviewIssued is the revision that issued the latest review by a reviewer.
func (s *State) caseReviewIssued(mode qa.ReviewKind) uint64 {
	for _, reviewed := range slices.Backward(s.Validation.Sets[mode].ReviewHistory) {
		if !reviewed.Executed {
			return s.DispatchIssueRevisions[s.caseReviewSource(reviewed).ActionID]
		}
	}
	return 0
}

// caseReviewSource is the accepted result that recorded a review.
func (s *State) caseReviewSource(recorded qa.CaseReviewEvidence) WorkerResult {
	var source WorkerResult
	for action, result := range s.Results {
		v := result.Validation
		if v == nil || result.FailureClass != "" || v.Review == nil || v.Binding.Candidate != recorded.Candidate || !reflect.DeepEqual(*v.Review, recorded.Review) {
			continue
		}
		if source.ActionID == "" || s.DispatchIssueRevisions[action] > s.DispatchIssueRevisions[source.ActionID] {
			source = result
		}
	}
	return source
}

// reviewOf builds a review result from the conclusions of the given kinds.
func (set *CaseSet) reviewOf(positions []CasePosition, standings ...CaseStanding) *qa.ReviewResult {
	result := &qa.ReviewResult{Binding: set.Manifest.Binding, Scope: set.lastReview().Review.Scope}
	for _, position := range positions {
		if slices.Contains(standings, position.Standing) {
			rows := result.Decisions(position.Group)
			*rows = append(*rows, position.Decision)
		}
	}
	result.SetStatus = result.Verdict()
	return result
}

// carriedCaseReview holds the conclusions a review takes over instead of
// judging those places again.
func (s *State) carriedCaseReview(mode qa.ReviewKind) *qa.ReviewResult {
	carried := s.Validation.Sets[mode].reviewOf(s.casePositions(mode), CaseCarried, CaseWaived)
	for _, group := range qa.ReviewGroups() {
		rows := *carried.Decisions(group)
		for i := range rows {
			rows[i].Inherited = true
		}
	}
	return carried
}

// openCaseReview holds the approvals and the findings a revised design has to
// answer. It is nil while no finding waits for an answer.
func (s *State) openCaseReview(mode qa.ReviewKind) *qa.ReviewResult {
	open := s.Validation.Sets[mode].reviewOf(s.casePositions(mode), CaseCarried, CaseOpen)
	for _, group := range qa.ReviewGroups() {
		rows := *open.Decisions(group)
		for i := range rows {
			if rows[i].Status == qa.StatusPass && s.Validation.Sets[mode].lastReview().Answer(group, rows[i].ID) != nil {
				rows[i].SuggestedChange = ""
			}
		}
	}
	if len(open.Findings()) != 0 {
		return open
	}
	return nil
}

// ApprovedCaseReview is the review a case set is executed under: every place was
// approved, or judged to stay unverified. It is nil while any place is owed more.
func (s *State) ApprovedCaseReview(mode qa.ReviewKind) *qa.ReviewResult {
	positions := s.casePositions(mode)
	if slices.ContainsFunc(positions, func(position CasePosition) bool {
		return position.Standing == CasePending || position.Standing == CaseOpen
	}) {
		return nil
	}
	return s.Validation.Sets[mode].reviewOf(positions, CaseCarried, CaseWaived)
}

// settleCaseReview moves a case set on to what its places are owed. Rejections in
// force and unanswered suggestions keep it with design, places without a
// conclusion send it to review, and otherwise it is frozen.
func (s *State) settleCaseReview(mode qa.ReviewKind) bool {
	set := s.Validation.Sets[mode]
	changed := false
	if last := set.lastReview(); set.Status == validationDraft && len(set.AffectedCases) == 0 && last.Review.Verdict() == qa.StatusFail &&
		set.Manifest.SameCases(last.Manifest) && s.openCaseReview(mode) == nil {
		set.Status, set.Candidate, changed = validationReview, last.Candidate, true
	}
	switch set.Status {
	case validationReview:
		if s.ApprovedCaseReview(mode) != nil && s.openCaseReview(mode) != nil {
			set.reopen(nil)
			return true
		}
		if mode == qa.ReviewWhitebox && set.Candidate == "" {
			return changed
		}
		if set.Review = s.ApprovedCaseReview(mode); set.Review == nil {
			return changed
		}
		set.AffectedCases = nil
	default:
		return changed
	}
	set.Status = validationFrozen
	return true
}

// caseFindingID names a place of a case set within the run.
func caseFindingID(mode qa.ReviewKind, group qa.ReviewGroup, id string) string {
	return strings.Join([]string{string(mode), string(group), id}, ":")
}

// settledRuling is the ruling that ended the finding on a place. It holds until
// the place is rejected again, the meaning of the acceptance points changes or
// the user reopens the design.
func (s *State) settledRuling(mode qa.ReviewKind, group qa.ReviewGroup, id string) *qa.CaseRuling {
	_, reopened := s.designReopening(mode)
	for _, reviewed := range slices.Backward(s.Validation.Sets[mode].ReviewHistory) {
		ruling := reviewed.Ruling(group, id)
		if ruling == nil || !settlesPlace(ruling.Decision) {
			if row, _ := reviewed.Review.Decision(group, id); row.Status == qa.StatusFail && !row.Waived && concludes(reviewed, group, id) {
				return nil
			}
			continue
		}
		if _, changed := s.pointsRevisedSince(reviewed); ruling.Revision <= reopened || containsAny(reviewed.Manifest.PointsOf(group, id), changed) {
			return nil
		}
		return ruling
	}
	return nil
}

// stepUnneeded reports a shared step whose cases were all judged to be left to
// another kind or unverified, so that nothing of this kind runs it.
func (s *State) stepUnneeded(mode qa.ReviewKind, group qa.ReviewGroup, id string) bool {
	if group != qa.ReviewSharedStep {
		return false
	}
	cases := s.Validation.Sets[mode].Manifest.CasesOf(group, id)
	return len(cases) != 0 && !slices.ContainsFunc(cases, func(id string) bool {
		ruling := s.settledRuling(mode, qa.ReviewCase, id)
		return ruling == nil || ruling.Decision == FindingDismissed
	})
}

// rejectedReviews lists the reviews that rejected a place under the current text
// of its acceptance points without ending the finding, latest first. An approval
// that the execution then disproved does not end them.
func (s *State) rejectedReviews(mode qa.ReviewKind, group qa.ReviewGroup, id string) []qa.CaseReviewEvidence {
	var rejected []qa.CaseReviewEvidence
	disproved := false
	for _, reviewed := range slices.Backward(s.Validation.Sets[mode].ReviewHistory) {
		if !concludes(reviewed, group, id) {
			continue
		}
		reworded, _ := s.pointsRevisedSince(reviewed)
		row, _ := reviewed.Review.Decision(group, id)
		if disproved && row.Status == qa.StatusPass {
			disproved = false
			continue
		}
		if row.Status != qa.StatusFail || row.Waived || containsAny(reviewed.Manifest.PointsOf(group, id), reworded) {
			break
		}
		if ruling := reviewed.Ruling(group, id); ruling != nil && settlesPlace(ruling.Decision) {
			break
		}
		rejected = append(rejected, reviewed)
		disproved = reviewed.Executed
	}
	return rejected
}

// CaseDispute is a place rejected up to the limit, with what the judgment needs.
type CaseDispute struct {
	Mode     qa.ReviewKind         `json:"mode"`
	Position CasePosition          `json:"position"`
	Number   int                   `json:"number"`
	Manifest qa.AcceptanceManifest `json:"manifest"`
	Exchange []qa.CaseExchange     `json:"exchange"`
	// Decisions are the judgments still open for this place.
	Decisions []string `json:"decisions"`
}

// caseDisputes lists the places of a case set that wait for a judgment. A place
// whose method was replaced by an earlier judgment is not offered that again,
// nor is a second revision of the requirement. A case that cannot run is never
// passed over.
func (s *State) caseDisputes(mode qa.ReviewKind) []CaseDispute {
	set := s.Validation.Sets[mode]
	if set == nil || s.caseSetWaiver(mode) != "" {
		return nil
	}
	var disputes []CaseDispute
	numbers := map[qa.ReviewGroup]int{}
	for _, position := range s.casePositions(mode) {
		numbers[position.Group]++
		if position.Standing != CaseOpen {
			continue
		}
		rejected := s.rejectedReviews(mode, position.Group, position.ID)
		latest := set.lastReview().Ruling(position.Group, position.ID)
		if len(rejected) < s.qaRoundLimit(mode) || latest != nil && latest.Decision == FindingNew {
			continue
		}
		decisions := []string{FindingDismissed, FindingRequirement, FindingNew, FindingReassigned, FindingDeferred}
		if s.laterKind(mode) == "" {
			decisions = slices.DeleteFunc(decisions, func(decision string) bool { return decision == FindingReassigned })
		}
		if set.lastReview().Executed {
			decisions = slices.DeleteFunc(decisions, func(decision string) bool { return decision == FindingDismissed })
		}
		for _, reviewed := range rejected {
			for _, ruling := range reviewed.Rulings {
				if ruling.Group == position.Group && ruling.ID == position.ID {
					decisions = slices.DeleteFunc(decisions, func(decision string) bool { return decision == ruling.Decision })
				}
			}
		}
		disputes = append(disputes, CaseDispute{Mode: mode, Position: position, Number: numbers[position.Group], Manifest: set.Manifest,
			Exchange: qa.Exchange(set.ReviewHistory, position.Group, position.ID), Decisions: decisions})
	}
	return disputes
}

// returnSettled reports a returned failure whose place later judgments settled.
func (s *State) returnSettled(target *ValidationTarget, f *ValidationFinding, a FindingResolution) bool {
	place := f.returnedPlace(a)
	for _, group := range qa.ReviewGroups() {
		id, found := strings.CutPrefix(place, qa.ReviewPlace(group, ""))
		if found {
			return s.settledRuling(target.caseKind(), group, id) != nil || s.stepUnneeded(target.caseKind(), group, id)
		}
	}
	return false
}

// RuledCase is a judgment of a place of a case set, or of a check or unfinished
// work, as the user reads it.
type RuledCase struct {
	// Work marks a check or unfinished work; its decisions mean something else.
	Work     bool          `json:"work,omitempty"`
	Name     string        `json:"name"`
	Finding  string        `json:"finding"`
	Ruling   qa.CaseRuling `json:"ruling"`
	Verifier qa.ReviewKind `json:"verifier,omitempty"`
	// Request is the requirement revision that the judgment opened.
	Request string `json:"request,omitempty"`
}

// RuledCases lists every judgment that the user is told about, oldest first.
func (s *State) RuledCases() []RuledCase {
	var ruled []RuledCase
	if s.Validation == nil {
		return nil
	}
	for _, mode := range s.validationKinds() {
		set := s.Validation.Sets[mode]
		if set == nil {
			continue
		}
		for _, reviewed := range set.ReviewHistory {
			for _, ruling := range reviewed.Rulings {
				position := CasePosition{Group: ruling.Group, ID: ruling.ID}
				number := slices.Index(reviewed.Manifest.ReviewIDs(ruling.Group), ruling.ID) + 1
				row, _ := reviewed.Review.Decision(ruling.Group, ruling.ID)
				value := RuledCase{Name: casePlaceName(mode, position, number), Finding: row.Reason, Ruling: ruling, Verifier: s.laterKind(mode)}
				if ruling.Decision == FindingRequirement {
					value.Request = validationRequirementID(caseAdjudication, ruling.Revision)
				}
				ruled = append(ruled, value)
			}
		}
	}
	ruled = append(ruled, s.ruledWork()...)
	slices.SortStableFunc(ruled, func(a, b RuledCase) int { return cmp.Compare(a.Ruling.Revision, b.Ruling.Revision) })
	return ruled
}

// laterKind is the enabled kind designed after a kind is approved.
func (s *State) laterKind(mode qa.ReviewKind) qa.ReviewKind {
	if mode == qa.ReviewBlackbox && slices.Contains(s.validationKinds(), qa.ReviewWhitebox) {
		return qa.ReviewWhitebox
	}
	return ""
}

// acceptRulings records the judgments of all disputed places. One of them may
// open the existing revision of the requirement.
func (e *Engine) acceptRulings(s *State, o *ValidationObservation, nextRevision uint64) error {
	input := s.PendingAdjudication(e.cfg.Definition)
	if input == nil || input.Digest != o.InputDigest || len(o.Rulings) != len(input.Disputes)+len(input.Work) {
		return validationError("adjudication differs from the places awaiting judgment")
	}
	var revise bool
	var err error
	if len(input.Work) != 0 {
		revise, err = s.acceptWorkRulings(input.Work, o.Rulings, nextRevision)
	} else {
		revise, err = s.acceptCaseRulings(input.Disputes, o.Rulings, nextRevision)
	}
	if revise {
		id := validationRequirementID(input.WaveID, nextRevision)
		s.PendingAsks[id] = s.validationRequirementAsk(id)
	}
	return err
}

func (s *State) acceptCaseRulings(disputes []CaseDispute, rulings []FindingJudgment, nextRevision uint64) (revise bool, err error) {
	for index, dispute := range disputes {
		ruling := rulings[index]
		if err := openDecision(index, dispute.Decisions, ruling); err != nil {
			return false, err
		}
		set := s.Validation.Sets[dispute.Mode]
		last := &set.ReviewHistory[len(set.ReviewHistory)-1]
		last.Rulings = append(last.Rulings, qa.CaseRuling{Group: dispute.Position.Group, ID: dispute.Position.ID, Decision: ruling.Decision, Reason: ruling.Reason, Revision: nextRevision})
		revise = revise || ruling.Decision == FindingRequirement
		// Approved cases of the later kind may already cover what is left to them,
		// so their review judges that before anything is designed again.
		if ruling.Decision != FindingReassigned {
			continue
		}
		later := s.Validation.Sets[s.laterKind(dispute.Mode)]
		if later != nil && later.Status == validationFrozen {
			later.Status = validationReview
			later.Review = nil
		}
	}
	return revise, nil
}

// reassigned maps each source to what an earlier kind's judgment left to this kind.
func (s *State) reassigned(mode qa.ReviewKind) map[string][]qa.CaseRuling {
	owed := map[string][]qa.CaseRuling{}
	for _, earlier := range s.validationKinds() {
		if s.Validation.Sets[earlier] == nil || s.laterKind(earlier) != mode {
			continue
		}
		manifest := s.Validation.Sets[earlier].Manifest
		for _, position := range s.casePositions(earlier) {
			ruling := s.settledRuling(earlier, position.Group, position.ID)
			if ruling == nil || ruling.Decision != FindingReassigned {
				continue
			}
			for _, source := range manifest.SourcesOf(position.Group, position.ID) {
				owed[source] = append(owed[source], *ruling)
			}
		}
	}
	return owed
}

// caseSetAwaitsDecision reports rejections still to be judged before the case set
// is designed again.
func (s *State) caseSetAwaitsDecision(mode qa.ReviewKind) bool {
	return len(s.caseDisputes(mode)) != 0
}

// casePlaceName names a place of a case set, numbered within its group from one.
func casePlaceName(mode qa.ReviewKind, position CasePosition, number int) string {
	switch position.Group {
	case qa.ReviewCase:
		return fmt.Sprintf("%s第 %d 条用例", mode.Name(), number)
	case qa.ReviewSharedStep:
		return fmt.Sprintf("%s第 %d 个共享步骤", mode.Name(), number)
	}
	return position.ID + " 的" + mode.Name() + "验证"
}

// unverifiedCases lists the rejected places that a ruling leaves unverified, and
// the suggested changes that the designer declined.
func (s *State) unverifiedCases() (waived, declined []ProblemDisposition) {
	for _, mode := range s.validationKinds() {
		numbers := map[qa.ReviewGroup]int{}
		for _, position := range s.casePositions(mode) {
			numbers[position.Group]++
			rounds := qa.Exchange(s.Validation.Sets[mode].ReviewHistory, position.Group, position.ID)
			if len(rounds) == 0 {
				continue
			}
			last := rounds[len(rounds)-1]
			id := caseFindingID(mode, position.Group, position.ID)
			value := ProblemDisposition{ProblemID: id, Target: id, Name: casePlaceName(mode, position, numbers[position.Group])}
			switch {
			case position.Standing == CaseWaived:
				value.Message, value.Decided, value.Reason = last.Finding.Reason, "裁决时决定本次不验证", last.Ruling.Reason
				waived = append(waived, value)
			case last.Finding.Status == qa.StatusPass && last.Answer != nil && !last.Answer.Accept:
				value.Severity, value.Message, value.Reason = "P3", last.Finding.SuggestedChange, last.Answer.Reason
				declined = append(declined, value)
			}
		}
	}
	return waived, declined
}

// CaseTally counts what became of the cases of one kind: Passed and Failed when
// executed, Reassigned when a judgment left them to the Later kind, Unverified
// when nothing executed them.
type CaseTally struct {
	Kind       qa.ReviewKind `json:"kind"`
	Passed     int           `json:"passed"`
	Failed     int           `json:"failed"`
	Reassigned int           `json:"reassigned"`
	Unverified int           `json:"unverified"`
	Later      qa.ReviewKind `json:"later,omitempty"`
}

// CaseTallies counts the cases of each kind on the current candidate.
func (s *State) CaseTallies() []CaseTally {
	var tallies []CaseTally
	wave := s.currentValidationWave()
	if wave == nil {
		return nil
	}
	for _, mode := range s.validationKinds() {
		passes := map[string]bool{}
		if target := s.settledQAExecution(wave, mode); target != nil {
			for _, record := range target.Execution.Records {
				earlier, recorded := passes[record.CaseID]
				passes[record.CaseID] = (earlier || !recorded) && record.Result == qa.ExecutedPass
			}
		}
		tally := CaseTally{Kind: mode, Later: s.laterKind(mode)}
		cases := slices.DeleteFunc(s.casePositions(mode), func(position CasePosition) bool { return position.Group != qa.ReviewCase })
		for _, position := range cases {
			ruling := s.settledRuling(mode, position.Group, position.ID)
			passed, executed := passes[position.ID]
			switch {
			case ruling != nil && ruling.Decision == FindingReassigned:
				tally.Reassigned++
			case !executed:
				tally.Unverified++
			case passed:
				tally.Passed++
			default:
				tally.Failed++
			}
		}
		if len(cases) != 0 {
			tallies = append(tallies, tally)
		}
	}
	return tallies
}

// Accepted candidate receipts supply the complete native test inputs.
func candidateReviewEvidence(receipts []acceptedCandidateReceipt) map[string][]qa.CandidateReviewContent {
	evidence := map[string][]qa.CandidateReviewContent{}
	for _, accepted := range receipts {
		value := accepted.evidence
		evidence[value.Identity] = append(evidence[value.Identity], qa.CandidateReviewContent{Base: accepted.parameters.Base, Digest: value.Digest})
	}
	return evidence
}

// answer records the designer's answers. An approval extends to the change the
// review itself suggested.
func (set *CaseSet) answer(answers []qa.CaseAnswer) {
	if len(answers) == 0 {
		return
	}
	last := set.lastReview()
	last.Manifest.Cases, last.Manifest.SharedSteps = slices.Clone(last.Manifest.Cases), slices.Clone(last.Manifest.SharedSteps)
	last.Answers = answers
	for _, a := range answers {
		if row, _ := last.Review.Decision(a.Group, a.ID); row.Status != qa.StatusPass || !a.Accept {
			continue
		}
		for i := range last.Manifest.Cases {
			for _, item := range set.Manifest.Cases {
				if a.Group == qa.ReviewCase && item.CaseID == a.ID && last.Manifest.Cases[i].CaseID == a.ID {
					last.Manifest.Cases[i] = item
				}
			}
		}
		for i := range last.Manifest.SharedSteps {
			for _, step := range set.Manifest.SharedSteps {
				if a.Group == qa.ReviewSharedStep && step.ID == a.ID && last.Manifest.SharedSteps[i].ID == a.ID {
					last.Manifest.SharedSteps[i] = step
				}
			}
		}
	}
	set.ReviewHistory = append(slices.Clone(set.ReviewHistory[:len(set.ReviewHistory)-1]), last)
}
