// Package qa owns approved cases, shared preparation, coverage and their
// evidence and execution rules.
package qa

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sort"
	"strings"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/requirement"
)

// SourceCategory identifies the kind of confirmed obligation represented by a
// required source.
type SourceCategory string

const (
	ProductRequirement SourceCategory = "PRODUCT_REQUIREMENT"
	SolutionConstraint SourceCategory = "SOLUTION_CONSTRAINT"
)

// Applicability says whether a source is verified by a QA manifest or by an
// explicitly documented non-QA verification.
type Applicability string

const (
	QAApplicability    Applicability = "QA"
	NonQAApplicability Applicability = "NON_QA"
)

// ReviewKind is the selected QA kind to which a manifest belongs.
type ReviewKind string

const (
	ReviewBlackbox ReviewKind = "BLACKBOX"
	ReviewWhitebox ReviewKind = "WHITEBOX"
	ReviewMerge    ReviewKind = "MERGE"
)

// Name returns the mode's name for the user.
func (kind ReviewKind) Name() string {
	switch kind {
	case ReviewBlackbox:
		return "黑盒"
	case ReviewWhitebox:
		return "白盒"
	case ReviewMerge:
		return "合并"
	}
	return ""
}

// ScopeMode describes review/execution scope. A workflow establishes its first
// review baseline with FULL; AFFECTED retains explicit accounting for all items.
type ScopeMode string

const (
	ScopeFull     ScopeMode = "FULL"
	ScopeAffected ScopeMode = "AFFECTED"
)

// DecisionStatus is shared by review and alternative verification decisions.
// Only PASS can be projected into an approved whitelist.
type DecisionStatus string

const (
	StatusPass DecisionStatus = "PASS"
	StatusFail DecisionStatus = "FAIL"
)

// ExecutionStatus preserves the result semantics observed by the executor.
// In particular, AUTHORIZED_SKIP is never treated as EXECUTED_PASS.
type ExecutionStatus string

const (
	ExecutedPass    ExecutionStatus = "EXECUTED_PASS"
	ExecutedFail    ExecutionStatus = "EXECUTED_FAIL"
	ExecutedPending ExecutionStatus = "PENDING"
	ExecutedUnknown ExecutionStatus = "UNKNOWN"
	AuthorizedSkip  ExecutionStatus = "AUTHORIZED_SKIP"
)

// Provenance identifies how an expected edge was accounted for in an
// execution report.
type Provenance string

const (
	ProvenanceExecuted    Provenance = "EXECUTED"
	ProvenanceInherited   Provenance = "INHERITED"
	ProvenanceNotExecuted Provenance = "NOT_EXECUTED"
)

// SourceBinding is the identity shared by the confirmed required source list.
// ChildID is empty for a master/non-sliced run and non-empty for a child.
type SourceBinding struct {
	RunID               string `json:"runId"`
	ChildID             string `json:"childId,omitempty"`
	RequirementRevision string `json:"requirementRevision"`
	SolutionRevision    string `json:"solutionRevision"`
}

func (b SourceBinding) equal(other SourceBinding) bool {
	return b == other
}

// RequiredSource is one obligation from the user-confirmed requiredSources
// list.  The list is the only source inventory consumed by this package.
type RequiredSource struct {
	SourceID      string         `json:"sourceId"`
	Category      SourceCategory `json:"category"`
	Applicability Applicability  `json:"applicability"`
}

// RequiredSources is the authoritative finite source list and its binding.
type RequiredSources struct {
	Binding SourceBinding    `json:"binding"`
	Sources []RequiredSource `json:"sources"`
}

// ManifestBinding binds one selected QA kind to the run and route/topology
// scope for which it was designed.
type ManifestBinding struct {
	SourceBinding
	ReviewKind    ReviewKind `json:"reviewKind"`
	RouteScope    string     `json:"routeScope"`
	TopologyScope string     `json:"topologyScope"`
}

func (b ManifestBinding) equal(other ManifestBinding) bool {
	return b.SourceBinding.equal(other.SourceBinding) && b.ReviewKind == other.ReviewKind && b.RouteScope == other.RouteScope && b.TopologyScope == other.TopologyScope
}

// AcceptancePoint is a finite, observable obligation produced by a manifest.
type AcceptancePoint struct {
	PointID            string `json:"pointId"`
	ObservableBehavior string `json:"observableBehavior"`
	Oracle             string `json:"oracle"`
}

// These finite wire domains are owned by the coverage contract.
func ReviewKinds() []string {
	return []string{string(ReviewBlackbox), string(ReviewWhitebox), string(ReviewMerge)}
}
func DecisionStatuses() []string {
	return []string{string(StatusPass), string(StatusFail)}
}
func ExecutionStatuses() []string {
	return []string{string(ExecutedPass), string(ExecutedFail), string(ExecutedPending), string(ExecutedUnknown), string(AuthorizedSkip)}
}

// AcceptanceCase is a case in a manifest.  Black-box and merge cases use the
// public-entry fields; white-box cases use a test reference or approved operations.
type AcceptanceCase struct {
	Files         []string    `json:"files,omitempty"`
	Scenario      string      `json:"scenario,omitempty"`
	SharedSteps   []string    `json:"sharedSteps,omitempty"`
	CaseID        string      `json:"caseId"`
	PublicEntry   string      `json:"publicEntry,omitempty"`
	Preconditions string      `json:"preconditions,omitempty"`
	Steps         string      `json:"steps,omitempty"`
	Oracle        string      `json:"oracle"`
	TestRef       string      `json:"testRef,omitempty"`
	Operations    []Operation `json:"operations,omitempty"`
}

// CoverageEdge is the single source of truth for source↔point↔case
// relationships.
type CoverageEdge struct {
	ReviewKind ReviewKind `json:"reviewKind,omitempty"`
	SourceID   string     `json:"sourceId"`
	PointID    string     `json:"pointId"`
	CaseID     string     `json:"caseId"`
}

func (e CoverageEdge) key() string { return e.SourceID + "\x00" + e.PointID + "\x00" + e.CaseID }

// SharedStep holds reusable preparation/operations; cases still own their oracle.
type SharedStep struct {
	Artifacts   []string    `json:"artifacts,omitempty"`
	Independent bool        `json:"independent,omitempty"`
	Files       []string    `json:"files,omitempty"`
	ID          string      `json:"id"`
	Procedure   string      `json:"procedure"`
	Operations  []Operation `json:"operations,omitempty"`
}

