package workflow

import (
	"cmp"
	"fmt"
	"slices"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
)

// The subjects of judgments that belong to no validation wave.
const (
	caseAdjudication = "case-review"
	workAdjudication = "unfinished-work"
)

// AdjudicationInput is the set of ready, undecided findings the main agent
// verifies. Each original result appears once under Results; findings refer to
// it through their target's result action.
type AdjudicationInput struct {
	WaveID    string                  `json:"waveId"`
	Candidate qa.ValidationCandidate  `json:"candidate"`
	Findings  []ObservationFinding    `json:"findings"`
	Problems  []ObservationProblem    `json:"problems,omitempty"`
	Results   map[string]WorkerResult `json:"results"`
	// Reports holds a target's merged execution report only where its original
	// result does not already hold the same records.
	Reports map[string]qa.ExecutionReport `json:"reports,omitempty"`
	// CheckCases are the whitebox cases a failed complete check can be returned to.
	CheckCases []qa.AcceptanceCase `json:"checkCases,omitempty"`
	// Disputes are places of a case set rejected up to the limit.
	Disputes []CaseDispute `json:"disputes,omitempty"`
	// Work is the work that did not get finished.
	Work   []WorkDispute `json:"work,omitempty"`
	Digest string        `json:"digest"`
}

// FindingJudgment is the main agent's verified judgment of one finding, with
// the fields that its decision needs. RootCause explains a finding that creates
// a problem. Severity is the effective level of a gate finding that is not
// dismissed. SameAs is the Candidate number shown on an existing problem or on
// an issued finding (problems first, then findings in shown order); a selected
// finding must be judged NEW or DEFERRED. Case is the number of the whitebox
// case that a dismissed failure of a complete check is returned to.
type FindingJudgment struct {
	Decision  string `json:"decision"`
	SameAs    *int   `json:"sameAs,omitempty"`
	Case      *int   `json:"case,omitempty"`
	RootCause string `json:"rootCause,omitempty"`
	Severity  string `json:"severity,omitempty"`
	Reason    string `json:"reason"`
}

// adjudicationWave is the current wave while findings on it await judgment:
// its generation and route are current, its status admits judgments, and no
// requirement change or abort is pending. The operator boundary fact asks only
// this; the complete material is built for display and for checking a
// submission.
func (s *State) adjudicationWave() *ValidationWave {
	if s.Validation == nil || s.requirementChangePending() || s.abortRequested() {
		return nil
	}
	wave := s.currentValidationWave()
	if wave == nil || wave.Generation != s.Validation.Generation || wave.RouteDigest != s.validationRouteDigest(s.RouteConfirmed) {
		return nil
	}
	if !slices.Contains([]string{validationAdjudicating, validationRepair, validationRepaired, validationComplete}, wave.Status) || s.validationFindingsAdjudicated(wave) {
		return nil
	}
	return wave
}

func (s *State) pendingDisputes() []CaseDispute {
	if s.Validation == nil || s.requirementChangePending() || s.abortRequested() {
		return nil
	}
	var disputes []CaseDispute
	for _, mode := range s.validationKinds() {
		disputes = append(disputes, s.caseDisputes(mode)...)
	}
	return disputes
}

// PendingAdjudication projects the current wave's findings that have no
// judgment yet.
func (s *State) PendingAdjudication(cd *definition.CompiledDefinition) *AdjudicationInput {
	if disputes := s.pendingDisputes(); len(disputes) != 0 {
		input := &AdjudicationInput{WaveID: caseAdjudication, Disputes: disputes}
		input.Digest = digestOfCanonical(input)
		return input
	}
	if disputes := s.workDisputes(cd); len(disputes) != 0 {
		input := &AdjudicationInput{WaveID: workAdjudication, Work: disputes}
		input.Digest = digestOfCanonical(input)
		return input
	}
	wave := s.adjudicationWave()
	if wave == nil {
		return nil
	}
	input := &AdjudicationInput{WaveID: wave.ID, Candidate: wave.Candidate, Results: map[string]WorkerResult{}, Reports: map[string]qa.ExecutionReport{}}
	failures := failedRecords{}
	// Each target's original result, and its merged report where the result
	// does not hold the same records, is shown once.
	finding := func(f *ValidationFinding) ObservationFinding {
		value, target := s.observationFinding(f, failures)
		if _, shown := input.Results[target.ResultAction]; !shown {
			result := s.findingResult(f, target)
			input.Results[target.ResultAction] = result
			if report := target.Execution; report != nil && (result.Validation == nil || result.Validation.Execution == nil || !slices.Equal(result.Validation.Execution.Records, report.Records)) {
				input.Reports[target.ResultAction] = *report
			}
		}
		return value
	}
	for _, f := range s.Validation.Findings {
		if s.validationFindingTarget(wave, f) != nil && len(f.History) == 0 {
			value := finding(f)
			if value.Target.Kind == validationTargetCheck {
				input.CheckCases = wave.checkCases()
			}
			input.Findings = append(input.Findings, value)
		}
	}
	slices.SortFunc(input.Findings, func(a, b ObservationFinding) int { return cmp.Compare(a.Finding.ID, b.Finding.ID) })
	for _, p := range s.Validation.Problems {
		problem := ObservationProblem{ValidationProblem: *p}
		for _, id := range p.FindingIDs {
			problem.Findings = append(problem.Findings, finding(s.Validation.Findings[id]))
		}
		input.Problems = append(input.Problems, problem)
	}
	slices.SortFunc(input.Problems, func(a, b ObservationProblem) int { return cmp.Compare(a.ID, b.ID) })
	for i := range input.Problems {
		input.Problems[i].Candidate = i + 1
	}
	for i := range input.Findings {
		input.Findings[i].Candidate = len(input.Problems) + i + 1
	}
	input.Digest = digestOfCanonical(input)
	return input
}

