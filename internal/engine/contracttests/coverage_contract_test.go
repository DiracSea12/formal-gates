package contracttests

import (
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
)

// The helpers in this file are intentionally local to the QA-design tests.
// They build the confirmed source/manifest graph directly instead of calling
// any of the implementation's test fixtures.
func coverageBinding() qa.SourceBinding {
	return qa.SourceBinding{RunID: "coverage-run", RequirementRevision: "req-r1", SolutionRevision: "sol-r1"}
}

func coverageManifestBinding(kind qa.ReviewKind) qa.ManifestBinding {
	return qa.ManifestBinding{SourceBinding: coverageBinding(), ReviewKind: kind, RouteScope: "route-scope", TopologyScope: "master"}
}

func coverageContract() qa.CoverageContract {
	binding := coverageBinding()
	manifest := qa.AcceptanceManifest{
		Binding: coverageManifestBinding(qa.ReviewBlackbox),
		Sources: []string{"REQ-A"},
		Points: []qa.AcceptancePoint{
			{PointID: "POINT-A", ObservableBehavior: "the contract is checked", Oracle: "validation returns no error"},
			{PointID: "POINT-B", ObservableBehavior: "the map is projected", Oracle: "all edges remain addressable"},
		},
		Cases: []qa.AcceptanceCase{
			{CaseID: "CASE-A", PublicEntry: "formal-gates coverage validate", Preconditions: "a JSON contract is available", Steps: "invoke the documented coverage entry", Oracle: "the result reports valid=true"},
			{CaseID: "CASE-B", PublicEntry: "formal-gates coverage project-whitelist", Preconditions: "a valid manifest review is available", Steps: "invoke the documented whitelist entry", Oracle: "the result contains approved entries"},
		},
		Edges: []qa.CoverageEdge{
			{SourceID: "REQ-A", PointID: "POINT-A", CaseID: "CASE-A"},
			{SourceID: "REQ-A", PointID: "POINT-A", CaseID: "CASE-B"},
			{SourceID: "REQ-A", PointID: "POINT-B", CaseID: "CASE-A"},
			{SourceID: "REQ-A", PointID: "POINT-B", CaseID: "CASE-B"},
		},
	}
	return qa.CoverageContract{
		RequiredSources: qa.RequiredSources{Binding: binding, Sources: []qa.RequiredSource{{SourceID: "REQ-A", Category: qa.ProductRequirement, Applicability: qa.QAApplicability}}},
		SelectedKinds:   []qa.ReviewKind{qa.ReviewBlackbox},
		Manifests:       []qa.AcceptanceManifest{manifest},
	}
}

func coverageContractWithNonQA() qa.CoverageContract {
	c := coverageContract()
	c.RequiredSources.Sources = append(c.RequiredSources.Sources, qa.RequiredSource{SourceID: "SOL-A", Category: qa.SolutionConstraint, Applicability: qa.NonQAApplicability})
	c.AlternativeVerifications = []qa.AlternativeVerification{{SourceID: "SOL-A", Reason: "no QA point applies", Method: "documented static check", Status: qa.StatusPass, Evidence: "sha256:alternative-proof"}}
	return c
}

func coveragePassReview(c qa.CoverageContract, index int) qa.ReviewResult {
	m := c.Manifests[index]
	review := qa.ReviewResult{Binding: m.Binding, Scope: qa.ScopeFull, SetStatus: qa.StatusPass}
	for _, id := range m.Sources {
		review.SourceDecisions = append(review.SourceDecisions, qa.ReviewDecision{ID: id, Status: qa.StatusPass})
	}
	for _, point := range m.Points {
		review.PointDecisions = append(review.PointDecisions, qa.ReviewDecision{ID: point.PointID, Status: qa.StatusPass})
	}
	for _, qaCase := range m.Cases {
		review.CaseDecisions = append(review.CaseDecisions, qa.ReviewDecision{ID: qaCase.CaseID, Status: qa.StatusPass})
	}
	return review
}

func coverageWhitelistAndFullReport(t *testing.T) (qa.CoverageContract, qa.ApprovedWhitelist, qa.ExecutionReport) {
	t.Helper()
	c := coverageContract()
	w, err := c.ValidateReviews([]qa.ReviewResult{coveragePassReview(c, 0)})
	if err != nil {
		t.Fatalf("project whitelist: %v", err)
	}
	digests, err := c.Digests()
	if err != nil {
		t.Fatalf("contract digests: %v", err)
	}
	whitelistDigest, err := w.WhitelistDigest()
	if err != nil {
		t.Fatalf("whitelist digest: %v", err)
	}
	report := qa.ExecutionReport{Binding: qa.ExecutionBinding{
		RequiredSourcesDigest: digests.RequiredSourcesDigest,
		ManifestDigest:        digests.ManifestDigest,
		MapDigest:             digests.MapDigest,
		WhitelistDigest:       whitelistDigest,
		Candidate:             qa.ValidationCandidate{Identity: "candidate-current", Digest: "sha256:candidate"},
		Scope:                 qa.ScopeFull,
		ExpectedCaseIDs:       []string{"CASE-A", "CASE-B"},
		ActualCaseIDs:         []string{"CASE-A", "CASE-B"},
	}}
	current := report.Binding.Candidate
	c.Candidate = &current
	for _, entry := range w.Entries {
		report.Records = append(report.Records, qa.ExecutionRecord{ReviewKind: entry.ReviewKind, SourceID: entry.SourceID, PointID: entry.PointID, CaseID: entry.CaseID, Result: qa.ExecutedPass, Provenance: qa.ProvenanceExecuted})
	}
	return c, w, report
}