// AcceptanceManifest is one selected kind's source, point, case, and edge
// declaration.  A source may occur in multiple manifests; every occurrence is
// independently reviewed and executed.
type AcceptanceManifest struct {
	SharedSteps []SharedStep      `json:"sharedSteps,omitempty"`
	Binding     ManifestBinding   `json:"binding"`
	Sources     []string          `json:"sources"`
	Points      []AcceptancePoint `json:"points"`
	Cases       []AcceptanceCase  `json:"cases"`
	Edges       []CoverageEdge    `json:"edges"`
}

// AlternativeVerification closes a non-QA source.  A PASS with evidence is
// required; a reason or explanation by itself is not verification.
type AlternativeVerification struct {
	SourceID string         `json:"sourceId"`
	Reason   string         `json:"reason"`
	Method   string         `json:"method"`
	Status   DecisionStatus `json:"status"`
	Evidence string         `json:"evidence"`
}

// CoverageContract is the complete pure-logic input for coverage validation.
// SelectedKinds is optional for convenience; when omitted it is derived from
// the supplied manifests.  When supplied, every selected kind must have one
// manifest and no unselected kind may appear.
type CoverageContract struct {
	RequiredSources          RequiredSources           `json:"requiredSources"`
	SelectedKinds            []ReviewKind              `json:"selectedKinds,omitempty"`
	Manifests                []AcceptanceManifest      `json:"manifests"`
	AlternativeVerifications []AlternativeVerification `json:"alternativeVerifications,omitempty"`
	Candidate                *ValidationCandidate      `json:"candidate,omitempty"`
}

// ReviewDecision is the conclusion on one place of a case set. Reason states why
// it passes, or the problem when it fails; the other parts of a failure are kept
// apart so each reader takes the ones it needs.
type ReviewDecision struct {
	Reason          string `json:"reason,omitempty"`
	Basis           string `json:"basis,omitempty"`
	Impact          string `json:"impact,omitempty"`
	SuggestedChange string `json:"suggestedChange,omitempty"`
	// Trial is what the failed trial behind this conclusion ran and returned.
	Trial string `json:"trial,omitempty"`
	// Inherited marks a conclusion taken over from an earlier review.
	Inherited bool `json:"inherited,omitempty"`
	// Waived marks a place judged not to be verified by this kind of case. It no
	// longer holds the case set back, and a waived case is not executed.
	Waived bool           `json:"waived,omitempty"`
	ID     string         `json:"id"`
	Status DecisionStatus `json:"status"`
}

// CaseAnswer is the designer's answer to one place a review gave back: a
// rejection, or an approval with a suggested change.
type CaseAnswer struct {
	Group  ReviewGroup `json:"group"`
	ID     string      `json:"id"`
	Accept bool        `json:"accept"`
	Reason string      `json:"reason"`
}

// CaseRuling is the main agent's judgment of a place that was
// rejected up to the limit or caused a failed execution itself.
type CaseRuling struct {
	Group    ReviewGroup `json:"group"`
	ID       string      `json:"id"`
	Decision string      `json:"decision"`
	Reason   string      `json:"reason"`
	Revision uint64      `json:"revision"`
}

// ReviewResult contains the required per-manifest source, point, and case
// decisions.  SetStatus is retained for diagnostics but cannot replace the
// item-level decisions.
type ReviewResult struct {
	SharedStepDecisions []ReviewDecision `json:"sharedStepDecisions,omitempty"`
	Binding             ManifestBinding  `json:"binding"`
	Scope               ScopeMode        `json:"scope"`
	SourceDecisions     []ReviewDecision `json:"sourceDecisions"`
	PointDecisions      []ReviewDecision `json:"pointDecisions"`
	CaseDecisions       []ReviewDecision `json:"caseDecisions"`
	UnboundSources      []string         `json:"unboundSources,omitempty"`
	UnboundPoints       []string         `json:"unboundPoints,omitempty"`
	UnboundCases        []string         `json:"unboundCases,omitempty"`
	SetStatus           DecisionStatus   `json:"setStatus,omitempty"`
}

// WhitelistEntry is an approved source-point-case edge.
type WhitelistEntry = CoverageEdge

// ApprovedWhitelist is projection-only output.  Its digest fields bind it to
// the exact source list, manifests, edge map, and review decisions used to
// produce it.
type ApprovedWhitelist struct {
	RequiredSourcesDigest    string                    `json:"requiredSourcesDigest"`
	ManifestDigest           string                    `json:"manifestDigest"`
	MapDigest                string                    `json:"mapDigest"`
	AlternativeVerifications []AlternativeVerification `json:"alternativeVerifications,omitempty"`
	Entries                  []WhitelistEntry          `json:"entries"`
	Digest                   string                    `json:"digest"`
}

// ValidationCandidate identifies the candidate against which execution ran.
type ValidationCandidate struct {
	Identity string `json:"identity"`
	Digest   string `json:"digest,omitempty"`
}

// ExecutionBinding freezes all digests and the candidate identity used by an
// execution report.  ExpectedCaseIDs is the frozen set of approved case IDs.
type ExecutionBinding struct {
	RequiredSourcesDigest string              `json:"requiredSourcesDigest"`
	ManifestDigest        string              `json:"manifestDigest"`
	MapDigest             string              `json:"mapDigest"`
	WhitelistDigest       string              `json:"whitelistDigest"`
	Candidate             ValidationCandidate `json:"candidate"`
	Scope                 ScopeMode           `json:"scope"`
	ExpectedCaseIDs       []string            `json:"expectedCaseIds"`
	ActualCaseIDs         []string            `json:"actualCaseIds"`
}

// ExecutionRecord accounts for one approved source-point-case edge.
type ExecutionRecord struct {
	Procedure              string          `json:"procedure,omitempty"`
	Observation            string          `json:"observation,omitempty"`
	Comparison             string          `json:"comparison,omitempty"`
	ReviewKind             ReviewKind      `json:"reviewKind"`
	SourceID               string          `json:"sourceId"`
	PointID                string          `json:"pointId"`
	CaseID                 string          `json:"caseId"`
	Result                 ExecutionStatus `json:"result"`
	Provenance             Provenance      `json:"provenance"`
	InheritedFromCandidate string          `json:"inheritedFromCandidate,omitempty"`
	ReuseEvidence          string          `json:"reuseEvidence,omitempty"`
}

// ExecutionVerdict aggregates complete semantic case judgments. Unfinished or
// unknown judgments never establish a passing result.
func ExecutionVerdict(records []ExecutionRecord) DecisionStatus {
	for _, record := range records {
		if record.Result != ExecutedPass {
			return StatusFail
		}
	}
	return StatusPass
}

