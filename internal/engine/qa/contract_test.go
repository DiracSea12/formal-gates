package qa

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func fixtureContract() (CoverageContract, []ReviewResult) {
	binding := SourceBinding{RunID: "run-1", ChildID: "", RequirementRevision: "req-1", SolutionRevision: "sol-1"}
	required := RequiredSources{Binding: binding, Sources: []RequiredSource{
		{SourceID: "REQ-1", Category: ProductRequirement, Applicability: QAApplicability},
		{SourceID: "SOL-1", Category: SolutionConstraint, Applicability: NonQAApplicability},
	}}
	blackboxBinding := ManifestBinding{SourceBinding: binding, ReviewKind: ReviewBlackbox, RouteScope: "route-scope", TopologyScope: "master"}
	whiteboxBinding := ManifestBinding{SourceBinding: binding, ReviewKind: ReviewWhitebox, RouteScope: "route-scope", TopologyScope: "master"}
	blackbox := AcceptanceManifest{
		Binding: blackboxBinding,
		Sources: []string{"REQ-1"},
		Points:  []AcceptancePoint{{PointID: "P-1", ObservableBehavior: "first behavior", Oracle: "first oracle"}, {PointID: "P-2", ObservableBehavior: "second behavior", Oracle: "second oracle"}},
		Cases:   []AcceptanceCase{{CaseID: "C-1", PublicEntry: "workflow show", Preconditions: "run exists", Steps: "invoke show", Oracle: "status is printed"}, {CaseID: "C-2", PublicEntry: "workflow status", Preconditions: "run exists", Steps: "invoke status", Oracle: "status is deterministic"}},
		Edges:   []CoverageEdge{{SourceID: "REQ-1", PointID: "P-1", CaseID: "C-1"}, {SourceID: "REQ-1", PointID: "P-1", CaseID: "C-2"}, {SourceID: "REQ-1", PointID: "P-2", CaseID: "C-1"}, {SourceID: "REQ-1", PointID: "P-2", CaseID: "C-2"}},
	}
	whitebox := AcceptanceManifest{
		Binding: whiteboxBinding,
		Sources: []string{"REQ-1"},
		Points:  []AcceptancePoint{{PointID: "P-3", ObservableBehavior: "structural behavior", Oracle: "digest is stable"}},
		Cases:   []AcceptanceCase{{CaseID: "C-3", TestRef: "internal/engine/qa/contract_test.go::TestContractDigestOrder", Oracle: "equal digest"}},
		Edges:   []CoverageEdge{{SourceID: "REQ-1", PointID: "P-3", CaseID: "C-3"}},
	}
	candidate := ValidationCandidate{Identity: "candidate-1"}
	c := CoverageContract{RequiredSources: required, SelectedKinds: []ReviewKind{ReviewBlackbox, ReviewWhitebox}, Manifests: []AcceptanceManifest{blackbox, whitebox}, AlternativeVerifications: []AlternativeVerification{{SourceID: "SOL-1", Reason: "no applicable QA point", Method: "go test", Status: StatusPass, Evidence: "evidence digest"}}, Candidate: &candidate}
	reviews := []ReviewResult{
		{Binding: blackboxBinding, Scope: ScopeFull, SourceDecisions: []ReviewDecision{{ID: "REQ-1", Status: StatusPass}}, PointDecisions: []ReviewDecision{{ID: "P-1", Status: StatusPass}, {ID: "P-2", Status: StatusPass}}, CaseDecisions: []ReviewDecision{{ID: "C-1", Status: StatusPass}, {ID: "C-2", Status: StatusPass}}, SetStatus: StatusPass},
		{Binding: whiteboxBinding, Scope: ScopeFull, SourceDecisions: []ReviewDecision{{ID: "REQ-1", Status: StatusPass}}, PointDecisions: []ReviewDecision{{ID: "P-3", Status: StatusPass}}, CaseDecisions: []ReviewDecision{{ID: "C-3", Status: StatusPass}}, SetStatus: StatusPass},
	}
	return c, reviews
}