func coverageCode(t *testing.T, err error, want string) *qa.ValidationError {
	t.Helper()
	if err == nil {
		t.Fatalf("expected validation error %s", want)
	}
	var validationErr *qa.ValidationError
	if !errors.As(err, &validationErr) {
		t.Fatalf("error %v is not a ValidationError", err)
	}
	if validationErr.Code != want {
		t.Fatalf("error code = %s, want %s (%v)", validationErr.Code, want, err)
	}
	if validationErr.Path == "" || validationErr.Message == "" {
		t.Fatalf("validation error lacks stable location/message: %+v", validationErr)
	}
	return validationErr
}

// A confirmed source list is the sole inventory. Bindings, source IDs,
// categories, and applicability are all required and reject common malformed
// records before manifest traversal starts.
func TestRequiredSourcesRejectMalformedInventory(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*qa.CoverageContract)
		code   string
	}{
		{name: "missing run binding", mutate: func(c *qa.CoverageContract) { c.RequiredSources.Binding.RunID = "" }, code: qa.CodeInvalidBinding},
		{name: "missing requirement revision", mutate: func(c *qa.CoverageContract) { c.RequiredSources.Binding.RequirementRevision = "" }, code: qa.CodeInvalidBinding},
		{name: "missing solution revision", mutate: func(c *qa.CoverageContract) { c.RequiredSources.Binding.SolutionRevision = "" }, code: qa.CodeInvalidBinding},
		{name: "empty source inventory", mutate: func(c *qa.CoverageContract) { c.RequiredSources.Sources = nil }, code: qa.CodeInvalidSource},
		{name: "empty source id", mutate: func(c *qa.CoverageContract) { c.RequiredSources.Sources[0].SourceID = "" }, code: qa.CodeInvalidSource},
		{name: "whitespace source id", mutate: func(c *qa.CoverageContract) { c.RequiredSources.Sources[0].SourceID = "  " }, code: qa.CodeInvalidSource},
		{name: "duplicate source id", mutate: func(c *qa.CoverageContract) {
			c.RequiredSources.Sources = append(c.RequiredSources.Sources, c.RequiredSources.Sources[0])
		}, code: qa.CodeDuplicateID},
		{name: "unknown category", mutate: func(c *qa.CoverageContract) {
			c.RequiredSources.Sources[0].Category = qa.SourceCategory("OTHER")
		}, code: qa.CodeInvalidSource},
		{name: "unknown applicability", mutate: func(c *qa.CoverageContract) {
			c.RequiredSources.Sources[0].Applicability = qa.Applicability("OTHER")
		}, code: qa.CodeInvalidSource},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := coverageContract()
			tc.mutate(&c)
			coverageCode(t, c.Validate(), tc.code)
		})
	}
	childBound := coverageContract()
	childBound.RequiredSources.Binding.ChildID = "child-1"
	childBound.Manifests[0].Binding.ChildID = "child-1"
	if err := childBound.Validate(); err != nil {
		t.Fatalf("matching child binding rejected: %v", err)
	}
}

// Selected review kinds and manifest bindings form a one-to-one scoped
// structure: every selected kind needs exactly one matching manifest, and the
// source/run/revision/route/topology binding must remain intact.
func TestManifestSelectionAndScopeBinding(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*qa.CoverageContract)
		code   string
	}{
		{name: "duplicate selected kind", mutate: func(c *qa.CoverageContract) {
			c.SelectedKinds = []qa.ReviewKind{qa.ReviewBlackbox, qa.ReviewBlackbox}
		}, code: qa.CodeDuplicateID},
		{name: "unknown selected kind", mutate: func(c *qa.CoverageContract) {
			c.SelectedKinds = []qa.ReviewKind{qa.ReviewBlackbox, qa.ReviewKind("OTHER")}
		}, code: qa.CodeInvalidBinding},
		{name: "selected kind has no manifest", mutate: func(c *qa.CoverageContract) {
			c.SelectedKinds = []qa.ReviewKind{qa.ReviewBlackbox, qa.ReviewWhitebox}
		}, code: qa.CodeMissingCoverage},
		{name: "manifest uses unselected kind", mutate: func(c *qa.CoverageContract) { c.SelectedKinds = []qa.ReviewKind{qa.ReviewWhitebox} }, code: qa.CodeInvalidBinding},
		{name: "run binding drift", mutate: func(c *qa.CoverageContract) { c.Manifests[0].Binding.RunID = "other-run" }, code: qa.CodeInvalidBinding},
		{name: "child binding drift", mutate: func(c *qa.CoverageContract) { c.Manifests[0].Binding.ChildID = "child-1" }, code: qa.CodeInvalidBinding},
		{name: "source revision drift", mutate: func(c *qa.CoverageContract) { c.Manifests[0].Binding.RequirementRevision = "req-r2" }, code: qa.CodeInvalidBinding},
		{name: "solution revision drift", mutate: func(c *qa.CoverageContract) { c.Manifests[0].Binding.SolutionRevision = "sol-r2" }, code: qa.CodeInvalidBinding},
		{name: "empty route scope", mutate: func(c *qa.CoverageContract) { c.Manifests[0].Binding.RouteScope = "" }, code: qa.CodeInvalidBinding},
		{name: "empty topology scope", mutate: func(c *qa.CoverageContract) { c.Manifests[0].Binding.TopologyScope = "" }, code: qa.CodeInvalidBinding},
		{name: "edge review kind drift", mutate: func(c *qa.CoverageContract) { c.Manifests[0].Edges[0].ReviewKind = qa.ReviewWhitebox }, code: qa.CodeInvalidBinding},
		{name: "duplicate manifest kind", mutate: func(c *qa.CoverageContract) { c.Manifests = append(c.Manifests, c.Manifests[0]) }, code: qa.CodeDuplicateID},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := coverageContract()
			tc.mutate(&c)
			coverageCode(t, c.Validate(), tc.code)
		})
	}
}