// ExecutionReport is the actual execution/identical inheritance accounting.
// NotExecuted is an explicit projection for callers that want a separate
// collection; records with ProvenanceNotExecuted must still be present in
// Records so the complete partition can be checked.
type ExecutionReport struct {
	Binding     ExecutionBinding  `json:"binding"`
	Records     []ExecutionRecord `json:"records"`
	NotExecuted []CoverageEdge    `json:"notExecuted,omitempty"`
}

// ValidationError is a stable, location-bearing contract error.
type ValidationError struct {
	Code    string
	Path    string
	Message string
}

func (e *ValidationError) Error() string {
	if e.Path == "" {
		return e.Code + ": " + e.Message
	}
	return e.Code + " at " + e.Path + ": " + e.Message
}

// fieldDefects names, as submitted, the required fields that a case lacks and
// the fields that its kind does not use.
func (item AcceptanceCase) fieldDefects(kind ReviewKind) (missing, unused []string) {
	if !nonempty(item.Oracle) {
		missing = append(missing, "oracle")
	}
	entry := []struct{ name, value string }{{"publicEntry", item.PublicEntry}, {"preconditions", item.Preconditions}, {"steps", item.Steps}}
	if kind == ReviewWhitebox {
		if !nonempty(item.TestRef) && len(item.Operations) == 0 {
			missing = append(missing, "test 或 operations")
		}
		for _, field := range entry {
			if nonempty(field.value) {
				unused = append(unused, field.name)
			}
		}
		return missing, unused
	}
	for _, field := range entry {
		if !nonempty(field.value) {
			missing = append(missing, field.name)
		}
	}
	if nonempty(item.TestRef) {
		unused = append(unused, "test")
	}
	return missing, unused
}

func invalid(code, path, message string) error {
	return &ValidationError{Code: code, Path: path, Message: message}
}

const (
	CodeInvalidBinding       = "INVALID_BINDING"
	CodeInvalidSource        = "INVALID_SOURCE"
	CodeDuplicateID          = "DUPLICATE_ID"
	CodeUnknownID            = "UNKNOWN_ID"
	CodeMissingCoverage      = "MISSING_COVERAGE"
	CodeOrphanEdge           = "ORPHAN_EDGE"
	CodeInvalidCaseBinding   = "INVALID_CASE_BINDING"
	CodeInvalidAlternative   = "INVALID_ALTERNATIVE_VERIFICATION"
	CodeIncompleteReview     = "INCOMPLETE_REVIEW"
	CodeReviewNotPass        = "REVIEW_NOT_PASS"
	CodeDigestMismatch       = "DIGEST_MISMATCH"
	CodeCandidateMismatch    = "CANDIDATE_MISMATCH"
	CodeExecutionSetMismatch = "EXECUTION_SET_MISMATCH"
	CodeExecutionNotPass     = "EXECUTION_NOT_PASS"
)

func nonempty(value string) bool { return strings.TrimSpace(value) != "" }

func validBinding(b SourceBinding) bool {
	return nonempty(b.RunID) && nonempty(b.RequirementRevision) && nonempty(b.SolutionRevision)
}

func validManifestBinding(b ManifestBinding) bool {
	if !validBinding(b.SourceBinding) || !nonempty(b.RouteScope) || !nonempty(b.TopologyScope) {
		return false
	}
	return b.ReviewKind == ReviewBlackbox || b.ReviewKind == ReviewWhitebox || b.ReviewKind == ReviewMerge
}

func uniqueStrings(values []string) (map[string]struct{}, string) {
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		if !nonempty(value) {
			return nil, value
		}
		if _, ok := seen[value]; ok {
			return nil, value
		}
		seen[value] = struct{}{}
	}
	return seen, ""
}

// ValidateRequiredSources validates the authoritative source list and its
// binding without interpreting requirement prose.
func ValidateRequiredSources(required RequiredSources) error {
	if !validBinding(required.Binding) {
		return invalid(CodeInvalidBinding, "requiredSources.binding", "run, requirement revision, and solution revision are required")
	}
	seen := make(map[string]struct{}, len(required.Sources))
	if len(required.Sources) == 0 {
		return invalid(CodeInvalidSource, "requiredSources.sources", "at least one confirmed source is required")
	}
	for i, source := range required.Sources {
		path := fmt.Sprintf("requiredSources.sources[%d]", i)
		if !nonempty(source.SourceID) {
			return invalid(CodeInvalidSource, path+".sourceId", "source ID is required")
		}
		if _, exists := seen[source.SourceID]; exists {
			return invalid(CodeDuplicateID, path+".sourceId", "duplicate source ID")
		}
		seen[source.SourceID] = struct{}{}
		if source.Category != ProductRequirement && source.Category != SolutionConstraint {
			return invalid(CodeInvalidSource, path+".category", "unknown source category")
		}
		if source.Applicability != QAApplicability && source.Applicability != NonQAApplicability {
			return invalid(CodeInvalidSource, path+".applicability", "applicability must be QA or NON_QA")
		}
	}
	return nil
}