func TestContractValidatesManyToManyAndProjectsWhitelist(t *testing.T) {
	c, reviews := fixtureContract()
	if err := c.Validate(); err != nil {
		t.Fatalf("fixture should validate: %v", err)
	}
	w, err := c.ValidateReviews(reviews)
	if err != nil {
		t.Fatalf("reviews should validate: %v", err)
	}
	if len(w.Entries) != 5 || w.Digest == "" {
		t.Fatalf("unexpected whitelist: %#v", w)
	}
}

// A waived case leaves the execution, and so do the cases using a waived shared
// step. A waived source or point only accepts the coverage as it is.
func TestWaivedCasesAreNotExecuted(t *testing.T) {
	for _, test := range []struct {
		group    ReviewGroup
		id       string
		executed []string
	}{
		{ReviewSource, "REQ-1", []string{"C-1", "C-2", "C-3"}},
		{ReviewPoint, "P-2", []string{"C-1", "C-2", "C-3"}},
		{ReviewCase, "C-1", []string{"C-2", "C-3"}},
		{ReviewSharedStep, "prepare", []string{"C-1", "C-3"}},
	} {
		c, reviews := fixtureContract()
		c.Manifests[0].SharedSteps = []SharedStep{{ID: "prepare", Procedure: "prepare the run"}}
		c.Manifests[0].Cases[1].SharedSteps = []string{"prepare"}
		reviews[0].SharedStepDecisions = []ReviewDecision{{ID: "prepare", Status: StatusPass}}
		for i, row := range *reviews[0].Decisions(test.group) {
			if row.ID == test.id {
				(*reviews[0].Decisions(test.group))[i] = ReviewDecision{ID: row.ID, Status: StatusFail, Reason: "left unverified", Waived: true}
			}
		}
		w, err := c.ValidateReviews(reviews)
		if err != nil {
			t.Fatal(test.group, err)
		}
		var executed []string
		for _, entry := range w.Entries {
			executed = append(executed, entry.CaseID)
		}
		slices.Sort(executed)
		if executed = slices.Compact(executed); !slices.Equal(executed, test.executed) {
			t.Fatal(test.group, test.id, executed)
		}
	}
}

func TestContractRejectsMissingQAAndNonQASources(t *testing.T) {
	c, _ := fixtureContract()
	c.Manifests[0].Sources = nil
	var validationErr *ValidationError
	if !errors.As(c.Validate(), &validationErr) || validationErr.Code != CodeMissingCoverage {
		t.Fatalf("expected missing coverage, got %v", c.Validate())
	}
	c, _ = fixtureContract()
	c.Manifests[0].Sources[0] = "SOL-1"
	if !errors.As(c.Validate(), &validationErr) || validationErr.Code != CodeInvalidSource {
		t.Fatalf("expected non-QA manifest rejection, got %v", c.Validate())
	}
}

func TestContractRejectsCaseVariantAndOrphanEdges(t *testing.T) {
	c, _ := fixtureContract()
	c.Manifests[0].Binding.ReviewKind = ReviewWhitebox
	var validationErr *ValidationError
	if !errors.As(c.Validate(), &validationErr) || validationErr.Code != CodeInvalidCaseBinding {
		t.Fatalf("expected case variant rejection, got %v", c.Validate())
	}
	c, _ = fixtureContract()
	c.Manifests[0].Edges[0].PointID = "unknown"
	if !errors.As(c.Validate(), &validationErr) || validationErr.Code != CodeOrphanEdge {
		t.Fatalf("expected orphan edge rejection, got %v", c.Validate())
	}
}

func TestContractDigestOrder(t *testing.T) {
	c, _ := fixtureContract()
	first, err := c.MapDigest()
	if err != nil {
		t.Fatal(err)
	}
	c.Manifests[0].Edges[0], c.Manifests[0].Edges[3] = c.Manifests[0].Edges[3], c.Manifests[0].Edges[0]
	second, err := c.MapDigest()
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatalf("map digest changed with input order: %s != %s", first, second)
	}
	c.Manifests[0].Binding.RouteScope = "changed-route"
	third, err := c.MapDigest()
	if err != nil {
		t.Fatal(err)
	}
	if first == third {
		t.Fatal("map digest did not change when route scope changed")
	}
}