// A source may be covered by more than one selected QA kind. Each manifest is
// independently bound and contributes its own points/cases to the aggregate.
func TestMultiKindManifestsCoverSharedSource(t *testing.T) {
	c := coverageContract()
	c.SelectedKinds = []qa.ReviewKind{qa.ReviewBlackbox, qa.ReviewWhitebox}
	whitebox := qa.AcceptanceManifest{
		Binding: coverageManifestBinding(qa.ReviewWhitebox),
		Sources: []string{"REQ-A"},
		Points:  []qa.AcceptancePoint{{PointID: "POINT-W", ObservableBehavior: "whitebox structure is checked", Oracle: "test reference is bound"}},
		Cases:   []qa.AcceptanceCase{{CaseID: "CASE-W", TestRef: "internal/engine/contracttests/coverage_contract_test.go::TestMultiKindManifestsCoverSharedSource", Oracle: "PASS"}},
		Edges:   []qa.CoverageEdge{{ReviewKind: qa.ReviewWhitebox, SourceID: "REQ-A", PointID: "POINT-W", CaseID: "CASE-W"}},
	}
	c.Manifests = append(c.Manifests, whitebox)
	if err := c.Validate(); err != nil {
		t.Fatalf("valid multi-kind manifest set rejected: %v", err)
	}
	reviews := []qa.ReviewResult{coveragePassReview(c, 0), coveragePassReview(c, 1)}
	w, err := c.ValidateReviews(reviews)
	if err != nil {
		t.Fatalf("multi-kind reviews rejected: %v", err)
	}
	want := []qa.WhitelistEntry{
		{ReviewKind: qa.ReviewBlackbox, SourceID: "REQ-A", PointID: "POINT-A", CaseID: "CASE-A"},
		{ReviewKind: qa.ReviewBlackbox, SourceID: "REQ-A", PointID: "POINT-A", CaseID: "CASE-B"},
		{ReviewKind: qa.ReviewBlackbox, SourceID: "REQ-A", PointID: "POINT-B", CaseID: "CASE-A"},
		{ReviewKind: qa.ReviewBlackbox, SourceID: "REQ-A", PointID: "POINT-B", CaseID: "CASE-B"},
		{ReviewKind: qa.ReviewWhitebox, SourceID: "REQ-A", PointID: "POINT-W", CaseID: "CASE-W"},
	}
	if !slices.Equal(w.Entries, want) {
		t.Fatalf("multi-kind whitelist entries = %+v, want %+v", w.Entries, want)
	}
}