// Validate validates every source, selected manifest, edge, and alternative
// verification in deterministic layer order.
func (c CoverageContract) Validate() error {
	if err := ValidateRequiredSources(c.RequiredSources); err != nil {
		return err
	}
	selected := c.SelectedKinds
	if len(selected) == 0 {
		selected = make([]ReviewKind, 0, len(c.Manifests))
		for _, manifest := range c.Manifests {
			selected = append(selected, manifest.Binding.ReviewKind)
		}
	}
	selectedSet := make(map[ReviewKind]struct{}, len(selected))
	for i, kind := range selected {
		if kind != ReviewBlackbox && kind != ReviewWhitebox && kind != ReviewMerge {
			return invalid(CodeInvalidBinding, fmt.Sprintf("selectedKinds[%d]", i), "unknown review kind")
		}
		if _, exists := selectedSet[kind]; exists {
			return invalid(CodeDuplicateID, fmt.Sprintf("selectedKinds[%d]", i), "duplicate review kind")
		}
		selectedSet[kind] = struct{}{}
	}
	if len(c.Manifests) == 0 {
		for _, source := range c.RequiredSources.Sources {
			if source.Applicability == QAApplicability {
				return invalid(CodeMissingCoverage, "manifests", "QA source is absent from every selected manifest: "+source.SourceID)
			}
		}
		if len(selectedSet) != 0 {
			return invalid(CodeMissingCoverage, "manifests", "selected kind has no manifest")
		}
	}

	sourceByID := make(map[string]RequiredSource, len(c.RequiredSources.Sources))
	for _, source := range c.RequiredSources.Sources {
		sourceByID[source.SourceID] = source
	}
	coveredQA := make(map[string]struct{})
	seenKinds := make(map[ReviewKind]struct{}, len(c.Manifests))
	seenPointIDs := make(map[string]AcceptancePoint)
	seenCaseIDs := make(map[string]struct{})
	seenWhiteboxRefs := make(map[string]struct{})
	for mi, manifest := range c.Manifests {
		path := fmt.Sprintf("manifests[%d]", mi)
		if !validManifestBinding(manifest.Binding) {
			return invalid(CodeInvalidBinding, path+".binding", "manifest binding is incomplete or has an unknown kind")
		}
		if !manifest.Binding.SourceBinding.equal(c.RequiredSources.Binding) {
			return invalid(CodeInvalidBinding, path+".binding", "manifest source binding does not match requiredSources")
		}
		if _, ok := selectedSet[manifest.Binding.ReviewKind]; !ok {
			return invalid(CodeInvalidBinding, path+".binding.reviewKind", "manifest uses an unselected kind")
		}
		if _, duplicate := seenKinds[manifest.Binding.ReviewKind]; duplicate {
			return invalid(CodeDuplicateID, path+".binding.reviewKind", "duplicate manifest for review kind")
		}
		seenKinds[manifest.Binding.ReviewKind] = struct{}{}

		sources, duplicate := uniqueStrings(manifest.Sources)
		if duplicate != "" {
			return invalid(CodeDuplicateID, path+".sources", "duplicate or empty manifest source ID")
		}
		if len(sources) == 0 {
			return invalid(CodeMissingCoverage, path+".sources", "manifest must record at least one source")
		}
		for _, sourceID := range slices.Sorted(maps.Keys(sources)) {
			source, exists := sourceByID[sourceID]
			if !exists {
				return invalid(CodeUnknownID, path+".sources", "manifest references unknown source "+sourceID)
			}
			if source.Applicability != QAApplicability {
				return invalid(CodeInvalidSource, path+".sources", "non-QA source appears in a QA manifest")
			}
			coveredQA[sourceID] = struct{}{}
		}

		pointByID := make(map[string]AcceptancePoint, len(manifest.Points))
		for pi, point := range manifest.Points {
			ppath := fmt.Sprintf("%s.points[%d]", path, pi)
			if !nonempty(point.PointID) || !nonempty(point.ObservableBehavior) || !nonempty(point.Oracle) {
				return invalid(CodeInvalidSource, ppath, "point ID, observable behavior, and oracle are required")
			}
			if _, exists := pointByID[point.PointID]; exists {
				return invalid(CodeDuplicateID, ppath+".pointId", "duplicate point ID")
			}
			if prior, exists := seenPointIDs[point.PointID]; exists && prior != point {
				return invalid(CodeDuplicateID, ppath+".pointId", "point ID has conflicting semantics across manifests")
			}
			seenPointIDs[point.PointID] = point
			pointByID[point.PointID] = point
		}
		sharedIDs := map[string]bool{}
		for si, step := range manifest.SharedSteps {
			if err := validateTestFiles(step.Files, fmt.Sprintf("%s.sharedSteps[%d].files", path, si)); err != nil {
				return err
			}
			if err := validateTestFiles(step.Artifacts, fmt.Sprintf("%s.sharedSteps[%d].artifacts", path, si)); err != nil {
				return err
			}
			if err := validateOperations(step.Operations, fmt.Sprintf("%s.sharedSteps[%d].operations", path, si)); err != nil {
				return err
			}
			if strings.TrimSpace(step.ID) == "" || strings.TrimSpace(step.Procedure) == "" {
				return invalid(CodeInvalidCaseBinding, path+".sharedSteps", "shared step id and procedure are required")
			}
			if sharedIDs[step.ID] {
				return invalid(CodeDuplicateID, path+".sharedSteps", "duplicate shared step")
			}
			sharedIDs[step.ID] = true
		}
		caseByID := make(map[string]AcceptanceCase, len(manifest.Cases))
		var defects []string
		for ci, qaCase := range manifest.Cases {
			cpath := fmt.Sprintf("%s.cases[%d]", path, ci)
			if err := validateTestFiles(qaCase.Files, cpath+".files"); err != nil {
				return err
			}
			if err := validateCaseOperations(qaCase, cpath); err != nil {
				return err
			}
			for _, id := range qaCase.SharedSteps {
				if !sharedIDs[id] {
					return invalid(CodeUnknownID, cpath+".sharedSteps", "unknown shared step")
				}
			}
			if !nonempty(qaCase.CaseID) {
				return invalid(CodeInvalidCaseBinding, cpath, "case ID is required")
			}
			if _, exists := caseByID[qaCase.CaseID]; exists {
				return invalid(CodeDuplicateID, cpath+".caseId", "duplicate case ID")
			}
			if _, exists := seenCaseIDs[qaCase.CaseID]; exists {
				return invalid(CodeDuplicateID, cpath+".caseId", "case ID is reused across manifests")
			}
			seenCaseIDs[qaCase.CaseID] = struct{}{}
			caseByID[qaCase.CaseID] = qaCase
			if missing, unused := qaCase.fieldDefects(manifest.Binding.ReviewKind); len(missing)+len(unused) > 0 {
				defect := fmt.Sprintf("用例 %d", ci+1)
				if len(missing) > 0 {
					defect += " 缺少 " + strings.Join(missing, "、")
				}
				if len(unused) > 0 {
					defect += " 不能填 " + strings.Join(unused, "、")
				}
				defects = append(defects, defect)
			}
			if manifest.Binding.ReviewKind == ReviewWhitebox {
				if _, duplicate := seenWhiteboxRefs[qaCase.TestRef]; qaCase.TestRef != "" && duplicate {
					return invalid(CodeDuplicateID, cpath+".testRef", "duplicate whitebox test reference")
				}
				if qaCase.TestRef != "" {
					seenWhiteboxRefs[qaCase.TestRef] = struct{}{}
				}
			}
		}
		if len(defects) > 0 {
			return invalid(CodeInvalidCaseBinding, path+".cases", strings.Join(defects, "；"))
		}

		edges := make(map[string]struct{}, len(manifest.Edges))
		hasSource := make(map[string]struct{})
		hasPoint := make(map[string]struct{})
		hasCase := make(map[string]struct{})
		for ei, edge := range manifest.Edges {
			epath := fmt.Sprintf("%s.edges[%d]", path, ei)
			if _, ok := sources[edge.SourceID]; !ok {
				return invalid(CodeOrphanEdge, epath+".sourceId", "edge source is not declared by this manifest")
			}
			if _, ok := pointByID[edge.PointID]; !ok {
				return invalid(CodeOrphanEdge, epath+".pointId", "edge point is not declared by this manifest")
			}
			if _, ok := caseByID[edge.CaseID]; !ok {
				return invalid(CodeOrphanEdge, epath+".caseId", "edge case is not declared by this manifest")
			}
			if edge.ReviewKind != "" && edge.ReviewKind != manifest.Binding.ReviewKind {
				return invalid(CodeInvalidBinding, epath+".reviewKind", "edge review kind does not match manifest")
			}
			if _, duplicate := edges[edge.key()]; duplicate {
				return invalid(CodeDuplicateID, epath, "duplicate source-point-case edge")
			}
			edges[edge.key()] = struct{}{}
			hasSource[edge.SourceID] = struct{}{}
			hasPoint[edge.PointID] = struct{}{}
			hasCase[edge.CaseID] = struct{}{}
		}
		for _, sourceID := range slices.Sorted(maps.Keys(sources)) {
			if _, ok := hasSource[sourceID]; !ok {
				return invalid(CodeMissingCoverage, path+".sources", "manifest source has no point/case edge: "+sourceID)
			}
		}
		for _, pointID := range slices.Sorted(maps.Keys(pointByID)) {
			if _, ok := hasPoint[pointID]; !ok {
				return invalid(CodeMissingCoverage, path+".points", "point has no source/case edge: "+pointID)
			}
		}
		for _, caseID := range slices.Sorted(maps.Keys(caseByID)) {
			if _, ok := hasCase[caseID]; !ok {
				return invalid(CodeMissingCoverage, path+".cases", "case has no source/point edge: "+caseID)
			}
		}
	}
	selectedKinds := make([]string, 0, len(selectedSet))
	for kind := range selectedSet {
		selectedKinds = append(selectedKinds, string(kind))
	}
	sort.Strings(selectedKinds)
	for _, kindID := range selectedKinds {
		kind := ReviewKind(kindID)
		if _, ok := seenKinds[kind]; !ok {
			return invalid(CodeMissingCoverage, "manifests", "selected kind has no manifest")
		}
	}
	for _, source := range c.RequiredSources.Sources {
		if source.Applicability == QAApplicability {
			if _, ok := coveredQA[source.SourceID]; !ok {
				return invalid(CodeMissingCoverage, "manifests", "QA source is absent from every selected manifest: "+source.SourceID)
			}
		}
	}
	verificationBySource := make(map[string]struct{}, len(c.AlternativeVerifications))
	for i, verification := range c.AlternativeVerifications {
		path := fmt.Sprintf("alternativeVerifications[%d]", i)
		source, exists := sourceByID[verification.SourceID]
		if !exists || source.Applicability != NonQAApplicability {
			return invalid(CodeInvalidAlternative, path+".sourceId", "alternative verification must target a known NON_QA source")
		}
		if _, duplicate := verificationBySource[verification.SourceID]; duplicate {
			return invalid(CodeDuplicateID, path+".sourceId", "duplicate alternative verification")
		}
		verificationBySource[verification.SourceID] = struct{}{}
		if !nonempty(verification.Reason) || !nonempty(verification.Method) || verification.Status != StatusPass || !nonempty(verification.Evidence) {
			return invalid(CodeInvalidAlternative, path, "non-QA verification requires reason, method, PASS, and evidence")
		}
	}
	for _, source := range c.RequiredSources.Sources {
		if source.Applicability == NonQAApplicability {
			if _, ok := verificationBySource[source.SourceID]; !ok {
				return invalid(CodeInvalidAlternative, "alternativeVerifications", "NON_QA source has no PASS verification: "+source.SourceID)
			}
		}
	}
	return nil
}

