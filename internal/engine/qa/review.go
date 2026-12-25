package qa

import (
	"fmt"
	"slices"
	"strings"
)

// CaseReviewEvidence is one judgment of a case set. An executed one was made by
// running the approved cases: it rejects those that could not run and takes over
// the rest of the review before it.
type CaseReviewEvidence struct {
	Executed  bool               `json:"executed,omitempty"`
	Candidate string             `json:"candidate,omitempty"`
	Manifest  AcceptanceManifest `json:"manifest"`
	Review    ReviewResult       `json:"review"`
	// Answers are the designer's answers to this review.
	Answers []CaseAnswer `json:"answers,omitempty"`
	// Rulings judge places this review rejected.
	Rulings []CaseRuling `json:"rulings,omitempty"`
}

// Ruling is the latest ruling on a place this review rejected.
func (evidence CaseReviewEvidence) Ruling(group ReviewGroup, id string) *CaseRuling {
	for _, ruling := range slices.Backward(evidence.Rulings) {
		if ruling.Group == group && ruling.ID == id {
			return &ruling
		}
	}
	return nil
}

// CaseExchange is one finding on a place and the designer's answer to it.
type CaseExchange struct {
	Finding ReviewDecision `json:"finding"`
	// Executed marks a finding of the execution, not of a reviewer.
	Executed bool        `json:"executed,omitempty"`
	Answer   *CaseAnswer `json:"answer,omitempty"`
	Ruling   *CaseRuling `json:"ruling,omitempty"`
}

// Exchange lists every finding on a place and its answer, oldest first.
func Exchange(history []CaseReviewEvidence, group ReviewGroup, id string) []CaseExchange {
	var rounds []CaseExchange
	for _, reviewed := range history {
		row, _ := reviewed.Review.Decision(group, id)
		if row.Inherited || row.Status != StatusFail && row.SuggestedChange == "" {
			continue
		}
		round := CaseExchange{Finding: row, Executed: reviewed.Executed, Ruling: reviewed.Ruling(group, id)}
		if answer := reviewed.Answer(group, id); answer != nil {
			round.Answer = answer
		}
		rounds = append(rounds, round)
	}
	return rounds
}

func (evidence CaseReviewEvidence) Answer(group ReviewGroup, id string) *CaseAnswer {
	for _, answer := range evidence.Answers {
		if answer.Group == group && answer.ID == id {
			return &answer
		}
	}
	return nil
}

// ReviewGroup is one of the kinds of place a case-set review judges.
type ReviewGroup string

const (
	ReviewSource     ReviewGroup = "source"
	ReviewPoint      ReviewGroup = "point"
	ReviewCase       ReviewGroup = "case"
	ReviewSharedStep ReviewGroup = "sharedStep"
)

func ReviewGroups() []ReviewGroup {
	return []ReviewGroup{ReviewSource, ReviewPoint, ReviewCase, ReviewSharedStep}
}

// Decisions is the list of a group in the result.
func (r *ReviewResult) Decisions(group ReviewGroup) *[]ReviewDecision {
	switch group {
	case ReviewSource:
		return &r.SourceDecisions
	case ReviewPoint:
		return &r.PointDecisions
	case ReviewCase:
		return &r.CaseDecisions
	}
	return &r.SharedStepDecisions
}

// Decision is the conclusion of the result on one place.
func (r ReviewResult) Decision(group ReviewGroup, id string) (ReviewDecision, bool) {
	rows := *r.Decisions(group)
	index := slices.IndexFunc(rows, func(row ReviewDecision) bool { return row.ID == id })
	if index < 0 {
		return ReviewDecision{}, false
	}
	return rows[index], true
}

// ReviewFinding is a conclusion that the designer owes an answer: a rejection, or
// an approval with a suggested change.
type ReviewFinding struct {
	Group ReviewGroup
	ReviewDecision
}

// Findings lists the conclusions that want an answer, in the order they are
// handed over. A conclusion taken over from an earlier review was answered then.
func (r *ReviewResult) Findings() []ReviewFinding {
	var findings []ReviewFinding
	if r == nil {
		return nil
	}
	for _, group := range ReviewGroups() {
		for _, row := range *r.Decisions(group) {
			if row.Status == StatusFail && !row.Waived || row.Status == StatusPass && row.SuggestedChange != "" && !row.Inherited {
				findings = append(findings, ReviewFinding{Group: group, ReviewDecision: row})
			}
		}
	}
	return findings
}

// ReviewIDs lists the places of a group in the manifest's order.
func (m AcceptanceManifest) ReviewIDs(group ReviewGroup) []string {
	switch group {
	case ReviewSource:
		return m.Sources
	case ReviewPoint:
		return reviewIDs(m.Points, func(point AcceptancePoint) string { return point.PointID })
	case ReviewCase:
		return reviewIDs(m.Cases, func(item AcceptanceCase) string { return item.CaseID })
	}
	return reviewIDs(m.SharedSteps, func(step SharedStep) string { return step.ID })
}