func TestContractExecutionFullAndAffected(t *testing.T) {
	c, reviews := fixtureContract()
	w, err := c.ValidateReviews(reviews)
	if err != nil {
		t.Fatal(err)
	}
	requiredDigest, _ := c.RequiredSourcesDigest()
	manifestDigest, _ := c.ManifestDigest()
	mapDigest, _ := c.MapDigest()
	whitelistDigest, _ := w.WhitelistDigest()
	full := ExecutionReport{Binding: ExecutionBinding{RequiredSourcesDigest: requiredDigest, ManifestDigest: manifestDigest, MapDigest: mapDigest, WhitelistDigest: whitelistDigest, Candidate: ValidationCandidate{Identity: "candidate-1"}, Scope: ScopeFull, ExpectedCaseIDs: []string{"C-1", "C-2", "C-3"}, ActualCaseIDs: []string{"C-1", "C-2", "C-3"}}}
	for _, entry := range w.Entries {
		full.Records = append(full.Records, ExecutionRecord{ReviewKind: entry.ReviewKind, SourceID: entry.SourceID, PointID: entry.PointID, CaseID: entry.CaseID, Result: ExecutedPass, Provenance: ProvenanceExecuted})
	}
	withoutCandidate := c
	withoutCandidate.Candidate = nil
	var validationErr *ValidationError
	if err := withoutCandidate.ValidateExecution(w, full); !errors.As(err, &validationErr) || validationErr.Code != CodeCandidateMismatch || validationErr.Path != "contract.candidate" {
		t.Fatalf("execution without an independent current candidate = %v", err)
	}
	mismatchedCandidate := c
	otherCandidate := ValidationCandidate{Identity: "candidate-other"}
	mismatchedCandidate.Candidate = &otherCandidate
	validationErr = nil
	if err := mismatchedCandidate.ValidateExecution(w, full); !errors.As(err, &validationErr) || validationErr.Code != CodeCandidateMismatch || validationErr.Path != "execution.binding.candidate" {
		t.Fatalf("execution with a mismatched current candidate = %v", err)
	}
	if err := c.ValidateExecution(w, full); err != nil {
		t.Fatalf("bound full execution should validate: %v", err)
	}
	differentCandidate := full
	differentCandidate.Binding.Candidate.Identity = "candidate-old"
	if err := c.ValidateExecution(w, differentCandidate); !errors.As(err, &validationErr) || validationErr.Code != CodeCandidateMismatch || validationErr.Path != "execution.binding.candidate" {
		t.Fatalf("execution for a different candidate = %v", err)
	}
	affected := full
	affected.Binding.Scope = ScopeAffected
	affected.Records = nil
	for _, entry := range w.Entries {
		record := ExecutionRecord{ReviewKind: entry.ReviewKind, SourceID: entry.SourceID, PointID: entry.PointID, CaseID: entry.CaseID}
		if entry.CaseID == "C-1" {
			record.Result, record.Provenance = ExecutedPass, ProvenanceExecuted
		} else {
			record.Result, record.Provenance, record.InheritedFromCandidate, record.ReuseEvidence = ExecutedPass, ProvenanceInherited, "candidate-0", "view-receipt"
		}
		affected.Records = append(affected.Records, record)
	}
	if err := c.ValidateExecution(w, affected); err != nil {
		t.Fatalf("affected execution should validate: %v", err)
	}
	skipped := full
	skipped.Records = append([]ExecutionRecord(nil), full.Records...)
	skipped.Records[0].Result = AuthorizedSkip
	if err := c.ValidateExecution(w, skipped); !errors.As(err, &validationErr) || validationErr.Code != CodeExecutionNotPass || validationErr.Path != "execution.records[0].result" {
		t.Fatalf("authorized skip rejection = %v", err)
	}
	incomplete := full
	incomplete.Binding.ActualCaseIDs = []string{"C-1"}
	if err := c.ValidateExecution(w, incomplete); !errors.As(err, &validationErr) || validationErr.Code != CodeExecutionSetMismatch || validationErr.Path != "execution.binding.actualCaseIds" {
		t.Fatalf("incomplete actual case set rejection = %v", err)
	}

	// A genuine failure is a complete result but cannot establish PASS.
	failed := full
	failed.Records = append([]ExecutionRecord(nil), full.Records...)
	failed.Records[0].Result = ExecutedFail
	if err := w.ReconcileResults(c.Candidate, failed); err != nil {
		t.Fatalf("complete failed result rejected: %v", err)
	}
	if err := c.ValidateExecution(w, failed); !errors.As(err, &validationErr) || validationErr.Code != CodeExecutionNotPass {
		t.Fatalf("failed result supplied PASS: %v", err)
	}
	stale := differentCandidate
	stale.Binding.MapDigest = "other-map"
	for _, check := range []struct {
		report     ExecutionReport
		code, path string
	}{
		{stale, CodeDigestMismatch, "execution.binding"},
		{differentCandidate, CodeCandidateMismatch, "execution.binding.candidate"},
		{incomplete, CodeExecutionSetMismatch, "execution.binding.actualCaseIds"},
		{skipped, CodeExecutionNotPass, "execution.records[0].result"},
	} {
		if err := w.ReconcileResults(c.Candidate, check.report); !errors.As(err, &validationErr) || validationErr.Code != check.code || validationErr.Path != check.path {
			t.Fatalf("expected %s at %s, got %v", check.code, check.path, err)
		}
	}
}