// Validate is the package-level spelling used by adapters that treat the
// contract as a standalone value.

// RequiredSourcesDigest returns a canonical digest of the authoritative list.
func (c CoverageContract) RequiredSourcesDigest() (string, error) {
	if err := ValidateRequiredSources(c.RequiredSources); err != nil {
		return "", err
	}
	return c.requiredSourcesDigest()
}

func (c CoverageContract) requiredSourcesDigest() (string, error) {
	copyValue := c.RequiredSources
	copyValue.Sources = append([]RequiredSource(nil), copyValue.Sources...)
	sort.Slice(copyValue.Sources, func(i, j int) bool { return copyValue.Sources[i].SourceID < copyValue.Sources[j].SourceID })
	return canonicalDigest(copyValue)
}

// ContractDigests groups the independently bound pre-review digests.
type ContractDigests struct {
	RequiredSourcesDigest string
	ManifestDigest        string
	MapDigest             string
}

// Digests computes all pre-review contract digests in one deterministic call.
func (c CoverageContract) Digests() (ContractDigests, error) {
	if err := c.Validate(); err != nil {
		return ContractDigests{}, err
	}
	return c.digests()
}

func (c CoverageContract) digests() (ContractDigests, error) {
	required, err := c.requiredSourcesDigest()
	if err != nil {
		return ContractDigests{}, err
	}
	manifest, err := c.manifestDigest()
	if err != nil {
		return ContractDigests{}, err
	}
	mapDigest, err := c.mapDigest()
	if err != nil {
		return ContractDigests{}, err
	}
	return ContractDigests{RequiredSourcesDigest: required, ManifestDigest: manifest, MapDigest: mapDigest}, nil
}

// ManifestDigest returns a canonical digest of all manifests, sorted by kind
// and IDs.  Edges intentionally live in MapDigest.
func (c CoverageContract) ManifestDigest() (string, error) {
	if err := c.Validate(); err != nil {
		return "", err
	}
	return c.manifestDigest()
}

func (c CoverageContract) manifestDigest() (string, error) {
	manifests := append([]AcceptanceManifest(nil), c.Manifests...)
	for i := range manifests {
		manifests[i].Sources = append([]string(nil), manifests[i].Sources...)
		manifests[i].Points = append([]AcceptancePoint(nil), manifests[i].Points...)
		manifests[i].Cases = append([]AcceptanceCase(nil), manifests[i].Cases...)
		sort.Strings(manifests[i].Sources)
		sort.Slice(manifests[i].Points, func(a, b int) bool { return manifests[i].Points[a].PointID < manifests[i].Points[b].PointID })
		sort.Slice(manifests[i].Cases, func(a, b int) bool { return manifests[i].Cases[a].CaseID < manifests[i].Cases[b].CaseID })
		manifests[i].SharedSteps = append([]SharedStep(nil), manifests[i].SharedSteps...)
		sort.Slice(manifests[i].SharedSteps, func(a, b int) bool { return manifests[i].SharedSteps[a].ID < manifests[i].SharedSteps[b].ID })
		manifests[i].Edges = nil
	}
	sort.Slice(manifests, func(i, j int) bool { return manifests[i].Binding.ReviewKind < manifests[j].Binding.ReviewKind })
	return canonicalDigest(manifests)
}