// checkCases are the whitebox cases whose test files the wave's complete checks run.
func (w *ValidationWave) checkCases() []qa.AcceptanceCase {
	for _, manifest := range w.Coverage.Manifests {
		if manifest.Binding.ReviewKind == qa.ReviewWhitebox {
			return manifest.Cases
		}
	}
	return nil
}

// AssembleAdjudication binds one judgment to each issued place by position.
func AssembleAdjudication(input *AdjudicationInput, judgments []FindingJudgment) (ValidationObservation, error) {
	if input == nil {
		return ValidationObservation{}, fmt.Errorf("no pending adjudication")
	}
	if len(input.Disputes)+len(input.Work) != 0 {
		return ValidationObservation{Kind: "ADJUDICATE", InputDigest: input.Digest, Rulings: judgments}, nil
	}
	rows := []FindingResolution{}
	for index, source := range input.Findings {
		f, value := source.Finding, judgments[index]
		row := FindingResolution{FindingID: f.ID, Supersedes: len(f.History), Decision: value.Decision, RootCause: value.RootCause, Severity: value.Severity, Reason: value.Reason}
		if value.Decision == FindingSameAs {
			problem := slices.IndexFunc(input.Problems, func(p ObservationProblem) bool { return p.Candidate == *value.SameAs })
			selected := slices.IndexFunc(input.Findings, func(f ObservationFinding) bool { return f.Candidate == *value.SameAs })
			switch {
			case problem >= 0:
				row.ProblemID = input.Problems[problem].ID
			case selected < 0:
				return ValidationObservation{}, judgmentError(index, fmt.Sprintf("sameAs 填的 %d 不是列出的候选编号", *value.SameAs))
			case selected == index || !createsProblem(judgments[selected].Decision):
				return ValidationObservation{}, judgmentError(index, fmt.Sprintf("sameAs 须选另一条判为 NEW 或 DEFERRED 的发现，候选 %d 不是", *value.SameAs))
			default:
				row.ProblemID = FindingProblemID(input.Findings[selected].Finding)
			}
		}
		if value.Decision == FindingDismissed && source.Target.Kind == validationTargetCheck {
			if len(input.CheckCases) == 0 {
				return ValidationObservation{}, judgmentError(index, "没有独立白盒用例，完整检查的失败不能判为 DISMISSED")
			}
			if *value.Case > len(input.CheckCases) {
				return ValidationObservation{}, judgmentError(index, fmt.Sprintf("case 须填引起失败的白盒用例编号（1 到 %d）", len(input.CheckCases)))
			}
			row.Case = input.CheckCases[*value.Case-1].CaseID
		}
		rows = append(rows, row)
	}
	return ValidationObservation{Kind: "ADJUDICATE", Findings: rows, InputDigest: input.Digest}, nil
}

// judgmentError names the judgment that cannot be accepted by its place in reply.findings.
func judgmentError(index int, problem string) error {
	return validationError(fmt.Sprintf("findings 第 %d 项：%s", index+1, problem))
}

// adjudicationMembers checks once which findings an adjudication names. Each
// is named once. A first judgment covers exactly the findings shown as awaiting
// judgment on the subject wave, under the digest they were shown with; a
// correction names a judged finding of that wave and the length of the history
// it supersedes.
func (e *Engine) adjudicationMembers(s *State, subject string, o *ValidationObservation) (*ValidationWave, error) {
	w := s.validationWave(subject)
	if w == nil || !slices.Contains([]string{validationAdjudicating, validationRepair, validationRepaired, validationComplete}, w.Status) {
		return nil, validationError("findings can be adjudicated only after the wave is collected")
	}
	var pending map[string]bool
	if slices.ContainsFunc(o.Findings, func(r FindingResolution) bool { return r.Supersedes == 0 }) {
		input := s.PendingAdjudication(e.cfg.Definition)
		if input == nil || input.WaveID != subject || input.Digest != o.InputDigest {
			return nil, validationError("adjudication differs from the current findings awaiting judgment")
		}
		pending = map[string]bool{}
		for _, f := range input.Findings {
			pending[f.Finding.ID] = true
		}
	}
	named := map[string]bool{}
	judged := 0
	for _, item := range o.Findings {
		f := s.Validation.Findings[item.FindingID]
		switch {
		case f == nil || named[item.FindingID]:
			return nil, validationError("unknown or duplicate finding")
		case item.Supersedes == 0 && !pending[item.FindingID]:
			return nil, validationError("adjudication contains an unissued finding")
		case item.Supersedes == 0:
			judged++
		case s.validationFindingTarget(w, f) == nil:
			return nil, validationError("unknown or duplicate finding")
		case item.Supersedes != len(f.History):
			return nil, validationError("finding adjudication history changed")
		}
		named[item.FindingID] = true
	}
	if judged != len(pending) {
		return nil, validationError("adjudication must cover every finding awaiting judgment")
	}
	return w, nil
}