// Every manifest source, point, and case must participate in at least one
// source↔point↔case edge; an otherwise well-formed orphan is still incomplete.
func TestManifestGraphRejectsOrphanObjects(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*qa.CoverageContract)
		code   string
	}{
		{name: "source without edge", mutate: func(c *qa.CoverageContract) {
			c.RequiredSources.Sources = append(c.RequiredSources.Sources, qa.RequiredSource{SourceID: "REQ-B", Category: qa.ProductRequirement, Applicability: qa.QAApplicability})
			c.Manifests[0].Sources = append(c.Manifests[0].Sources, "REQ-B")
		}, code: qa.CodeMissingCoverage},
		{name: "QA source absent from manifest", mutate: func(c *qa.CoverageContract) {
			c.Manifests[0].Sources = nil
		}, code: qa.CodeMissingCoverage},
		{name: "point without edge", mutate: func(c *qa.CoverageContract) {
			c.Manifests[0].Points = append(c.Manifests[0].Points, qa.AcceptancePoint{PointID: "POINT-ORPHAN", ObservableBehavior: "unused", Oracle: "must be rejected"})
		}, code: qa.CodeMissingCoverage},
		{name: "case without edge", mutate: func(c *qa.CoverageContract) {
			c.Manifests[0].Cases = append(c.Manifests[0].Cases, qa.AcceptanceCase{CaseID: "CASE-ORPHAN", PublicEntry: "formal-gates coverage validate", Preconditions: "input", Steps: "invoke", Oracle: "valid"})
		}, code: qa.CodeMissingCoverage},
		{name: "unknown source", mutate: func(c *qa.CoverageContract) { c.Manifests[0].Sources[0] = "REQ-UNKNOWN" }, code: qa.CodeUnknownID},
		{name: "non-QA source in manifest", mutate: func(c *qa.CoverageContract) {
			*c = coverageContractWithNonQA()
			c.Manifests[0].Sources = append(c.Manifests[0].Sources, "SOL-A")
		}, code: qa.CodeInvalidSource},
		{name: "duplicate source", mutate: func(c *qa.CoverageContract) {
			c.Manifests[0].Sources = append(c.Manifests[0].Sources, c.Manifests[0].Sources[0])
		}, code: qa.CodeDuplicateID},
		{name: "duplicate point", mutate: func(c *qa.CoverageContract) {
			c.Manifests[0].Points = append(c.Manifests[0].Points, c.Manifests[0].Points[0])
		}, code: qa.CodeDuplicateID},
		{name: "duplicate case", mutate: func(c *qa.CoverageContract) {
			c.Manifests[0].Cases = append(c.Manifests[0].Cases, c.Manifests[0].Cases[0])
		}, code: qa.CodeDuplicateID},
		{name: "edge references unknown source", mutate: func(c *qa.CoverageContract) { c.Manifests[0].Edges[0].SourceID = "UNKNOWN" }, code: qa.CodeOrphanEdge},
		{name: "edge references unknown point", mutate: func(c *qa.CoverageContract) { c.Manifests[0].Edges[0].PointID = "UNKNOWN" }, code: qa.CodeOrphanEdge},
		{name: "edge references unknown case", mutate: func(c *qa.CoverageContract) { c.Manifests[0].Edges[0].CaseID = "UNKNOWN" }, code: qa.CodeOrphanEdge},
		{name: "duplicate edge", mutate: func(c *qa.CoverageContract) {
			c.Manifests[0].Edges = append(c.Manifests[0].Edges, c.Manifests[0].Edges[0])
		}, code: qa.CodeDuplicateID},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := coverageContract()
			tc.mutate(&c)
			coverageCode(t, c.Validate(), tc.code)
		})
	}
}

// Case records are closed by review kind: blackbox/merge require the public
// entry shape, while whitebox accepts a unique test reference or approved
// operations and forbids public-entry fields.
func TestCaseBindingVariantsAreClosed(t *testing.T) {
	validKinds := []qa.ReviewKind{qa.ReviewBlackbox, qa.ReviewWhitebox, qa.ReviewMerge}
	for _, kind := range validKinds {
		c := coverageContract()
		c.SelectedKinds = []qa.ReviewKind{kind}
		m := c.Manifests[0]
		m.Points = []qa.AcceptancePoint{{PointID: "POINT-A", ObservableBehavior: "the contract is checked", Oracle: "validation returns no error"}}
		m.Binding = coverageManifestBinding(kind)
		m.Cases = []qa.AcceptanceCase{{CaseID: "CASE-CLOSED", Oracle: "observable result"}}
		if kind == qa.ReviewWhitebox {
			m.Cases[0].TestRef = "internal/engine/contracttests/coverage_contract_test.go::TestCaseBindingVariantsAreClosed"
		} else {
			m.Cases[0].PublicEntry = "formal-gates coverage validate"
			m.Cases[0].Preconditions = "JSON fixture"
			m.Cases[0].Steps = "invoke entry"
		}
		c.Manifests = []qa.AcceptanceManifest{m}
		c.Manifests[0].Edges = []qa.CoverageEdge{{SourceID: "REQ-A", PointID: "POINT-A", CaseID: "CASE-CLOSED"}}
		if err := c.Validate(); err != nil {
			t.Fatalf("valid %s case rejected: %v", kind, err)
		}
	}

	invalid := []struct {
		name   string
		mutate func(*qa.AcceptanceCase)
	}{
		{name: "blackbox missing public entry", mutate: func(q *qa.AcceptanceCase) { q.PublicEntry = "" }},
		{name: "blackbox whitespace public entry", mutate: func(q *qa.AcceptanceCase) { q.PublicEntry = "  " }},
		{name: "blackbox missing preconditions", mutate: func(q *qa.AcceptanceCase) { q.Preconditions = "" }},
		{name: "blackbox missing steps", mutate: func(q *qa.AcceptanceCase) { q.Steps = "" }},
		{name: "blackbox carries test ref", mutate: func(q *qa.AcceptanceCase) { q.TestRef = "unexpected" }},
		{name: "blackbox missing oracle", mutate: func(q *qa.AcceptanceCase) { q.Oracle = "" }},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			c := coverageContract()
			tc.mutate(&c.Manifests[0].Cases[0])
			coverageCode(t, c.Validate(), qa.CodeInvalidCaseBinding)
		})
	}
	for _, tc := range []struct {
		name   string
		mutate func(*qa.AcceptanceCase)
	}{
		{name: "whitebox missing ref", mutate: func(q *qa.AcceptanceCase) { q.TestRef = "" }},
		{name: "whitebox carries public fields", mutate: func(q *qa.AcceptanceCase) { q.PublicEntry = "formal-gates coverage validate" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := coverageContract()
			c.SelectedKinds = []qa.ReviewKind{qa.ReviewWhitebox}
			c.Manifests[0].Binding = coverageManifestBinding(qa.ReviewWhitebox)
			c.Manifests[0].Cases[0].PublicEntry = ""
			c.Manifests[0].Cases[0].Preconditions = ""
			c.Manifests[0].Cases[0].Steps = ""
			c.Manifests[0].Cases[0].TestRef = "internal/engine/contracttests/coverage_contract_test.go::TestCaseBindingVariantsAreClosed"
			tc.mutate(&c.Manifests[0].Cases[0])
			coverageCode(t, c.Validate(), qa.CodeInvalidCaseBinding)
		})
	}

	t.Run("duplicate whitebox test reference", func(t *testing.T) {
		c := coverageContract()
		c.SelectedKinds = []qa.ReviewKind{qa.ReviewWhitebox}
		c.Manifests[0].Binding = coverageManifestBinding(qa.ReviewWhitebox)
		c.Manifests[0].Cases = []qa.AcceptanceCase{
			{CaseID: "CASE-W1", TestRef: "internal/engine/contracttests/coverage_contract_test.go::TestCaseBindingVariantsAreClosed", Oracle: "PASS"},
			{CaseID: "CASE-W2", TestRef: "internal/engine/contracttests/coverage_contract_test.go::TestCaseBindingVariantsAreClosed", Oracle: "PASS"},
		}
		c.Manifests[0].Points = []qa.AcceptancePoint{{PointID: "POINT-W", ObservableBehavior: "whitebox structure is checked", Oracle: "test reference is bound"}}
		c.Manifests[0].Edges = []qa.CoverageEdge{{SourceID: "REQ-A", PointID: "POINT-W", CaseID: "CASE-W1"}, {SourceID: "REQ-A", PointID: "POINT-W", CaseID: "CASE-W2"}}
		coverageCode(t, c.Validate(), qa.CodeDuplicateID)
	})
}