// MapDigest returns a canonical digest of all source-point-case edges.
func (c CoverageContract) MapDigest() (string, error) {
	if err := c.Validate(); err != nil {
		return "", err
	}
	return c.mapDigest()
}

func (c CoverageContract) mapDigest() (string, error) {
	type boundMap struct {
		Binding ManifestBinding `json:"binding"`
		Edges   []CoverageEdge  `json:"edges"`
	}
	maps := make([]boundMap, len(c.Manifests))
	for i, manifest := range c.Manifests {
		maps[i] = boundMap{Binding: manifest.Binding, Edges: append([]CoverageEdge(nil), manifest.Edges...)}
		sort.Slice(maps[i].Edges, func(a, b int) bool { return maps[i].Edges[a].key() < maps[i].Edges[b].key() })
	}
	sort.Slice(maps, func(i, j int) bool { return maps[i].Binding.ReviewKind < maps[j].Binding.ReviewKind })
	return canonicalDigest(maps)
}

func canonicalDigest(value any) (string, error) {
	data, err := definition.CanonicalJSON(value)
	if err != nil {
		return "", err
	}
	return definition.Digest(data), nil
}

// Verdict derives the outcome of a structurally validated review from its item decisions.
func (r ReviewResult) Verdict() DecisionStatus {
	for _, group := range ReviewGroups() {
		for _, row := range *r.Decisions(group) {
			if row.Status == StatusFail && !row.Waived {
				return StatusFail
			}
		}
	}
	return StatusPass
}

// ValidateReviews verifies that every item passed or was waived by the user, and
// projects the approved whitelist.  Reviews must contain exactly one result for every
// manifest in the contract.
func (c CoverageContract) ValidateReviews(reviews []ReviewResult) (ApprovedWhitelist, error) {
	return c.validateReviews(reviews, true)
}

// ValidateReviewEvidence checks complete PASS/FAIL decisions without approving
// failed entries or projecting a whitelist.
func (c CoverageContract) ValidateReviewEvidence(reviews []ReviewResult) error {
	_, err := c.validateReviews(reviews, false)
	return err
}
func (c CoverageContract) validateReviews(reviews []ReviewResult, requirePass bool) (ApprovedWhitelist, error) {
	if err := c.Validate(); err != nil {
		return ApprovedWhitelist{}, err
	}
	if len(reviews) != len(c.Manifests) {
		return ApprovedWhitelist{}, invalid(CodeIncompleteReview, "reviews", "one review result is required per manifest")
	}
	manifestByKind := make(map[ReviewKind]AcceptanceManifest, len(c.Manifests))
	for _, manifest := range c.Manifests {
		manifestByKind[manifest.Binding.ReviewKind] = manifest
	}
	seenKinds := make(map[ReviewKind]struct{}, len(reviews))
	entries := make([]WhitelistEntry, 0)
	for ri, review := range reviews {
		path := fmt.Sprintf("reviews[%d]", ri)
		manifest, exists := manifestByKind[review.Binding.ReviewKind]
		if !exists || !review.Binding.equal(manifest.Binding) {
			return ApprovedWhitelist{}, invalid(CodeInvalidBinding, path+".binding", "review binding does not match a manifest")
		}
		if review.Scope != ScopeFull && review.Scope != ScopeAffected {
			return ApprovedWhitelist{}, invalid(CodeIncompleteReview, path+".scope", "review scope must be FULL or AFFECTED")
		}
		if review.SetStatus != "" && review.SetStatus != StatusPass && (requirePass || review.SetStatus != StatusFail) {
			return ApprovedWhitelist{}, invalid(CodeReviewNotPass, path+".setStatus", "set-level review status is not PASS")
		}
		if len(review.UnboundSources) != 0 || len(review.UnboundPoints) != 0 || len(review.UnboundCases) != 0 {
			return ApprovedWhitelist{}, invalid(CodeIncompleteReview, path, "review contains unbound source, point, or case entries")
		}
		if _, duplicate := seenKinds[review.Binding.ReviewKind]; duplicate {
			return ApprovedWhitelist{}, invalid(CodeDuplicateID, path+".binding.reviewKind", "duplicate review result")
		}
		seenKinds[review.Binding.ReviewKind] = struct{}{}
		if err := validateDecisions(review.SourceDecisions, manifest.Sources, path+".sourceDecisions", "source", requirePass); err != nil {
			return ApprovedWhitelist{}, err
		}
		if err := validateDecisions(review.SharedStepDecisions, manifest.ReviewIDs(ReviewSharedStep), path+".sharedStepDecisions", "shared step", requirePass); err != nil {
			return ApprovedWhitelist{}, err
		}
		if err := validatePointDecisions(review.PointDecisions, manifest.ReviewIDs(ReviewPoint), path+".pointDecisions", requirePass); err != nil {
			return ApprovedWhitelist{}, err
		}
		if err := validateDecisions(review.CaseDecisions, manifest.ReviewIDs(ReviewCase), path+".caseDecisions", "case", requirePass); err != nil {
			return ApprovedWhitelist{}, err
		}
		if !requirePass {
			if review.SetStatus != "" && review.SetStatus != review.Verdict() {
				return ApprovedWhitelist{}, invalid(CodeIncompleteReview, path, "set verdict contradicts item decisions")
			}
			continue
		}
		waived := review.waivedCases(manifest)
		for _, edge := range manifest.Edges {
			if slices.Contains(waived, edge.CaseID) {
				continue
			}
			edge.ReviewKind = manifest.Binding.ReviewKind
			entries = append(entries, edge)
		}
	}
	if !requirePass {
		return ApprovedWhitelist{}, nil
	}
	sort.Slice(entries, func(i, j int) bool {
		a, b := entries[i], entries[j]
		if a.ReviewKind != b.ReviewKind {
			return a.ReviewKind < b.ReviewKind
		}
		if a.SourceID != b.SourceID {
			return a.SourceID < b.SourceID
		}
		if a.PointID != b.PointID {
			return a.PointID < b.PointID
		}
		return a.CaseID < b.CaseID
	})
	digests, err := c.digests()
	if err != nil {
		return ApprovedWhitelist{}, err
	}
	w := ApprovedWhitelist{
		RequiredSourcesDigest: digests.RequiredSourcesDigest,
		ManifestDigest:        digests.ManifestDigest,
		MapDigest:             digests.MapDigest,
		Entries:               entries,
	}
	w.AlternativeVerifications = c.sortedAlternatives()
	w.Digest, err = canonicalDigest(w)
	if err != nil {
		return ApprovedWhitelist{}, err
	}
	return w, nil
}