func reviewIDs[T any](items []T, id func(T) string) []string {
	ids := make([]string, len(items))
	for i, item := range items {
		ids[i] = id(item)
	}
	return ids
}

// CasesOf lists the cases a place is judged over.
func (m AcceptanceManifest) CasesOf(group ReviewGroup, id string) []string {
	var cases []string
	for _, item := range m.Cases {
		concerned := item.CaseID == id
		switch group {
		case ReviewSource, ReviewPoint:
			concerned = slices.ContainsFunc(m.Edges, func(edge CoverageEdge) bool {
				return edge.CaseID == item.CaseID && (group == ReviewSource && edge.SourceID == id || group == ReviewPoint && edge.PointID == id)
			})
		case ReviewSharedStep:
			concerned = slices.Contains(item.SharedSteps, id)
		}
		if concerned {
			cases = append(cases, item.CaseID)
		}
	}
	return cases
}

// PointsOf lists the acceptance points a place is judged against.
func (m AcceptanceManifest) PointsOf(group ReviewGroup, id string) []string {
	if group == ReviewPoint {
		return []string{id}
	}
	cases := m.CasesOf(group, id)
	var points []string
	for _, edge := range m.Edges {
		if (group == ReviewSource && edge.SourceID == id || group != ReviewSource && slices.Contains(cases, edge.CaseID)) && !slices.Contains(points, edge.PointID) {
			points = append(points, edge.PointID)
		}
	}
	return points
}

// SourcesOf lists the requirement sources a place answers for.
func (m AcceptanceManifest) SourcesOf(group ReviewGroup, id string) []string {
	if group == ReviewSource {
		return []string{id}
	}
	points := m.PointsOf(group, id)
	var sources []string
	for _, edge := range m.Edges {
		if slices.Contains(points, edge.PointID) && !slices.Contains(sources, edge.SourceID) {
			sources = append(sources, edge.SourceID)
		}
	}
	return sources
}

// StillJudges reports that a place of the given manifest still reads as it did when
// the review judged it: a shared step by its own text, every other place by the
// cases it is judged over, their shared steps and their coverage. A whitebox
// judgment also needs the developed code it read.
func (prior CaseReviewEvidence) StillJudges(manifest AcceptanceManifest, candidate string, group ReviewGroup, id string, evidence map[string][]CandidateReviewContent) bool {
	if manifest.Binding.ReviewKind == ReviewWhitebox && !sameReviewedCode(evidence, prior.Candidate, candidate) {
		return false
	}
	if group == ReviewSharedStep {
		identity := ReviewSourceIdentity(manifest, "shared:"+id)
		return identity != "" && identity == ReviewSourceIdentity(prior.Manifest, "shared:"+id)
	}
	cases, judged := manifest.CasesOf(group, id), prior.Manifest.CasesOf(group, id)
	slices.Sort(cases)
	slices.Sort(judged)
	return len(cases) != 0 && slices.Equal(cases, judged) && !slices.ContainsFunc(cases, func(id string) bool {
		return CaseReviewIdentity(manifest, id) != CaseReviewIdentity(prior.Manifest, id)
	})
}

// CandidateReviewContent holds what an accepted receipt says of a candidate: the
// developed code it was built on and the digest of its whole content.
type CandidateReviewContent struct {
	Base   string
	Digest string
}

// ReviewScope is affected once the same mode has a recorded full review.
func ReviewScope(mode ReviewKind, history []CaseReviewEvidence) ScopeMode {
	for _, prior := range history {
		if prior.Review.Scope == ScopeFull && prior.Manifest.Binding.ReviewKind == mode {
			return ScopeAffected
		}
	}
	return ScopeFull
}

// NeedsCandidateComparison reports when identities alone cannot settle equivalence.
func NeedsCandidateComparison(previous, current string) bool {
	return previous != "" && current != "" && previous != current
}

// NeedsReviewEvidence reports whether inheritance requires comparing whitebox candidates.
func NeedsReviewEvidence(mode ReviewKind, candidate string, history []CaseReviewEvidence) bool {
	if mode != ReviewWhitebox || len(history) == 0 {
		return false
	}
	prior := history[len(history)-1]
	return NeedsCandidateComparison(prior.Candidate, candidate) &&
		slices.ContainsFunc(ReviewGroups(), func(group ReviewGroup) bool {
			return slices.ContainsFunc(*prior.Review.Decisions(group), func(d ReviewDecision) bool { return d.Status == StatusPass })
		})
}

// ReferencesChange includes exact Go tests even when omitted from explicit files.
func (m AcceptanceManifest) ReferencesChange(paths []string) bool {
	return len(paths) > 0 && slices.ContainsFunc(m.Cases, func(c AcceptanceCase) bool {
		return m.caseReferencesChange(c, paths)
	})
}