// Every NON_QA source needs one documented reason, method, PASS result, and
// evidence record; explanations, unknown sources, duplicate records, and
// non-PASS statuses cannot close the source.
func TestAlternativeVerificationRequiresEvidenceClosure(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*qa.CoverageContract)
		code   string
	}{
		{name: "missing verification", mutate: func(c *qa.CoverageContract) { c.AlternativeVerifications = nil }, code: qa.CodeInvalidAlternative},
		{name: "non-pass status", mutate: func(c *qa.CoverageContract) {
			c.AlternativeVerifications[0].Status = qa.DecisionStatus("PENDING")
		}, code: qa.CodeInvalidAlternative},
		{name: "missing evidence", mutate: func(c *qa.CoverageContract) { c.AlternativeVerifications[0].Evidence = "" }, code: qa.CodeInvalidAlternative},
		{name: "unknown source", mutate: func(c *qa.CoverageContract) { c.AlternativeVerifications[0].SourceID = "UNKNOWN" }, code: qa.CodeInvalidAlternative},
		{name: "duplicate verification", mutate: func(c *qa.CoverageContract) {
			c.AlternativeVerifications = append(c.AlternativeVerifications, c.AlternativeVerifications[0])
		}, code: qa.CodeDuplicateID},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := coverageContractWithNonQA()
			tc.mutate(&c)
			coverageCode(t, c.Validate(), tc.code)
		})
	}
	if err := coverageContractWithNonQA().Validate(); err != nil {
		t.Fatalf("complete non-QA verification rejected: %v", err)
	}
}

// Review projection is item-complete, binding-scoped, and PASS-only. A set
// status or a partially filled list cannot stand in for source/point/case
// decisions.
func TestReviewProjectionRequiresCompletePassDecisions(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*qa.ReviewResult)
		code   string
	}{
		{name: "missing source decision", mutate: func(r *qa.ReviewResult) { r.SourceDecisions = nil }, code: qa.CodeIncompleteReview},
		{name: "unknown point decision", mutate: func(r *qa.ReviewResult) { r.PointDecisions[0].ID = "UNKNOWN" }, code: qa.CodeUnknownID},
		{name: "duplicate case decision", mutate: func(r *qa.ReviewResult) { r.CaseDecisions[1].ID = r.CaseDecisions[0].ID }, code: qa.CodeDuplicateID},
		{name: "failed point decision", mutate: func(r *qa.ReviewResult) { r.PointDecisions[0].Status = qa.StatusFail }, code: qa.CodeReviewNotPass},
		{name: "set status not pass", mutate: func(r *qa.ReviewResult) { r.SetStatus = qa.StatusFail }, code: qa.CodeReviewNotPass},
		{name: "unbound declaration", mutate: func(r *qa.ReviewResult) { r.UnboundCases = []string{"CASE-A"} }, code: qa.CodeIncompleteReview},
		{name: "invalid scope", mutate: func(r *qa.ReviewResult) { r.Scope = qa.ScopeMode("PARTIAL") }, code: qa.CodeIncompleteReview},
		{name: "binding drift", mutate: func(r *qa.ReviewResult) { r.Binding.RouteScope = "other" }, code: qa.CodeInvalidBinding},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := coverageContract()
			review := coveragePassReview(c, 0)
			tc.mutate(&review)
			_, err := c.ValidateReviews([]qa.ReviewResult{review})
			coverageCode(t, err, tc.code)
		})
	}
	c := coverageContract()
	if _, err := c.ValidateReviews([]qa.ReviewResult{coveragePassReview(c, 0)}); err != nil {
		t.Fatalf("complete review projection rejected: %v", err)
	}
}