// waivedCases lists the waived cases and those that use a waived shared step.
func (r ReviewResult) waivedCases(manifest AcceptanceManifest) []string {
	var waived []string
	for _, group := range []ReviewGroup{ReviewCase, ReviewSharedStep} {
		for _, row := range *r.Decisions(group) {
			if row.Waived {
				waived = append(waived, manifest.CasesOf(group, row.ID)...)
			}
		}
	}
	return waived
}

func validatePointDecisions(decisions []ReviewDecision, expected []string, path string, requirePass bool) error {
	results := make([]requirement.PointResult, len(decisions))
	for i, decision := range decisions {
		results[i] = requirement.PointResult{PointID: decision.ID, Status: string(decision.Status), Evidence: decision.Reason}
	}
	if err := requirement.ValidatePointResults(expected, results); err != nil {
		mismatch := err.(*requirement.PointResultError)
		code := map[string]string{"INCOMPLETE": CodeIncompleteReview, "UNKNOWN": CodeUnknownID, "DUPLICATE": CodeDuplicateID, "STATUS": CodeReviewNotPass}[mismatch.Kind]
		if mismatch.Index >= 0 {
			suffix := "id"
			if mismatch.Kind == "STATUS" {
				suffix = "status"
			}
			path = fmt.Sprintf("%s[%d].%s", path, mismatch.Index, suffix)
		}
		return invalid(code, path, err.Error())
	}
	if requirePass {
		for i, decision := range decisions {
			if decision.Status != StatusPass && !decision.Waived {
				return invalid(CodeReviewNotPass, fmt.Sprintf("%s[%d].status", path, i), "point decision is not PASS")
			}
		}
	}
	return nil
}

func validateDecisions(decisions []ReviewDecision, expected []string, path, label string, requirePass bool) error {
	if len(decisions) != len(expected) {
		return invalid(CodeIncompleteReview, path, "review must contain exactly one decision for every "+label)
	}
	decided := make(map[string]bool, len(expected))
	for _, id := range expected {
		decided[id] = false
	}
	for i, decision := range decisions {
		duplicate, known := decided[decision.ID]
		if !known {
			return invalid(CodeUnknownID, fmt.Sprintf("%s[%d].id", path, i), "unknown "+label+" ID")
		}
		if duplicate {
			return invalid(CodeDuplicateID, fmt.Sprintf("%s[%d].id", path, i), "duplicate "+label+" decision")
		}
		decided[decision.ID] = true
		if decision.Status != StatusPass && (requirePass && !decision.Waived || decision.Status != StatusFail) {
			return invalid(CodeReviewNotPass, fmt.Sprintf("%s[%d].status", path, i), label+" decision is not PASS")
		}
	}
	return nil
}

// WhitelistDigest computes the digest of a projected whitelist after checking
// that all required digest bindings are present.
func (w ApprovedWhitelist) WhitelistDigest() (string, error) {
	if !nonempty(w.RequiredSourcesDigest) || !nonempty(w.ManifestDigest) || !nonempty(w.MapDigest) {
		return "", invalid(CodeDigestMismatch, "whitelist", "whitelist digest bindings are incomplete")
	}
	copyValue := w
	copyValue.Digest = ""
	digest, err := canonicalDigest(copyValue)
	if err != nil {
		return "", err
	}
	if !nonempty(w.Digest) || w.Digest != digest {
		return "", invalid(CodeDigestMismatch, "whitelist.digest", "whitelist digest does not match its projection")
	}
	return digest, nil
}

func (c CoverageContract) sortedAlternatives() []AlternativeVerification {
	alternatives := append([]AlternativeVerification(nil), c.AlternativeVerifications...)
	sort.Slice(alternatives, func(i, j int) bool { return alternatives[i].SourceID < alternatives[j].SourceID })
	return alternatives
}

func validateWhitelist(c CoverageContract, whitelist ApprovedWhitelist, digests ContractDigests) (map[WhitelistEntry]int, error) {
	if whitelist.RequiredSourcesDigest != digests.RequiredSourcesDigest || whitelist.ManifestDigest != digests.ManifestDigest || whitelist.MapDigest != digests.MapDigest {
		return nil, invalid(CodeDigestMismatch, "whitelist", "whitelist bindings do not match current contract")
	}
	if _, err := whitelist.WhitelistDigest(); err != nil {
		return nil, err
	}
	if !reflect.DeepEqual(c.sortedAlternatives(), whitelist.AlternativeVerifications) {
		return nil, invalid(CodeDigestMismatch, "whitelist.alternativeVerifications", "whitelist non-QA verification projection does not match contract")
	}
	positions := make(map[WhitelistEntry]int, len(whitelist.Entries))
	for _, manifest := range c.Manifests {
		for _, edge := range manifest.Edges {
			edge.ReviewKind = manifest.Binding.ReviewKind
			positions[edge] = -1
		}
	}
	for i, entry := range whitelist.Entries {
		position, ok := positions[entry]
		if !ok {
			return nil, invalid(CodeUnknownID, fmt.Sprintf("whitelist.entries[%d]", i), "whitelist edge is not present in the current map")
		}
		if position >= 0 {
			return nil, invalid(CodeDuplicateID, fmt.Sprintf("whitelist.entries[%d]", i), "duplicate whitelist edge")
		}
		positions[entry] = i
	}
	if len(whitelist.Entries) != len(positions) {
		return nil, invalid(CodeMissingCoverage, "whitelist.entries", "whitelist omits an approved source-point-case edge")
	}
	return positions, nil
}

// ValidateExecution checks candidate/digest bindings and the complete expected
// edge partition.  AFFECTED reports may use inherited PASS records only when a
// source candidate and reuse evidence are both supplied.
func (c CoverageContract) ValidateExecution(whitelist ApprovedWhitelist, report ExecutionReport) error {
	digests, err := c.Digests()
	if err != nil {
		return err
	}
	positions, err := validateWhitelist(c, whitelist, digests)
	if err != nil {
		return err
	}
	return whitelist.validateReport(c.Candidate, report, positions, true)
}