func (m AcceptanceManifest) caseReferencesChange(c AcceptanceCase, paths []string) bool {
	if referencesChange(c.Files, paths) {
		return true
	}
	if file, _, ok := strings.Cut(c.TestRef, "::"); ok && slices.Contains(paths, file) {
		if _, err := GoTestOperation(c.TestRef); err == nil {
			return true
		}
	}
	for step := range m.stepsForCase(c) {
		if referencesChange(step.Files, paths) {
			return true
		}
	}
	return false
}

// CaseReviewIdentity includes every referenced shared instruction and mapping.
// An unchanged case body alone cannot carry approval across a shared change.
func CaseReviewIdentity(m AcceptanceManifest, id string, changedPaths ...string) string {
	var item *AcceptanceCase
	for i := range m.Cases {
		if m.Cases[i].CaseID == id {
			item = &m.Cases[i]
		}
	}
	if item == nil || len(changedPaths) > 0 && m.caseReferencesChange(*item, changedPaths) {
		return ""
	}
	steps := slices.AppendSeq([]SharedStep{}, m.stepsForCase(*item))
	edges := []CoverageEdge{}
	for _, edge := range m.Edges {
		if edge.CaseID == id {
			edges = append(edges, edge)
		}
	}
	digest, _ := canonicalDigest(struct {
		Case  AcceptanceCase
		Steps []SharedStep
		Edges []CoverageEdge
	}{*item, steps, edges})
	return digest
}

func referencesChange(files, paths []string) bool {
	return slices.ContainsFunc(files, func(file string) bool { return slices.Contains(paths, file) })
}

// ReviewPlace names a place the way ReviewSourceIdentity reads it. Cases and
// shared steps use the sources of operation plans.
func ReviewPlace(group ReviewGroup, id string) string {
	if group == ReviewSharedStep {
		return "shared:" + id
	}
	return string(group) + ":" + id
}

// ItemIdentity covers the own text of a case or shared step, without the steps
// and coverage that a case relies on.
func ItemIdentity(m AcceptanceManifest, place string) string {
	for _, item := range m.Cases {
		if place == ReviewPlace(ReviewCase, item.CaseID) {
			digest, _ := canonicalDigest(item)
			return digest
		}
	}
	return ReviewSourceIdentity(m, place)
}

// ReviewSourceIdentity covers what a place is judged by. A removed item or a
// change to its referenced files invalidates the identity.
func ReviewSourceIdentity(m AcceptanceManifest, source string, changedPaths ...string) string {
	if id, ok := strings.CutPrefix(source, "case:"); ok {
		return CaseReviewIdentity(m, id, changedPaths...)
	}
	for _, group := range []ReviewGroup{ReviewSource, ReviewPoint} {
		if id, ok := strings.CutPrefix(source, string(group)+":"); ok {
			cases := m.CasesOf(group, id)
			for i := range cases {
				if cases[i] = CaseReviewIdentity(m, cases[i], changedPaths...); cases[i] == "" {
					return ""
				}
			}
			digest, _ := canonicalDigest(cases)
			return digest
		}
	}
	for _, step := range m.SharedSteps {
		if source == "shared:"+step.ID && !referencesChange(step.Files, changedPaths) {
			digest, _ := canonicalDigest(step)
			return digest
		}
	}
	return ""
}

// ValidateReviewPolicy checks the baseline, and that every conclusion taken over
// is one the case set still carries.
func (result ReviewResult) ValidateReviewPolicy(history []CaseReviewEvidence, carried ReviewResult) error {
	if result.Scope == ScopeAffected && ReviewScope(result.Binding.ReviewKind, history) == ScopeFull {
		return fmt.Errorf("first case-set review must establish a FULL baseline")
	}
	for _, group := range ReviewGroups() {
		for _, d := range *result.Decisions(group) {
			if (group == ReviewCase || group == ReviewSharedStep) && strings.TrimSpace(d.Reason) == "" {
				return fmt.Errorf("case and shared-step reviews require their actual rationale: %s", d.ID)
			}
			if (d.Inherited || d.Waived) && !slices.Contains(*carried.Decisions(group), d) {
				return fmt.Errorf("an inherited conclusion requires unchanged responsibility and its original rationale: %s", d.ID)
			}
		}
	}
	return nil
}

// SameCandidateContent accepts the same identity or matching actual content.
func SameCandidateContent(evidence map[string][]CandidateReviewContent, previous, current string) bool {
	if previous == "" || current == "" {
		return false
	}
	if previous == current {
		return true
	}
	for _, before := range evidence[previous] {
		for _, after := range evidence[current] {
			if before.Digest != "" && before.Digest == after.Digest {
				return true
			}
		}
	}
	return false
}

// sameReviewedCode reports whether two whitebox candidates test the same
// developed code. An approval lasts while only the tests around it change.
func sameReviewedCode(evidence map[string][]CandidateReviewContent, previous, current string) bool {
	return SameCandidateContent(evidence, previous, current) ||
		slices.ContainsFunc(evidence[previous], func(before CandidateReviewContent) bool {
			return before.Base != "" && slices.ContainsFunc(evidence[current], func(after CandidateReviewContent) bool { return after.Base == before.Base })
		})
}