// Required-source, manifest, and map digests are canonical projections: input
// ordering does not matter, the digest has sha256: encoding, and digesting
// never reorders caller-owned slices.
func TestCanonicalDigestsIgnoreInputOrder(t *testing.T) {
	c := coverageContract()
	c.RequiredSources.Sources = append(c.RequiredSources.Sources, qa.RequiredSource{SourceID: "REQ-B", Category: qa.ProductRequirement, Applicability: qa.QAApplicability})
	c.Manifests[0].Sources = append(c.Manifests[0].Sources, "REQ-B")
	c.Manifests[0].Edges = append(c.Manifests[0].Edges,
		qa.CoverageEdge{SourceID: "REQ-B", PointID: "POINT-A", CaseID: "CASE-A"},
		qa.CoverageEdge{SourceID: "REQ-B", PointID: "POINT-B", CaseID: "CASE-B"})
	c.SelectedKinds = []qa.ReviewKind{qa.ReviewBlackbox, qa.ReviewWhitebox}
	c.Manifests = append(c.Manifests, qa.AcceptanceManifest{
		Binding: coverageManifestBinding(qa.ReviewWhitebox),
		Sources: []string{"REQ-A"},
		Points:  []qa.AcceptancePoint{{PointID: "POINT-W", ObservableBehavior: "whitebox structure is checked", Oracle: "test reference is bound"}},
		Cases:   []qa.AcceptanceCase{{CaseID: "CASE-W", TestRef: "internal/engine/contracttests/coverage_contract_test.go::TestCanonicalDigestsIgnoreInputOrder", Oracle: "PASS"}},
		Edges:   []qa.CoverageEdge{{ReviewKind: qa.ReviewWhitebox, SourceID: "REQ-A", PointID: "POINT-W", CaseID: "CASE-W"}},
	})
	checkedDigests := func() qa.ContractDigests {
		t.Helper()
		before, err := json.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := definition.CanonicalJSON(c); err != nil {
			t.Fatalf("CanonicalJSON: %v", err)
		}
		digests, err := c.Digests()
		if err != nil {
			t.Fatalf("contract digests: %v", err)
		}
		after, err := json.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		if string(before) != string(after) {
			t.Fatal("digest calculation changed caller-owned contract")
		}
		return digests
	}
	first := checkedDigests()
	sort.Slice(c.RequiredSources.Sources, func(i, j int) bool {
		return c.RequiredSources.Sources[i].SourceID > c.RequiredSources.Sources[j].SourceID
	})
	sort.Slice(c.Manifests[0].Sources, func(i, j int) bool { return c.Manifests[0].Sources[i] > c.Manifests[0].Sources[j] })
	sort.Slice(c.Manifests[0].Points, func(i, j int) bool { return c.Manifests[0].Points[i].PointID > c.Manifests[0].Points[j].PointID })
	sort.Slice(c.Manifests[0].Cases, func(i, j int) bool { return c.Manifests[0].Cases[i].CaseID > c.Manifests[0].Cases[j].CaseID })
	sort.Slice(c.Manifests[0].Edges, func(i, j int) bool {
		return coverageEdgeKey(c.Manifests[0].Edges[i]) > coverageEdgeKey(c.Manifests[0].Edges[j])
	})
	sort.Slice(c.Manifests, func(i, j int) bool { return c.Manifests[i].Binding.ReviewKind > c.Manifests[j].Binding.ReviewKind })
	second := checkedDigests()
	if first != second {
		t.Fatalf("canonical digest changed after reordering: first=%+v second=%+v", first, second)
	}
	if !strings.HasPrefix(first.RequiredSourcesDigest, "sha256:") || !strings.HasPrefix(first.ManifestDigest, "sha256:") || !strings.HasPrefix(first.MapDigest, "sha256:") {
		t.Fatalf("unexpected digest encoding: %+v", first)
	}
}

// Test-only edge key helper avoids depending on unexported implementation
// details while preserving a deterministic order for the permutation above.
func coverageEdgeKey(e qa.CoverageEdge) string {
	return e.SourceID + "\x00" + e.PointID + "\x00" + e.CaseID
}