// ReconcileResults accepts complete reports, including genuine failures, against
// the projection just returned by ValidateReviews. External whitelists and PASS
// claims require CoverageContract.ValidateExecution.
func (whitelist ApprovedWhitelist) ReconcileResults(candidate *ValidationCandidate, report ExecutionReport) error {
	positions := make(map[WhitelistEntry]int, len(whitelist.Entries))
	for i, entry := range whitelist.Entries {
		positions[entry] = i
	}
	return whitelist.validateReport(candidate, report, positions, false)
}

func (whitelist ApprovedWhitelist) validateReport(candidate *ValidationCandidate, report ExecutionReport, positions map[WhitelistEntry]int, requirePass bool) error {
	if report.Binding.RequiredSourcesDigest != whitelist.RequiredSourcesDigest || report.Binding.ManifestDigest != whitelist.ManifestDigest || report.Binding.MapDigest != whitelist.MapDigest || report.Binding.WhitelistDigest != whitelist.Digest {
		return invalid(CodeDigestMismatch, "execution.binding", "execution does not match current contract/whitelist digests")
	}
	if !nonempty(report.Binding.Candidate.Identity) {
		return invalid(CodeCandidateMismatch, "execution.binding.candidate.identity", "candidate identity is required")
	}
	if candidate == nil {
		return invalid(CodeCandidateMismatch, "contract.candidate", "current validation candidate is required for execution reconciliation")
	}
	if *candidate != report.Binding.Candidate {
		return invalid(CodeCandidateMismatch, "execution.binding.candidate", "execution candidate does not match the current validation candidate")
	}
	if report.Binding.Scope != ScopeFull && report.Binding.Scope != ScopeAffected {
		return invalid(CodeExecutionSetMismatch, "execution.binding.scope", "scope must be FULL or AFFECTED")
	}
	actualExpected := slices.Clone(report.Binding.ExpectedCaseIDs)
	slices.Sort(actualExpected)
	if !slices.Equal(actualExpected, whitelist.CaseIDs()) {
		return invalid(CodeExecutionSetMismatch, "execution.binding.expectedCaseIds", "expected case ID set does not match whitelist")
	}
	seen := make(map[WhitelistEntry]struct{}, len(report.Records))
	notExecuted := make(map[WhitelistEntry]struct{})
	firstNotExecuted := len(whitelist.Entries)
	actualCases := make(map[string]ReviewKind)
	for i, record := range report.Records {
		path := fmt.Sprintf("execution.records[%d]", i)
		edge := WhitelistEntry{ReviewKind: record.ReviewKind, SourceID: record.SourceID, PointID: record.PointID, CaseID: record.CaseID}
		position, ok := positions[edge]
		if !ok {
			return invalid(CodeUnknownID, path, "execution record is not an approved edge")
		}
		if _, duplicate := seen[edge]; duplicate {
			return invalid(CodeDuplicateID, path, "duplicate execution edge")
		}
		seen[edge] = struct{}{}
		actualCases[record.CaseID] = record.ReviewKind
		if record.Provenance != ProvenanceExecuted && record.Provenance != ProvenanceInherited && record.Provenance != ProvenanceNotExecuted {
			return invalid(CodeExecutionSetMismatch, path+".provenance", "unknown execution provenance")
		}
		if report.Binding.Scope == ScopeFull && record.Provenance != ProvenanceExecuted {
			return invalid(CodeExecutionSetMismatch, path+".provenance", "FULL execution cannot use inherited or not-executed records")
		}
		if record.Provenance == ProvenanceExecuted {
			if record.Result != ExecutedPass && (requirePass || record.Result != ExecutedFail) {
				return invalid(CodeExecutionNotPass, path+".result", "executed result is not EXECUTED_PASS")
			}
			if record.InheritedFromCandidate != "" || record.ReuseEvidence != "" {
				return invalid(CodeExecutionSetMismatch, path, "executed record cannot carry inheritance evidence")
			}
		} else if record.Provenance == ProvenanceInherited {
			if record.Result != ExecutedPass || !nonempty(record.InheritedFromCandidate) || !nonempty(record.ReuseEvidence) {
				return invalid(CodeExecutionNotPass, path, fmt.Sprintf("inherited result %q requires EXECUTED_PASS, a source candidate and reuse evidence", record.Result))
			}
		} else {
			if record.Result == ExecutedPass {
				return invalid(CodeExecutionNotPass, path+".result", "not-executed record cannot be EXECUTED_PASS")
			}
			notExecuted[edge] = struct{}{}
			firstNotExecuted = min(firstNotExecuted, position)
		}
	}
	if report.Binding.Scope == ScopeFull {
		if len(report.NotExecuted) != 0 {
			return invalid(CodeExecutionSetMismatch, "execution.notExecuted", "FULL execution cannot list unexecuted edges")
		}
		if len(seen) != len(positions) {
			return invalid(CodeExecutionSetMismatch, "execution.records", "FULL execution must account for every approved edge")
		}
	} else {
		if len(seen) != len(positions) {
			return invalid(CodeExecutionSetMismatch, "execution.records", "AFFECTED execution must partition every expected edge")
		}
		for _, edge := range report.NotExecuted {
			if edge.ReviewKind == "" {
				// Case IDs are unique across the contract's manifests.
				edge.ReviewKind = actualCases[edge.CaseID]
			}
			if _, ok := positions[edge]; !ok {
				return invalid(CodeExecutionSetMismatch, "execution.notExecuted", "not-executed edge is not approved")
			}
			if _, ok := notExecuted[edge]; !ok {
				return invalid(CodeExecutionSetMismatch, "execution.notExecuted", "not-executed edge is not recorded with NOT_EXECUTED provenance")
			}
			delete(notExecuted, edge)
		}
		if len(notExecuted) != 0 {
			return invalid(CodeExecutionSetMismatch, "execution.notExecuted", "AFFECTED not-executed collection does not match execution records")
		}
	}
	reportedActual := slices.Clone(report.Binding.ActualCaseIDs)
	slices.Sort(reportedActual)
	if !slices.Equal(reportedActual, slices.Sorted(maps.Keys(actualCases))) {
		return invalid(CodeExecutionSetMismatch, "execution.binding.actualCaseIds", "actual case ID set does not match execution records")
	}
	if requirePass && firstNotExecuted < len(whitelist.Entries) {
		return invalid(CodeExecutionNotPass, "execution.records", "edge has no PASS for case "+whitelist.Entries[firstNotExecuted].CaseID)
	}
	return nil
}