func TestContractExecutionRequiresPassForEveryMappedCase(t *testing.T) {
	c, reviews := fixtureContract()
	w, err := c.ValidateReviews(reviews)
	if err != nil {
		t.Fatal(err)
	}
	requiredDigest, _ := c.RequiredSourcesDigest()
	manifestDigest, _ := c.ManifestDigest()
	mapDigest, _ := c.MapDigest()
	whitelistDigest, _ := w.WhitelistDigest()
	report := ExecutionReport{
		Binding: ExecutionBinding{
			RequiredSourcesDigest: requiredDigest,
			ManifestDigest:        manifestDigest,
			MapDigest:             mapDigest,
			WhitelistDigest:       whitelistDigest,
			Candidate:             ValidationCandidate{Identity: "candidate-1"},
			Scope:                 ScopeAffected,
			ExpectedCaseIDs:       []string{"C-1", "C-2", "C-3"},
			ActualCaseIDs:         []string{"C-1", "C-2", "C-3"},
		},
	}
	for i, entry := range w.Entries {
		record := ExecutionRecord{
			ReviewKind: entry.ReviewKind,
			SourceID:   entry.SourceID,
			PointID:    entry.PointID,
			CaseID:     entry.CaseID,
			Result:     ExecutedPass,
			Provenance: ProvenanceExecuted,
		}
		if i == 1 {
			record.Result = ExecutedUnknown
			record.Provenance = ProvenanceNotExecuted
			report.NotExecuted = append(report.NotExecuted, CoverageEdge{ReviewKind: entry.ReviewKind, SourceID: entry.SourceID, PointID: entry.PointID, CaseID: entry.CaseID})
		}
		report.Records = append(report.Records, record)
	}
	var validationErr *ValidationError
	if err := c.ValidateExecution(w, report); !errors.As(err, &validationErr) {
		t.Fatalf("expected incomplete point execution rejection, got %v", err)
	} else if validationErr.Code != CodeExecutionNotPass {
		t.Fatalf("expected %s, got %s", CodeExecutionNotPass, validationErr.Code)
	}

	// Two different points of the same case must each be accounted for.
	report.Records[3].Result = ExecutedUnknown
	report.Records[3].Provenance = ProvenanceNotExecuted
	report.NotExecuted = append(report.NotExecuted, w.Entries[3])
	for _, kind := range []ReviewKind{ReviewBlackbox, ""} {
		report.NotExecuted[1].PointID = w.Entries[3].PointID
		report.NotExecuted[1].ReviewKind = kind
		if err := w.ReconcileResults(c.Candidate, report); err != nil {
			t.Fatalf("complete not-executed partition with kind %q: %v", kind, err)
		}
		report.NotExecuted[1].PointID = report.NotExecuted[0].PointID
		if err := w.ReconcileResults(c.Candidate, report); !errors.As(err, &validationErr) || validationErr.Code != CodeExecutionSetMismatch || validationErr.Path != "execution.notExecuted" {
			t.Errorf("duplicate not-executed edge with kind %q hid a missing point: %v", kind, err)
		}
	}
}