// FULL execution must account for every approved edge exactly once and cannot
// smuggle inherited/not-executed records or an auxiliary NotExecuted list into
// a full PASS.
func TestFullExecutionRequiresExactExecutedPartition(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*qa.ExecutionReport)
		code   string
	}{
		{name: "missing edge record", mutate: func(r *qa.ExecutionReport) { r.Records = r.Records[:len(r.Records)-1] }, code: qa.CodeExecutionSetMismatch},
		{name: "unknown execution edge", mutate: func(r *qa.ExecutionReport) { r.Records[0].ReviewKind = qa.ReviewWhitebox }, code: qa.CodeUnknownID},
		{name: "executed result is not pass", mutate: func(r *qa.ExecutionReport) { r.Records[0].Result = qa.ExecutedFail }, code: qa.CodeExecutionNotPass},
		{name: "executed record carries inheritance evidence", mutate: func(r *qa.ExecutionReport) { r.Records[0].InheritedFromCandidate = "candidate-old" }, code: qa.CodeExecutionSetMismatch},
		{name: "inherited provenance", mutate: func(r *qa.ExecutionReport) {
			r.Records[0].Provenance = qa.ProvenanceInherited
			r.Records[0].InheritedFromCandidate = "candidate-old"
			r.Records[0].ReuseEvidence = "receipt"
		}, code: qa.CodeExecutionSetMismatch},
		{name: "full not-executed list", mutate: func(r *qa.ExecutionReport) {
			r.NotExecuted = []qa.CoverageEdge{{SourceID: "REQ-A", PointID: "POINT-A", CaseID: "CASE-A"}}
		}, code: qa.CodeExecutionSetMismatch},
		{name: "duplicate edge record", mutate: func(r *qa.ExecutionReport) { r.Records = append(r.Records, r.Records[0]) }, code: qa.CodeDuplicateID},
		{name: "duplicate expected case id", mutate: func(r *qa.ExecutionReport) { r.Binding.ExpectedCaseIDs = []string{"CASE-A", "CASE-A"} }, code: qa.CodeExecutionSetMismatch},
		{name: "expected case drift", mutate: func(r *qa.ExecutionReport) { r.Binding.ExpectedCaseIDs = []string{"CASE-A"} }, code: qa.CodeExecutionSetMismatch},
		{name: "actual case drift", mutate: func(r *qa.ExecutionReport) { r.Binding.ActualCaseIDs = []string{"CASE-A"} }, code: qa.CodeExecutionSetMismatch},
		{name: "unknown execution scope", mutate: func(r *qa.ExecutionReport) { r.Binding.Scope = qa.ScopeMode("PARTIAL") }, code: qa.CodeExecutionSetMismatch},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, w, report := coverageWhitelistAndFullReport(t)
			tc.mutate(&report)
			coverageCode(t, c.ValidateExecution(w, report), tc.code)
		})
	}
	if c, w, report := coverageWhitelistAndFullReport(t); c.ValidateExecution(w, report) != nil {
		t.Fatal("complete FULL execution should validate")
	}
}

// AFFECTED execution permits executed and inherited PASS records only when
// inheritance cites its source candidate and evidence; NOT_EXECUTED records
// must be explicitly partitioned and never count as PASS.
func TestAffectedExecutionRequiresInheritanceEvidence(t *testing.T) {
	c, w, report := coverageWhitelistAndFullReport(t)
	report.Binding.Scope = qa.ScopeAffected
	for i := range report.Records {
		if report.Records[i].CaseID == "CASE-A" {
			continue
		}
		report.Records[i].Provenance = qa.ProvenanceInherited
		report.Records[i].InheritedFromCandidate = "candidate-previous"
		report.Records[i].ReuseEvidence = "view-receipt"
	}
	if err := c.ValidateExecution(w, report); err != nil {
		t.Fatalf("valid affected execution rejected: %v", err)
	}
	cases := []struct {
		name   string
		mutate func(*qa.ExecutionReport)
		code   string
	}{
		{name: "missing source candidate", mutate: func(r *qa.ExecutionReport) { r.Records[1].InheritedFromCandidate = "" }, code: qa.CodeExecutionNotPass},
		{name: "missing reuse evidence", mutate: func(r *qa.ExecutionReport) { r.Records[1].ReuseEvidence = "" }, code: qa.CodeExecutionNotPass},
		{name: "authorized skip is not pass", mutate: func(r *qa.ExecutionReport) { r.Records[1].Result = qa.AuthorizedSkip }, code: qa.CodeExecutionNotPass},
		{name: "not-executed record claims pass", mutate: func(r *qa.ExecutionReport) {
			r.Records[1].Provenance = qa.ProvenanceNotExecuted
			r.Records[1].Result = qa.ExecutedPass
			r.NotExecuted = []qa.CoverageEdge{{ReviewKind: r.Records[1].ReviewKind, SourceID: r.Records[1].SourceID, PointID: r.Records[1].PointID, CaseID: r.Records[1].CaseID}}
		}, code: qa.CodeExecutionNotPass},
		{name: "unknown provenance", mutate: func(r *qa.ExecutionReport) { r.Records[1].Provenance = qa.Provenance("UNKNOWN") }, code: qa.CodeExecutionSetMismatch},
		{name: "not-executed collection missing", mutate: func(r *qa.ExecutionReport) {
			r.Records[1].Provenance = qa.ProvenanceNotExecuted
			r.Records[1].Result = qa.ExecutedUnknown
		}, code: qa.CodeExecutionSetMismatch},
		{name: "not-executed collection has extra edge", mutate: func(r *qa.ExecutionReport) {
			r.NotExecuted = append(r.NotExecuted, qa.CoverageEdge{SourceID: "REQ-A", PointID: "POINT-B", CaseID: "CASE-B"})
		}, code: qa.CodeExecutionSetMismatch},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c2, w2, baseline := coverageWhitelistAndFullReport(t)
			baseline.Binding.Scope = qa.ScopeAffected
			for i := range baseline.Records {
				if baseline.Records[i].CaseID != "CASE-A" {
					baseline.Records[i].Provenance = qa.ProvenanceInherited
					baseline.Records[i].InheritedFromCandidate = "candidate-previous"
					baseline.Records[i].ReuseEvidence = "view-receipt"
				}
			}
			tc.mutate(&baseline)
			coverageCode(t, c2.ValidateExecution(w2, baseline), tc.code)
		})
	}
}

// Execution is bound to all contract/whitelist digests and the independently
// supplied current candidate identity and digest. Any stale binding invalidates the
// report before edge reconciliation.
func TestExecutionRejectsStaleDigestOrCandidateBinding(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*qa.CoverageContract, *qa.ExecutionReport)
		code   string
	}{
		{name: "required digest drift", mutate: func(_ *qa.CoverageContract, r *qa.ExecutionReport) {
			r.Binding.RequiredSourcesDigest = "sha256:stale"
		}, code: qa.CodeDigestMismatch},
		{name: "manifest digest drift", mutate: func(_ *qa.CoverageContract, r *qa.ExecutionReport) {
			r.Binding.ManifestDigest = "sha256:stale"
		}, code: qa.CodeDigestMismatch},
		{name: "map digest drift", mutate: func(_ *qa.CoverageContract, r *qa.ExecutionReport) { r.Binding.MapDigest = "sha256:stale" }, code: qa.CodeDigestMismatch},
		{name: "map relation changes old whitelist", mutate: func(c *qa.CoverageContract, _ *qa.ExecutionReport) {
			c.Manifests[0].Edges = c.Manifests[0].Edges[:len(c.Manifests[0].Edges)-1]
		}, code: qa.CodeDigestMismatch},
		{name: "whitelist digest drift", mutate: func(_ *qa.CoverageContract, r *qa.ExecutionReport) {
			r.Binding.WhitelistDigest = "sha256:stale"
		}, code: qa.CodeDigestMismatch},
		{name: "required source projection changes old whitelist", mutate: func(c *qa.CoverageContract, _ *qa.ExecutionReport) {
			c.RequiredSources.Sources[0].Category = qa.SolutionConstraint
		}, code: qa.CodeDigestMismatch},
		{name: "route scope changes old whitelist", mutate: func(c *qa.CoverageContract, _ *qa.ExecutionReport) {
			c.Manifests[0].Binding.RouteScope = "new-route"
		}, code: qa.CodeDigestMismatch},
		{name: "topology scope changes old whitelist", mutate: func(c *qa.CoverageContract, _ *qa.ExecutionReport) {
			c.Manifests[0].Binding.TopologyScope = "new-topology"
		}, code: qa.CodeDigestMismatch},
		{name: "candidate identity drift", mutate: func(_ *qa.CoverageContract, r *qa.ExecutionReport) {
			r.Binding.Candidate.Identity = "candidate-old"
		}, code: qa.CodeCandidateMismatch},
		{name: "candidate digest drift", mutate: func(_ *qa.CoverageContract, r *qa.ExecutionReport) {
			r.Binding.Candidate.Digest = "sha256:other"
		}, code: qa.CodeCandidateMismatch},
		{name: "candidate identity required", mutate: func(_ *qa.CoverageContract, r *qa.ExecutionReport) { r.Binding.Candidate.Identity = "" }, code: qa.CodeCandidateMismatch},
		{name: "current candidate required", mutate: func(c *qa.CoverageContract, _ *qa.ExecutionReport) { c.Candidate = nil }, code: qa.CodeCandidateMismatch},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, w, report := coverageWhitelistAndFullReport(t)
			tc.mutate(&c, &report)
			coverageCode(t, c.ValidateExecution(w, report), tc.code)
		})
	}
}

// Projection digests cover all approved edges and alternative-verification
// records. Mutating either projection without recomputing its digest is
// detectable and cannot be accepted as a current whitelist.
func TestWhitelistProjectionDigestDetectsMutation(t *testing.T) {
	c := coverageContractWithNonQA()
	w, err := c.ValidateReviews([]qa.ReviewResult{coveragePassReview(c, 0)})
	if err != nil {
		t.Fatalf("project whitelist: %v", err)
	}
	if got, err := w.WhitelistDigest(); err != nil || got != w.Digest {
		t.Fatalf("projected whitelist digest = %q, err=%v, stored=%q", got, err, w.Digest)
	}
	w.AlternativeVerifications[0].Evidence = "sha256:changed"
	if _, err := w.WhitelistDigest(); err == nil {
		t.Fatal("mutated alternative verification retained whitelist digest")
	}
	w, err = c.ValidateReviews([]qa.ReviewResult{coveragePassReview(c, 0)})
	if err != nil {
		t.Fatal(err)
	}
	w.Entries[0].CaseID = "CASE-UNKNOWN"
	if _, err := w.WhitelistDigest(); err == nil {
		t.Fatal("mutated whitelist edge retained whitelist digest")
	}
}