func TestContractAffectedAuthorizedSkipDiagnosticNamesStatus(t *testing.T) {
	c, reviews := fixtureContract()
	w, err := c.ValidateReviews(reviews)
	if err != nil {
		t.Fatal(err)
	}
	requiredDigest, _ := c.RequiredSourcesDigest()
	manifestDigest, _ := c.ManifestDigest()
	mapDigest, _ := c.MapDigest()
	whitelistDigest, _ := w.WhitelistDigest()
	report := ExecutionReport{
		Binding: ExecutionBinding{
			RequiredSourcesDigest: requiredDigest,
			ManifestDigest:        manifestDigest,
			MapDigest:             mapDigest,
			WhitelistDigest:       whitelistDigest,
			Candidate:             ValidationCandidate{Identity: "candidate-1"},
			Scope:                 ScopeAffected,
			ExpectedCaseIDs:       []string{"C-1", "C-2", "C-3"},
			ActualCaseIDs:         []string{"C-1", "C-2", "C-3"},
		},
	}
	for _, entry := range w.Entries {
		record := ExecutionRecord{
			ReviewKind: entry.ReviewKind,
			SourceID:   entry.SourceID,
			PointID:    entry.PointID,
			CaseID:     entry.CaseID,
			Result:     ExecutedPass,
			Provenance: ProvenanceInherited,
		}
		if entry.CaseID == "C-1" {
			record.Provenance = ProvenanceExecuted
		} else {
			record.InheritedFromCandidate = "candidate-previous"
			record.ReuseEvidence = "view-receipt"
		}
		report.Records = append(report.Records, record)
	}
	report.Records[1].Result = AuthorizedSkip
	var validationErr *ValidationError
	if err := c.ValidateExecution(w, report); !errors.As(err, &validationErr) {
		t.Fatalf("expected AFFECTED AUTHORIZED_SKIP rejection, got %v", err)
	} else if validationErr.Code != CodeExecutionNotPass {
		t.Fatalf("expected %s, got %s", CodeExecutionNotPass, validationErr.Code)
	} else if !strings.Contains(validationErr.Message, string(AuthorizedSkip)) {
		t.Fatalf("diagnostic omitted %s: %q", AuthorizedSkip, validationErr.Message)
	}
}

func TestContractNoQASourcesUseAlternativeVerification(t *testing.T) {
	binding := SourceBinding{RunID: "run", RequirementRevision: "req", SolutionRevision: "sol"}
	c := CoverageContract{RequiredSources: RequiredSources{Binding: binding, Sources: []RequiredSource{{SourceID: "S", Category: SolutionConstraint, Applicability: NonQAApplicability}}}, AlternativeVerifications: []AlternativeVerification{{SourceID: "S", Reason: "none", Method: "manual", Status: StatusPass, Evidence: "proof"}}}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestSharedPreparationKeepsIndependentCasesAndReview(t *testing.T) {
	c, reviews := fixtureContract()
	c.Manifests[0].SharedSteps = []SharedStep{{ID: "fixture", Procedure: "create clean project and capture command output"}}
	for i := range c.Manifests[0].Cases {
		c.Manifests[0].Cases[i].SharedSteps = []string{"fixture"}
	}
	if _, err := c.ValidateReviews(reviews); err == nil {
		t.Fatal("shared preparation missing review accepted")
	}
	reviews[0].SharedStepDecisions = []ReviewDecision{{ID: "fixture", Status: StatusPass}}
	approved, err := c.ValidateReviews(reviews)
	if err != nil {
		t.Fatal(err)
	}
	if len(approved.Entries) != 5 {
		t.Fatal("shared preparation reduced expected coverage")
	}
	digest, _ := c.ManifestDigest()
	c.Manifests[0].SharedSteps[0].Procedure = "changed preparation"
	changed, _ := c.ManifestDigest()
	if changed == digest {
		t.Fatal("shared edit did not change version")
	}
	reviews[0].CaseDecisions[1].Status = StatusFail
	if _, err := c.ValidateReviews(reviews); err == nil {
		t.Fatal("shared approval concealed incorrect case")
	}
	c.Manifests[0].Cases[0].SharedSteps = []string{"unknown"}
	if err := c.Validate(); err == nil {
		t.Fatal("unknown reference accepted")
	}
}
