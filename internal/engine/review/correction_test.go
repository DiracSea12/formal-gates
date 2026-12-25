package review

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestSettledFindingsUseLatestUserDispositionWithoutChangingLedger(t *testing.T) {
	const runID = "run-settled-findings"
	finding := Finding{Severity: "P2", Message: "input boundary", Requirement: "AC-001", NormalPath: "normal entry", ActualError: "missing boundary", Locations: []string{"requirements.md:5"}}
	set, first := mustRecord(t, NewSet(), runID, ProductReview, Dispatch{ID: "product-original", RequirementRevision: "rev-1"}, Result{Status: "PASS", Findings: []Finding{finding, {Severity: "P2", Message: "unsettled concern"}}})
	apply := func(candidate RawCandidate, index int, decision, severity, reason string) {
		t.Helper()
		series, _ := set.Series(candidate.Action)
		set = mustApply(t, set, runID, candidate.RequirementRevision, CorrectionInput{Action: candidate.Action, DispatchID: candidate.DispatchID, RequirementRevision: candidate.RequirementRevision, ResultDigest: candidate.ResultDigest, FindingID: candidate.Findings[index].ID, Decision: decision, Severity: severity, Reason: reason, Source: "user", UserAuthorized: true, Supersedes: LatestDecisionID(series, candidate.ResultDigest, candidate.Findings[index].ID)})
	}
	apply(first, 0, "CONFIRM", "", "confirmed original finding")
	set, second := mustRecord(t, set, runID, ProductReview, Dispatch{ID: "product-repeated", RequirementRevision: "rev-1"}, Result{Status: "PASS", Findings: []Finding{finding}})
	apply(second, 0, "DISMISS", "", "dismissed repeated finding")
	apply(first, 0, "RESEVERITIZE", "P3", "latest original correction")
	set, excluded := mustRecord(t, set, runID, ProductReview, Dispatch{ID: "product-excluded", RequirementRevision: "rev-1"}, Result{Status: "PASS", Findings: []Finding{{Severity: "P2", Message: "excluded concern"}}})
	apply(excluded, 0, "CONFIRM", "", "excluded decision")
	set = mustApply(t, set, runID, "rev-1", CorrectionInput{Action: ProductReview, DispatchID: excluded.DispatchID, RequirementRevision: excluded.RequirementRevision, ResultDigest: excluded.ResultDigest, Decision: "INVALIDATE_RESULT", Invalidity: "INCOMPLETE", Reason: "incomplete round", Source: "user", UserAuthorized: true})
	set, technical := mustRecord(t, set, runID, StartReadiness, Dispatch{ID: "technical-original", RequirementRevision: "rev-1"}, Result{Status: "PASS", Findings: []Finding{{Severity: "P2", Category: "implementation-detail", Message: "technical concern"}}})
	apply(technical, 0, "INVALIDATE_FINDING", "", "premise rejected")
	// A changed review binding retains original settled context. It does not
	// mechanically prove whether that finding's semantic premise changed.
	set = StaleSeries(set, ProductReview, "requirement-change:current", 9)
	before, err := json.Marshal(set)
	if err != nil {
		t.Fatal(err)
	}
	values := SettledFindings(set)
	if len(values) != 2 {
		t.Fatalf("settled facts = %+v", values)
	}
	product, readiness := values[0], values[1]
	if product.Action != ProductReview || product.RequirementRevision != "rev-1" || product.Finding.ID != first.Findings[0].ID || product.Finding.Message != finding.Message || product.Decision != "RESEVERITIZE" || product.EffectiveSeverity != "P3" {
		t.Fatalf("latest source decision was lost: %+v", product)
	}
	if readiness.Action != StartReadiness || readiness.Decision != "INVALIDATE_FINDING" {
		t.Fatalf("technical settlement was lost: %+v", readiness)
	}
	var reopened Set
	if err := json.Unmarshal(before, &reopened); err != nil {
		t.Fatal(err)
	}
	resumed, _ := json.Marshal(SettledFindings(reopened))
	original, _ := json.Marshal(values)
	if string(resumed) != string(original) {
		t.Fatal("serialized reopen changed settled facts")
	}
	values[0].Finding.Locations[0] = "different location"
	after, _ := json.Marshal(set)
	if string(after) != string(before) {
		t.Fatal("projection shared mutable finding locations or changed the ledger")
	}
	if SettledFindings(set)[0].Finding.Locations[0] != finding.Locations[0] {
		t.Fatal("repeated projection changed original finding")
	}
}

func TestSettledFindingsKeepDismissalUntilItsRoundIsExcluded(t *testing.T) {
	const runID = "run-dismissed-finding"
	set, candidate := mustRecord(t, NewSet(), runID, ProductReview, Dispatch{ID: "product", RequirementRevision: "rev-1"}, Result{Status: "PASS", Findings: []Finding{{Severity: "P2", Message: "settled concern"}}})
	set = mustApply(t, set, runID, "rev-1", CorrectionInput{Action: ProductReview, DispatchID: candidate.DispatchID, RequirementRevision: candidate.RequirementRevision, ResultDigest: candidate.ResultDigest, FindingID: candidate.Findings[0].ID, Decision: "DISMISS", Reason: "premise checked", Source: "user", UserAuthorized: true})
	if facts := SettledFindings(set); len(facts) != 1 || facts[0].Decision != "DISMISS" {
		t.Fatalf("dismissed fact = %+v", facts)
	}
	set = mustApply(t, set, runID, "rev-1", CorrectionInput{Action: ProductReview, DispatchID: candidate.DispatchID, RequirementRevision: candidate.RequirementRevision, ResultDigest: candidate.ResultDigest, Decision: "INVALIDATE_RESULT", Invalidity: "STALE", Reason: "round excluded", Source: "user", UserAuthorized: true})
	if facts := SettledFindings(set); len(facts) != 0 {
		t.Fatalf("excluded round leaked settled facts: %+v", facts)
	}
}

func TestFindingDecisionMatrixProjectsSeverityAndBlocking(t *testing.T) {
	cases := []struct {
		name         string
		severity     string
		decision     string
		newSeverity  string
		rationale    string
		wantStatus   string
		wantBlocking int
		wantAdvisory int
		wantErr      string
	}{
		{name: "confirm keeps P1 blocking", severity: "P1", decision: "CONFIRM", wantStatus: "FAIL", wantBlocking: 1},
		{name: "confirm keeps P2 advisory", severity: "P2", decision: "CONFIRM", wantStatus: "PASS", wantAdvisory: 1},
		{name: "dismiss removes the finding", severity: "P1", decision: "DISMISS", wantStatus: "PASS"},
		{name: "invalidate finding removes it", severity: "P2", decision: "INVALIDATE_FINDING", wantStatus: "PASS"},
		{name: "re-severity P1 down to P2 turns advisory", severity: "P1", decision: "RESEVERITIZE", newSeverity: "P2", wantStatus: "PASS", wantAdvisory: 1},
		{name: "re-severity P2 up to P1 turns blocking", severity: "P2", decision: "RESEVERITIZE", newSeverity: "P1", rationale: "the defect blocks the documented entry path", wantStatus: "FAIL", wantBlocking: 1},
		{name: "re-severity P3 stays advisory", severity: "P3", decision: "RESEVERITIZE", newSeverity: "P3", wantStatus: "PASS", wantAdvisory: 1},
		{name: "re-severity to P0 without rationale is rejected", severity: "P2", decision: "RESEVERITIZE", newSeverity: "P0", wantErr: "rationale"},
		{name: "re-severity to P0 with a blank rationale is rejected", severity: "P2", decision: "RESEVERITIZE", newSeverity: "P0", rationale: " ", wantErr: "rationale"},
		{name: "confirm cannot carry a severity", severity: "P1", decision: "CONFIRM", newSeverity: "P2", wantErr: "only for RESEVERITIZE"},
		{name: "dismiss cannot carry a rationale", severity: "P1", decision: "DISMISS", rationale: "extra", wantErr: "only for RESEVERITIZE"},
		{name: "re-severity requires a severity", severity: "P2", decision: "RESEVERITIZE", wantErr: "requires a severity"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runID := "run-matrix"
			set := NewSet()
			set, candidate := mustRecord(t, set, runID, ProductReview, Dispatch{ID: "dispatch-matrix", RequirementRevision: "rev-1"}, Result{Status: "FAIL", Findings: []Finding{{Severity: tc.severity, Message: "matrix finding"}}})
			input := CorrectionInput{
				Action: ProductReview, DispatchID: candidate.DispatchID, ResultDigest: candidate.ResultDigest, RequirementRevision: candidate.RequirementRevision,
				FindingID: candidate.Findings[0].ID, Decision: tc.decision, Severity: tc.newSeverity, SeverityRationale: tc.rationale,
				Reason: "user disposition", Source: "user", UserAuthorized: true, ExpectedEffectiveRevision: 1,
			}
			next, err := ApplyCorrection(set, runID, "rev-1", input)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("expected an error containing %q, got %v", tc.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			series, _ := next.Series(ProductReview)
			if series.Effective.Status != tc.wantStatus || len(series.Effective.BlockingFindingIDs) != tc.wantBlocking || len(series.Effective.AdvisoryFindingIDs) != tc.wantAdvisory {
				t.Fatalf("projection = %s blocking=%v advisory=%v", series.Effective.Status, series.Effective.BlockingFindingIDs, series.Effective.AdvisoryFindingIDs)
			}
			if series.Completed() != 1 || len(series.RawCandidates) != 1 {
				t.Fatalf("disposition changed round accounting: %#v", series)
			}
			if err := Validate(runID, next); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestCorrectionChainMustSupersedeTheCurrentDecision(t *testing.T) {
	runID := "run-chain"
	set := NewSet()
	set, candidate := mustRecord(t, set, runID, ProductReview, Dispatch{ID: "dispatch-chain", RequirementRevision: "rev-1"}, Result{Status: "FAIL", Findings: []Finding{{Severity: "P1", Message: "chain finding"}}})
	findingID := candidate.Findings[0].ID
	binding := CorrectionInput{
		Action: ProductReview, DispatchID: candidate.DispatchID, ResultDigest: candidate.ResultDigest, RequirementRevision: candidate.RequirementRevision,
		FindingID: findingID, Reason: "user disposition", Source: "user", UserAuthorized: true,
	}
	first := binding
	first.Decision = "CONFIRM"
	first.Supersedes = "review-adjudication-doesnotexist"
	first.ExpectedEffectiveRevision = 1
	if _, err := ApplyCorrection(set, runID, "rev-1", first); err == nil || !strings.Contains(err.Error(), "no prior adjudication") {
		t.Fatalf("first disposition with supersedes was accepted: %v", err)
	}
	first.Supersedes = ""
	set = mustApply(t, set, runID, "rev-1", first)
	series, _ := set.Series(ProductReview)
	adjudication := series.Adjudications[0]
	if adjudication.OldValue != "UNADJUDICATED:P1" || adjudication.NewValue != "CONFIRM:P1" || !strings.HasPrefix(adjudication.ID, "review-adjudication-") {
		t.Fatalf("first adjudication values are wrong: %#v", adjudication)
	}
	wrongHop := binding
	wrongHop.Decision = "RESEVERITIZE"
	wrongHop.Severity = "P2"
	wrongHop.Supersedes = "review-correction-doesnotexist"
	wrongHop.ExpectedEffectiveRevision = seriesRevision(set, ProductReview)
	if _, err := ApplyCorrection(set, runID, "rev-1", wrongHop); err == nil || !strings.Contains(err.Error(), "must name the current decision") {
		t.Fatalf("stale supersedes was accepted: %v", err)
	}
	second := binding
	second.Decision = "RESEVERITIZE"
	second.Severity = "P2"
	second.Supersedes = adjudication.ID
	set = mustApply(t, set, runID, "rev-1", second)
	series, _ = set.Series(ProductReview)
	receipt := series.Corrections[0]
	if receipt.Supersedes != adjudication.ID || receipt.OldValue != "CONFIRM:P1" || receipt.NewValue != "RESEVERITIZE:P2" || !strings.HasPrefix(receipt.ID, "review-correction-") {
		t.Fatalf("superseding receipt values are wrong: %#v", receipt)
	}
	if series.Effective.Status != "PASS" {
		t.Fatalf("downgrade to P2 must turn the result advisory: %#v", series.Effective)
	}
	lateHop := binding
	lateHop.Decision = "DISMISS"
	lateHop.Supersedes = adjudication.ID
	lateHop.ExpectedEffectiveRevision = seriesRevision(set, ProductReview)
	if _, err := ApplyCorrection(set, runID, "rev-1", lateHop); err == nil || !strings.Contains(err.Error(), "must name the current decision") {
		t.Fatalf("superseding a non-current decision was accepted: %v", err)
	}
	third := binding
	third.Decision = "DISMISS"
	third.Supersedes = receipt.ID
	set = mustApply(t, set, runID, "rev-1", third)
	series, _ = set.Series(ProductReview)
	if series.Corrections[1].OldValue != "RESEVERITIZE:P2" || series.Corrections[1].NewValue != "DISMISS:P2" {
		t.Fatalf("dismiss over a re-severity must chain the effective values: %#v", series.Corrections[1])
	}
	if LatestDecisionID(series, candidate.ResultDigest, findingID) != series.Corrections[1].ID {
		t.Fatal("latest decision id does not follow the chain head")
	}
	if series.Effective.Status != "PASS" || len(series.Effective.AdvisoryFindingIDs) != 0 {
		t.Fatalf("dismissed finding must leave no projection: %#v", series.Effective)
	}
	if series.Completed() != 1 {
		t.Fatalf("corrections must not consume rounds: %#v", series)
	}
	if err := Validate(runID, set); err != nil {
		t.Fatal(err)
	}
}

func TestSeverityCorrectionsPreserveOriginalAndAcceptedRationale(t *testing.T) {
	runID := "run-rationale"
	set := NewSet()
	set, candidate := mustRecord(t, set, runID, ProductReview, Dispatch{ID: "dispatch-rationale", RequirementRevision: "rev-1"}, Result{Status: "FAIL", Findings: []Finding{{Severity: "P2", SeverityRationale: "original reviewer judgement", Message: "rationale finding"}}})
	binding := CorrectionInput{
		Action: ProductReview, DispatchID: candidate.DispatchID, ResultDigest: candidate.ResultDigest, RequirementRevision: candidate.RequirementRevision,
		FindingID: candidate.Findings[0].ID, Reason: "user disposition", Source: "user", UserAuthorized: true,
	}
	series, _ := set.Series(ProductReview)
	if got := series.RawCandidates[0].Findings[0].SeverityRationale; got != "original reviewer judgement" {
		t.Fatalf("unadjudicated rationale is wrong: %q", got)
	}
	downgrade := binding
	downgrade.Decision = "RESEVERITIZE"
	downgrade.Severity = "P3"
	set = mustApply(t, set, runID, "rev-1", downgrade)
	series, _ = set.Series(ProductReview)
	if got := series.RawCandidates[0].Findings[0].SeverityRationale; got != "original reviewer judgement" {
		t.Fatalf("a rationale-free correction must keep the original rationale: %q", got)
	}
	if decision := series.Adjudications[0]; decision.Severity != "P3" || decision.SeverityRationale != "" {
		t.Fatalf("rationale-free severity disposition changed its accepted evidence: %+v", decision)
	}
	upgrade := binding
	upgrade.Decision = "RESEVERITIZE"
	upgrade.Severity = "P1"
	upgrade.SeverityRationale = "independent blocking justification"
	upgrade.Supersedes = LatestDecisionID(series, candidate.ResultDigest, candidate.Findings[0].ID)
	set = mustApply(t, set, runID, "rev-1", upgrade)
	series, _ = set.Series(ProductReview)
	if got := series.Corrections[0].SeverityRationale; got != "independent blocking justification" {
		t.Fatalf("latest rationale must win: %q", got)
	}
	decision, severity, source := EffectiveFindingDecision(series, candidate.ResultDigest, candidate.Findings[0])
	if decision != "RESEVERITIZE" || severity != "P1" || source != series.Corrections[0].ID || series.RawCandidates[0].Findings[0].SeverityRationale != "original reviewer judgement" {
		t.Fatalf("severity correction lost its accepted source or rewrote the raw rationale: %+v", series)
	}
}

func TestDecisionOnAnEarlierDispositionLeavesTheLedgerUntouched(t *testing.T) {
	runID := "run-cas"
	set := NewSet()
	set, candidate := mustRecord(t, set, runID, ProductReview, Dispatch{ID: "dispatch-cas", RequirementRevision: "rev-1"}, Result{Status: "FAIL", Findings: []Finding{{Severity: "P1", Message: "cas finding"}}})
	input := CorrectionInput{
		Action: ProductReview, DispatchID: candidate.DispatchID, ResultDigest: candidate.ResultDigest, RequirementRevision: candidate.RequirementRevision,
		FindingID: candidate.Findings[0].ID, Decision: "DISMISS", Reason: "user rejects the blocker", Source: "user", UserAuthorized: true,
	}
	set = mustApply(t, set, runID, "rev-1", input)
	snapshot, err := json.Marshal(set)
	if err != nil {
		t.Fatal(err)
	}
	input.Decision, input.Reason = "CONFIRM", "decided while the finding was still open"
	if _, err := ApplyCorrection(set, runID, "rev-1", input); err == nil {
		t.Fatal("a decision taken before the current disposition was accepted")
	}
	after, err := json.Marshal(set)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(snapshot) {
		t.Fatal("conflicting correction mutated the set")
	}
	if err := Validate(runID, set); err != nil {
		t.Fatal(err)
	}
}

func TestWholeResultInvalidationRecyclesTheRoundAndKeepsEvidence(t *testing.T) {
	runID := "run-invalidate"
	set := NewSet()
	set, candidate := mustRecord(t, set, runID, ProductReview, Dispatch{ID: "dispatch-invalidate", RequirementRevision: "rev-1"}, Result{Status: "FAIL", Findings: []Finding{{Severity: "P1", Message: "candidate blocker"}}})
	set = mustApply(t, set, runID, "rev-1", CorrectionInput{
		Action: ProductReview, DispatchID: candidate.DispatchID, ResultDigest: candidate.ResultDigest, RequirementRevision: candidate.RequirementRevision,
		FindingID: candidate.Findings[0].ID, Decision: "DISMISS", Reason: "user rejects the false blocker", Source: "user", UserAuthorized: true,
	})
	series, _ := set.Series(ProductReview)
	if series.Completed() != 1 || series.Effective.Status != "PASS" || len(series.Adjudications) != 1 {
		t.Fatalf("dismiss did not clear the blocker: %#v", series)
	}
	set = mustApply(t, set, runID, "rev-1", CorrectionInput{
		Action: ProductReview, DispatchID: candidate.DispatchID, ResultDigest: candidate.ResultDigest, RequirementRevision: candidate.RequirementRevision,
		Decision: "INVALIDATE_RESULT", Invalidity: "MISBOUND", Reason: "operator verified a whole-result misbinding", Source: "user", UserAuthorized: true,
	})
	series, _ = set.Series(ProductReview)
	if series.Completed() != 0 || series.Effective.Status != "PENDING" || series.Effective.ResultDigest != candidate.ResultDigest || series.Effective.RawStatus != "FAIL" {
		t.Fatalf("invalidation did not return the projection to pending: %#v", series.Effective)
	}
	if len(series.RawCandidates) != 1 || len(series.Adjudications) != 1 || len(series.Corrections) != 1 {
		t.Fatalf("invalidation removed evidence: %#v", series)
	}
	if err := Validate(runID, set); err != nil {
		t.Fatal(err)
	}
	repeat := CorrectionInput{
		Action: ProductReview, DispatchID: candidate.DispatchID, ResultDigest: candidate.ResultDigest, RequirementRevision: candidate.RequirementRevision,
		Decision: "INVALIDATE_RESULT", Invalidity: "STALE", Reason: "second attempt", Source: "user", UserAuthorized: true,
		ExpectedEffectiveRevision: series.Effective.Revision,
	}
	if _, err := ApplyCorrection(set, runID, "rev-1", repeat); err == nil || !strings.Contains(err.Error(), "already invalidated") {
		t.Fatalf("double invalidation was accepted: %v", err)
	}
	findingHop := CorrectionInput{
		Action: ProductReview, DispatchID: candidate.DispatchID, ResultDigest: candidate.ResultDigest, RequirementRevision: candidate.RequirementRevision,
		FindingID: candidate.Findings[0].ID, Decision: "DISMISS", Reason: "late finding hop", Source: "user", UserAuthorized: true,
		ExpectedEffectiveRevision: series.Effective.Revision,
	}
	if _, err := ApplyCorrection(set, runID, "rev-1", findingHop); err == nil || !strings.Contains(err.Error(), "invalidated as a whole") {
		t.Fatalf("finding correction on an excluded result was accepted: %v", err)
	}
}

func TestWholeResultInvalidationRejectsFindingLevelFields(t *testing.T) {
	runID := "run-invalidate-shape"
	set := NewSet()
	set, candidate := mustRecord(t, set, runID, ProductReview, Dispatch{ID: "dispatch-shape", RequirementRevision: "rev-1"}, Result{Status: "FAIL", Findings: []Finding{{Severity: "P1", Message: "shape finding"}}})
	base := CorrectionInput{
		Action: ProductReview, DispatchID: candidate.DispatchID, ResultDigest: candidate.ResultDigest, RequirementRevision: candidate.RequirementRevision,
		Decision: "INVALIDATE_RESULT", Invalidity: "INVALID", Reason: "user invalidates the round", Source: "user", UserAuthorized: true,
		ExpectedEffectiveRevision: 1,
	}
	withFinding := base
	withFinding.FindingID = candidate.Findings[0].ID
	if _, err := ApplyCorrection(set, runID, "rev-1", withFinding); err == nil || !strings.Contains(err.Error(), "does not take a finding id") {
		t.Fatalf("invalidation with a finding id was accepted: %v", err)
	}
	withSeverity := base
	withSeverity.Severity = "P2"
	if _, err := ApplyCorrection(set, runID, "rev-1", withSeverity); err == nil || !strings.Contains(err.Error(), "does not take severity or supersedes") {
		t.Fatalf("invalidation with a severity was accepted: %v", err)
	}
	withSupersedes := base
	withSupersedes.Supersedes = "review-adjudication-doesnotexist"
	if _, err := ApplyCorrection(set, runID, "rev-1", withSupersedes); err == nil || !strings.Contains(err.Error(), "does not take severity or supersedes") {
		t.Fatalf("invalidation with supersedes was accepted: %v", err)
	}
	withBadInvalidity := base
	withBadInvalidity.Invalidity = "WRONG"
	if _, err := ApplyCorrection(set, runID, "rev-1", withBadInvalidity); err == nil || !strings.Contains(err.Error(), "must classify invalidity") {
		t.Fatalf("invalidation with an unknown invalidity was accepted: %v", err)
	}
}

func TestHistoricalInvalidationKeepsTheCurrentEffectiveResult(t *testing.T) {
	runID := "run-historical"
	set := NewSet()
	set, first := mustRecord(t, set, runID, ProductReview, Dispatch{ID: "dispatch-first", RequirementRevision: "rev-1"}, Result{Status: "FAIL", Findings: []Finding{{Severity: "P1", Message: "first blocker"}}})
	set, second := mustRecord(t, set, runID, ProductReview, Dispatch{ID: "dispatch-second", RequirementRevision: "rev-1"}, Result{Status: "PASS", Findings: []Finding{{Severity: "P2", Message: "current advisory"}}})
	series, _ := set.Series(ProductReview)
	beforeRevision := series.Effective.Revision
	set = mustApply(t, set, runID, "rev-1", CorrectionInput{
		Action: ProductReview, DispatchID: first.DispatchID, ResultDigest: first.ResultDigest, RequirementRevision: first.RequirementRevision,
		Decision: "INVALIDATE_RESULT", Invalidity: "INVALID", Reason: "user invalidates the historical result", Source: "user", UserAuthorized: true,
	})
	series, _ = set.Series(ProductReview)
	if series.Completed() != 1 || len(series.RawCandidates) != 2 || len(series.Corrections) != 1 || !ResultExcluded(series, first.ResultDigest) {
		t.Fatalf("historical invalidation did not preserve evidence while removing one round: %#v", series)
	}
	if series.Effective.Status != "PASS" || series.Effective.ResultDigest != second.ResultDigest || series.Effective.Revision != beforeRevision+1 {
		t.Fatalf("historical invalidation overwrote the current effective result: %#v", series.Effective)
	}
	staleHop := CorrectionInput{
		Action: ProductReview, DispatchID: first.DispatchID, ResultDigest: first.ResultDigest, RequirementRevision: first.RequirementRevision,
		FindingID: first.Findings[0].ID, Decision: "DISMISS", Reason: "late correction of a historical finding", Source: "user", UserAuthorized: true,
		ExpectedEffectiveRevision: series.Effective.Revision,
	}
	if _, err := ApplyCorrection(set, runID, "rev-1", staleHop); err == nil || !strings.Contains(err.Error(), "no longer be corrected") {
		t.Fatalf("finding correction on an invalidated historical result was accepted: %v", err)
	}
	set = mustApply(t, set, runID, "rev-1", CorrectionInput{
		Action: ProductReview, DispatchID: second.DispatchID, ResultDigest: second.ResultDigest, RequirementRevision: second.RequirementRevision,
		FindingID: second.Findings[0].ID, Decision: "CONFIRM", Reason: "current result stays adjudicated", Source: "user", UserAuthorized: true,
	})
	if err := Validate(runID, set); err != nil {
		t.Fatal(err)
	}
}

func seriesRevision(set Set, action Action) int {
	series, ok := set.Series(action)
	if !ok {
		return 0
	}
	return series.Effective.Revision
}

func TestFindingCorrectionRequiresTheCurrentRequirementRevision(t *testing.T) {
	runID := "run-stale-revision"
	set := NewSet()
	set, candidate := mustRecord(t, set, runID, StartReadiness, Dispatch{ID: "dispatch-old-revision", RequirementRevision: "old-rev"}, Result{Status: "FAIL", Findings: []Finding{{Severity: "P2", Category: "acceptance-entry", Message: "readiness concern"}}})
	input := CorrectionInput{
		Action: StartReadiness, DispatchID: candidate.DispatchID, ResultDigest: candidate.ResultDigest, RequirementRevision: candidate.RequirementRevision,
		FindingID: candidate.Findings[0].ID, Decision: "DISMISS", Reason: "late user correction", Source: "user", UserAuthorized: true,
		ExpectedEffectiveRevision: seriesRevision(set, StartReadiness),
	}
	if _, err := ApplyCorrection(set, runID, "new-rev", input); err == nil || !strings.Contains(err.Error(), "stale") {
		t.Fatalf("finding correction across a requirement revision change was accepted: %v", err)
	}
	set = StaleSeries(set, StartReadiness, "requirement-change:req-readiness", 7)
	set = mustApply(t, set, runID, "new-rev", CorrectionInput{
		Action: StartReadiness, DispatchID: candidate.DispatchID, ResultDigest: candidate.ResultDigest, RequirementRevision: candidate.RequirementRevision,
		Decision: "INVALIDATE_RESULT", Invalidity: "STALE", Reason: "user invalidates the prior-revision result", Source: "user", UserAuthorized: true,
	})
	series, _ := set.Series(StartReadiness)
	if series.Completed() != 0 || len(series.RawCandidates) != 1 || series.Effective.Status != "PENDING" {
		t.Fatalf("prior-revision invalidation did not return the series to pending: %#v", series)
	}
	if err := Validate(runID, set); err != nil {
		t.Fatal(err)
	}
}

func TestUpstreamBlockingStalesStartReadinessOneWay(t *testing.T) {
	runID := "run-cascade"
	set := NewSet()
	set, productCandidate := mustRecord(t, set, runID, ProductReview, Dispatch{ID: "dispatch-product", RequirementRevision: "rev-1"}, Result{Status: "FAIL", Findings: []Finding{{Severity: "P2", Message: "advisory defect"}}})
	set, _ = mustRecord(t, set, runID, StartReadiness, Dispatch{ID: "dispatch-readiness", RequirementRevision: "rev-1"}, Result{Status: "FAIL", Findings: []Finding{{Severity: "P2", Category: "acceptance-entry", Message: "readiness concern"}}})
	// PASS→PASS 的纠正不级联
	set = mustApply(t, set, runID, "rev-1", CorrectionInput{
		Action: ProductReview, DispatchID: productCandidate.DispatchID, ResultDigest: productCandidate.ResultDigest, RequirementRevision: productCandidate.RequirementRevision,
		FindingID: productCandidate.Findings[0].ID, Decision: "CONFIRM", Reason: "advisory confirmed as P2", Source: "user", UserAuthorized: true,
	})
	if series, _ := set.Series(StartReadiness); series.Effective.Status != "PASS" || series.Effective.Revision != 1 {
		t.Fatalf("advisory confirmation cascaded downstream: %#v", series.Effective)
	}
	// PASS→阻塞 的纠正级联：start-readiness 刷 PENDING，账本与计轮不动
	set = mustApply(t, set, runID, "rev-1", CorrectionInput{
		Action: ProductReview, DispatchID: productCandidate.DispatchID, ResultDigest: productCandidate.ResultDigest, RequirementRevision: productCandidate.RequirementRevision,
		FindingID: productCandidate.Findings[0].ID, Decision: "RESEVERITIZE", Severity: "P1", SeverityRationale: "the defect blocks the documented entry path",
		Supersedes: LatestDecisionID(mustSeries(t, set, ProductReview), productCandidate.ResultDigest, productCandidate.Findings[0].ID),
		Reason:     "upgrade to blocking", Source: "user", UserAuthorized: true,
	})
	product, _ := set.Series(ProductReview)
	downstream, _ := set.Series(StartReadiness)
	if product.Effective.Status != "FAIL" || !strings.EqualFold(product.Effective.DownstreamImpact[0], "start-readiness") {
		t.Fatalf("blocking product review did not mark its own downstream table: %#v", product.Effective)
	}
	if downstream.Effective.Status != "PENDING" || downstream.Effective.Revision != 2 || !strings.HasPrefix(downstream.Effective.Source, "UPSTREAM_CORRECTION:review-") {
		t.Fatalf("upstream correction did not stale start-readiness: %#v", downstream.Effective)
	}
	if len(downstream.Effective.BlockingFindingIDs) != 0 || len(downstream.Effective.AdvisoryFindingIDs) != 0 || !strings.EqualFold(downstream.Effective.DownstreamImpact[0], "slicing") {
		t.Fatalf("staled start-readiness kept projections or lost its impact marker: %#v", downstream.Effective)
	}
	if downstream.Completed() != 1 || len(downstream.RawCandidates) != 1 {
		t.Fatalf("upstream correction mutated the downstream ledger: %#v", downstream)
	}
	if err := Validate(runID, set); err != nil {
		t.Fatal(err)
	}
	// 反向不级联：start-readiness 自身的纠正不触碰 product-review
	before, err := json.Marshal(product)
	if err != nil {
		t.Fatal(err)
	}
	set = mustApply(t, set, runID, "rev-1", CorrectionInput{
		Action: StartReadiness, DispatchID: "dispatch-readiness", ResultDigest: downstream.RawCandidates[0].ResultDigest, RequirementRevision: "rev-1",
		FindingID: downstream.RawCandidates[0].Findings[0].ID, Decision: "RESEVERITIZE", Severity: "P1", SeverityRationale: "the readiness concern blocks the start path",
		Reason: "downstream turns blocking on its own", Source: "user", UserAuthorized: true,
	})
	after, err := json.Marshal(mustSeries(t, set, ProductReview))
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("start-readiness correction touched the product-review series")
	}
	if err := Validate(runID, set); err != nil {
		t.Fatal(err)
	}
}

// TestUpstreamVoidHoldsPendingUntilANewRoundRebuildsIt：产品审纠正把
// PASS 变阻塞后，start-readiness 的上游失效是持久事实——后续对该 series
// 的 finding 级纠正与整轮失效都不得把 effective 复活为 PASS；只有记录
// 新一轮 candidate 才清除失效并重建自身结论。
func TestUpstreamVoidHoldsPendingUntilANewRoundRebuildsIt(t *testing.T) {
	runID := "run-upstream-void"
	set := NewSet()
	set, product := mustRecord(t, set, runID, ProductReview, Dispatch{ID: "dispatch-product", RequirementRevision: "rev-1"}, Result{Status: "FAIL", Findings: []Finding{{Severity: "P2", Message: "advisory defect"}}})
	set, readiness := mustRecord(t, set, runID, StartReadiness, Dispatch{ID: "dispatch-readiness", RequirementRevision: "rev-1"}, Result{Status: "FAIL", Findings: []Finding{{Severity: "P2", Category: "acceptance-entry", Message: "readiness concern"}}})
	if series := mustSeries(t, set, StartReadiness); series.Effective.Status != "PASS" || series.UpstreamVoid {
		t.Fatalf("advisory-only readiness must start effective PASS without void: %#v", series.Effective)
	}
	set = mustApply(t, set, runID, "rev-1", CorrectionInput{
		Action: ProductReview, DispatchID: product.DispatchID, ResultDigest: product.ResultDigest, RequirementRevision: product.RequirementRevision,
		FindingID: product.Findings[0].ID, Decision: "RESEVERITIZE", Severity: "P1", SeverityRationale: "the defect blocks the documented entry path",
		Reason: "upgrade to blocking", Source: "user", UserAuthorized: true,
	})
	series := mustSeries(t, set, StartReadiness)
	if series.Effective.Status != "PENDING" || !series.UpstreamVoid {
		t.Fatalf("upstream correction did not void start-readiness: %#v", series.Effective)
	}
	voidedDigest := series.Effective.ResultDigest
	impact := downstreamImpact(StartReadiness)

	// finding 级纠正：重投影本会把驳回项变 PASS，失效事实必须压住它。
	set = mustApply(t, set, runID, "rev-1", CorrectionInput{
		Action: StartReadiness, DispatchID: readiness.DispatchID, ResultDigest: readiness.ResultDigest, RequirementRevision: readiness.RequirementRevision,
		FindingID: readiness.Findings[0].ID, Decision: "DISMISS", Reason: "concern retracted under the void", Source: "user", UserAuthorized: true,
	})
	series = mustSeries(t, set, StartReadiness)
	if series.Effective.Status != "PENDING" || series.UpstreamVoid != true || series.Effective.ResultDigest != voidedDigest {
		t.Fatalf("finding correction revived the voided PASS: %#v", series.Effective)
	}
	if len(series.Effective.BlockingFindingIDs) != 0 || len(series.Effective.AdvisoryFindingIDs) != 0 || !slices.Equal(series.Effective.DownstreamImpact, impact) {
		t.Fatalf("held effective retained projections or lost its impact table: %#v", series.Effective)
	}

	// 整轮失效：投影同样保持 PENDING，只推进代数。
	set = mustApply(t, set, runID, "rev-1", CorrectionInput{
		Action: StartReadiness, DispatchID: readiness.DispatchID, ResultDigest: readiness.ResultDigest, RequirementRevision: readiness.RequirementRevision,
		Decision: "INVALIDATE_RESULT", Invalidity: "STALE", Reason: "the round predates the upstream correction", Source: "user", UserAuthorized: true,
	})
	series = mustSeries(t, set, StartReadiness)
	if series.Effective.Status != "PENDING" || !series.UpstreamVoid || series.Completed() != 0 {
		t.Fatalf("whole-result invalidation mishandled the void: status=%s void=%v completed=%d", series.Effective.Status, series.UpstreamVoid, series.Completed())
	}
	if err := Validate(runID, set); err != nil {
		t.Fatal(err)
	}

	// 新一轮 start-readiness：重建自身结论，失效清除、effective 复活。
	set, _ = mustRecord(t, set, runID, StartReadiness, Dispatch{ID: "dispatch-readiness-2", RequirementRevision: "rev-1"}, Result{Status: "PASS"})
	series = mustSeries(t, set, StartReadiness)
	if series.UpstreamVoid || series.Effective.Status != "PASS" || series.Completed() != 1 {
		t.Fatalf("a fresh round must rebuild the series conclusion: void=%v %#v completed=%d", series.UpstreamVoid, series.Effective, series.Completed())
	}
	if err := Validate(runID, set); err != nil {
		t.Fatal(err)
	}
}

func mustSeries(t *testing.T, set Set, action Action) Series {
	t.Helper()
	series, ok := set.Series(action)
	if !ok {
		t.Fatalf("unknown action %s", action)
	}
	return series
}

func TestRecordingABlockingRoundMarksOnlyItsOwnSeries(t *testing.T) {
	runID := "run-record-impact"
	set := NewSet()
	set, _ = mustRecord(t, set, runID, ProductReview, Dispatch{ID: "dispatch-clean", RequirementRevision: "rev-1"}, Result{Status: "PASS"})
	set, _ = mustRecord(t, set, runID, StartReadiness, Dispatch{ID: "dispatch-ready", RequirementRevision: "rev-1"}, Result{Status: "PASS"})
	set, _ = mustRecord(t, set, runID, ProductReview, Dispatch{ID: "dispatch-blocking", RequirementRevision: "rev-1"}, Result{Status: "FAIL", Findings: []Finding{{Severity: "P1", Message: "late blocker"}}})
	product := mustSeries(t, set, ProductReview)
	if product.Effective.Status != "FAIL" || len(product.Effective.DownstreamImpact) != len(downstreamImpact(ProductReview)) {
		t.Fatalf("PASS→FAIL record did not mark the product table: %#v", product.Effective)
	}
	downstream := mustSeries(t, set, StartReadiness)
	if downstream.Effective.Status != "PASS" || downstream.Effective.Revision != 1 || len(downstream.Effective.DownstreamImpact) != 0 {
		t.Fatalf("record must not restale the other series by itself: %#v", downstream.Effective)
	}
	if err := Validate(runID, set); err != nil {
		t.Fatal(err)
	}
}

func TestStaleSeriesKeepsAccountingAndUnselectedAction(t *testing.T) {
	runID := "run-scoped-stale"
	set := NewSet()
	set, _ = mustRecord(t, set, runID, ProductReview, Dispatch{ID: "dispatch-product", RequirementRevision: "rev-1"}, Result{Status: "FAIL", Findings: []Finding{{Severity: "P1", Message: "product blocker"}}})
	set, _ = mustRecord(t, set, runID, StartReadiness, Dispatch{ID: "dispatch-readiness", RequirementRevision: "rev-1"}, Result{Status: "PASS"})
	original := cloneSet(t, set)
	for _, action := range []Action{ProductReview, StartReadiness} {
		t.Run(string(action), func(t *testing.T) {
			source := "requirement-change:req-redo-" + string(action)
			staled := StaleSeries(set, action, source, 7)
			series := mustSeries(t, staled, action)
			if series.Effective.Status != "PENDING" || series.Effective.Source != source || series.Effective.Revision != 2 {
				t.Fatalf("%s was not staled: %#v", action, series.Effective)
			}
			if len(series.Effective.BlockingFindingIDs) != 0 || len(series.Effective.AdvisoryFindingIDs) != 0 {
				t.Fatalf("%s kept finding projections after stale: %#v", action, series.Effective)
			}
			if !slices.Equal(series.Effective.DownstreamImpact, downstreamImpact(action)) {
				t.Fatalf("%s lost its stale impact marker: %#v", action, series.Effective)
			}
			if series.Completed() != 1 || len(series.RawCandidates) != 1 || series.FreshFloor != 7 || !series.FreshOwed {
				t.Fatalf("%s accounting or redo obligation is wrong: %#v", action, series)
			}
			want := cloneSet(t, original)
			selected := &want.ProductReview
			if action == StartReadiness {
				selected = &want.StartReadiness
			}
			previous := selected.Effective
			selected.Effective = EffectiveStatus{
				Status: "PENDING", RawStatus: previous.RawStatus, ResultDigest: previous.ResultDigest,
				RequirementRevision: "rev-1", Revision: 2, Source: source,
				BlockingFindingIDs: []string{}, AdvisoryFindingIDs: []string{}, DownstreamImpact: downstreamImpact(action),
			}
			selected.FreshFloor, selected.FreshOwed = 7, true
			if !reflect.DeepEqual(staled, want) || !reflect.DeepEqual(set, original) {
				t.Fatal("stale changed evidence, accounting, the unselected action, or the input set")
			}
			if err := Validate(runID, staled); err != nil {
				t.Fatal(err)
			}
			staled, _ = mustRecord(t, staled, runID, action, Dispatch{ID: "dispatch-fresh", RequirementRevision: "rev-2"}, Result{Status: "PASS"})
			fresh := mustSeries(t, staled, action)
			if fresh.Effective.Status != "PASS" || fresh.Effective.RequirementRevision != "rev-2" || fresh.Completed() != 2 {
				t.Fatalf("fresh revision did not reopen the series: %#v", fresh)
			}
		})
	}
}

func TestConfirmedBlockingProjectionBindsTheRequirementRevision(t *testing.T) {
	runID := "run-confirmed"
	set := NewSet()
	set, candidate := mustRecord(t, set, runID, ProductReview, Dispatch{ID: "dispatch-confirm", RequirementRevision: "rev-1"}, Result{Status: "FAIL", Findings: []Finding{{Severity: "P1", Message: "confirmed requirement defect"}}})
	set = mustApply(t, set, runID, "rev-1", CorrectionInput{
		Action: ProductReview, DispatchID: candidate.DispatchID, ResultDigest: candidate.ResultDigest, RequirementRevision: candidate.RequirementRevision,
		FindingID: candidate.Findings[0].ID, Decision: "CONFIRM", Reason: "user confirms the requirement defect", Source: "user", UserAuthorized: true,
	})
	series := mustSeries(t, set, ProductReview)
	// Controller 的换版复审门槛由这两个投影字段派生：阻塞 finding 非空且
	// revision 仍是绑定值。
	if len(series.Effective.BlockingFindingIDs) != 1 || series.Effective.RequirementRevision != "rev-1" {
		t.Fatalf("confirmed blocker projection is not derivable: %#v", series.Effective)
	}
	// 未处置或已确认 P0/P1 阻塞（refactor-plan/final-implementation-draft.md
	// §4.4）：同 revision 的新一轮 PASS 不改聚合——已确认阻塞跨候选存在，
	// 直至被驳回/判无效或换到已确认的新 revision。
	set, _ = mustRecord(t, set, runID, ProductReview, Dispatch{ID: "dispatch-again", RequirementRevision: "rev-1"}, Result{Status: "PASS"})
	series = mustSeries(t, set, ProductReview)
	if series.Completed() != 2 || series.Effective.Status != "FAIL" || len(series.Effective.BlockingFindingIDs) != 1 {
		t.Fatalf("the confirmed blocker must survive the later PASS round: %#v", series.Effective)
	}
	set = StaleSeries(set, ProductReview, "requirement-change:req-product", 9)
	set, _ = mustRecord(t, set, runID, ProductReview, Dispatch{ID: "dispatch-changed", RequirementRevision: "rev-2"}, Result{Status: "PASS"})
	series = mustSeries(t, set, ProductReview)
	if series.Effective.RequirementRevision != "rev-2" || series.Completed() != 3 {
		t.Fatalf("changed revision did not become the bound revision: %#v", series)
	}
	if err := Validate(runID, set); err != nil {
		t.Fatal(err)
	}
}

func TestCorrectionRequiresUserAuthorizationAndSource(t *testing.T) {
	runID := "run-auth"
	set := NewSet()
	set, candidate := mustRecord(t, set, runID, ProductReview, Dispatch{ID: "dispatch-auth", RequirementRevision: "rev-1"}, Result{Status: "FAIL", Findings: []Finding{{Severity: "P1", Message: "auth finding"}}})
	binding := CorrectionInput{
		Action: ProductReview, DispatchID: candidate.DispatchID, ResultDigest: candidate.ResultDigest, RequirementRevision: candidate.RequirementRevision,
		FindingID: candidate.Findings[0].ID, Decision: "DISMISS", Reason: "reason", Source: "source", UserAuthorized: true, ExpectedEffectiveRevision: 1,
	}
	if _, err := ApplyCorrection(set, runID, "rev-1", func() CorrectionInput { c := binding; c.UserAuthorized = false; return c }()); err == nil || !strings.Contains(err.Error(), "user authorization") {
		t.Fatalf("unauthorized correction was accepted: %v", err)
	}
	// A finding decision stands without a note; voiding a whole result says why.
	unexplained, err := ApplyCorrection(set, runID, "rev-1", func() CorrectionInput { c := binding; c.Reason = ""; return c }())
	if err != nil || Validate(runID, unexplained) != nil || unexplained.ProductReview.Adjudications[0].Reason != "" {
		t.Fatal("a decision without a note was refused or given one", err, unexplained.ProductReview.Adjudications)
	}
	if _, err := ApplyCorrection(set, runID, "rev-1", func() CorrectionInput {
		c := binding
		c.Decision, c.FindingID, c.Invalidity, c.Reason = "INVALIDATE_RESULT", "", "INVALID", ""
		return c
	}()); err == nil || !strings.Contains(err.Error(), "non-empty reason") {
		t.Fatalf("unexplained whole-result invalidation was accepted: %v", err)
	}
	if _, err := ApplyCorrection(set, runID, "rev-1", func() CorrectionInput { c := binding; c.Source = ""; return c }()); err == nil || !strings.Contains(err.Error(), "non-empty source") {
		t.Fatalf("sourceless correction was accepted: %v", err)
	}
	if _, err := ApplyCorrection(set, runID, "rev-1", func() CorrectionInput { c := binding; c.Action = Action("qa-review"); return c }()); err == nil || !strings.Contains(err.Error(), "unknown pre-development review action") {
		t.Fatalf("unknown action was accepted: %v", err)
	}
	if _, err := ApplyCorrection(set, runID, "rev-1", func() CorrectionInput { c := binding; c.FindingID = "finding-doesnotexist"; return c }()); err == nil || !strings.Contains(err.Error(), "not part of the bound result") {
		t.Fatalf("unknown finding was accepted: %v", err)
	}
	if _, err := ApplyCorrection(set, runID, "rev-1", func() CorrectionInput { c := binding; c.Decision = "ACCEPT"; return c }()); err == nil || !strings.Contains(err.Error(), "CONFIRM, DISMISS") {
		t.Fatalf("unknown decision was accepted: %v", err)
	}
}

// TestCorrectionsLeaveTheRedoObligationUntouched：FreshOwed/FreshFloor 是
// 重走义务事实，只由 StaleSeries 置位、DischargeFreshOwed 清偿——纠正路
// 径（finding 纠正与整轮失效）对旧轮记账后义务原样保留。
func TestCorrectionsLeaveTheRedoObligationUntouched(t *testing.T) {
	runID := "run-redo-owed"
	set, candidate := mustRecord(t, NewSet(), runID, ProductReview,
		Dispatch{ID: "dispatch-owed-1", RequirementRevision: "rev-1"},
		Result{Status: "PASS", Findings: []Finding{{Severity: "P2", Message: "advisory noise"}}})
	set = StaleSeries(set, ProductReview, "requirement-change:req-owed", 7)
	series, _ := set.Series(ProductReview)
	if !series.FreshOwed || series.FreshFloor != 7 {
		t.Fatalf("StaleSeries must set the obligation beside the floor: owed=%v floor=%d", series.FreshOwed, series.FreshFloor)
	}

	set = mustApply(t, set, runID, "rev-1", CorrectionInput{
		Action: ProductReview, DispatchID: "dispatch-owed-1", RequirementRevision: "rev-1",
		ResultDigest: candidate.ResultDigest, FindingID: candidate.Findings[0].ID,
		Decision: "DISMISS", Reason: "the advisory noise is accepted", Source: "kernel-test", UserAuthorized: true,
	})
	series, _ = set.Series(ProductReview)
	if !series.FreshOwed || series.FreshFloor != 7 {
		t.Fatalf("a finding correction must not touch the redo obligation: owed=%v floor=%d", series.FreshOwed, series.FreshFloor)
	}
	if series.Effective.Status != "PASS" {
		t.Fatalf("the correction still refreshes the projection: %+v", series.Effective)
	}

	set = mustApply(t, set, runID, "rev-1", CorrectionInput{
		Action: ProductReview, DispatchID: "dispatch-owed-1", RequirementRevision: "rev-1",
		ResultDigest: candidate.ResultDigest,
		Decision:     "INVALIDATE_RESULT", Invalidity: "INVALID", Reason: "the old round is void", Source: "kernel-test", UserAuthorized: true,
	})
	series, _ = set.Series(ProductReview)
	if !series.FreshOwed || series.FreshFloor != 7 {
		t.Fatalf("whole-result invalidation must not touch the redo obligation: owed=%v floor=%d", series.FreshOwed, series.FreshFloor)
	}
}

func TestDeferredFindingRetainsOriginalSeverityAndReasonAcrossReopen(t *testing.T) {
	set := NewSet()
	set, _, err := RecordCandidate(set, "run-user", ProductReview, Dispatch{ID: "dispatch-user", RequirementRevision: "rev-user"}, Result{Status: "FAIL", Message: "Original conclusion", Findings: []Finding{{Severity: "P1", Message: "Original concern"}}}, OperatorVerification{Checks: RequiredVerificationChecks(), Evidence: "Original exact binding verified"})
	if err != nil {
		t.Fatal(err)
	}
	candidate := set.ProductReview.RawCandidates[0]
	deferred, err := ApplyCorrection(set, "run-user", "rev-user", CorrectionInput{Action: ProductReview, DispatchID: candidate.DispatchID, ResultDigest: candidate.ResultDigest, RequirementRevision: candidate.RequirementRevision, FindingID: candidate.Findings[0].ID, Decision: "DEFER", Reason: "User accepts the recorded consequence and postpones this concern", Source: "direct-user", UserAuthorized: true, ExpectedEffectiveRevision: set.ProductReview.Effective.Revision})
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(deferred)
	if err != nil {
		t.Fatal(err)
	}
	var reopened Set
	if err := json.Unmarshal(data, &reopened); err != nil {
		t.Fatal(err)
	}
	if err := Validate("run-user", reopened); err != nil {
		t.Fatal(err)
	}
	facts := SettledFindings(reopened)
	if reopened.ProductReview.Effective.Status != "PASS" || len(facts) != 1 || facts[0].Decision != "DEFER" || facts[0].EffectiveSeverity != "P1" || facts[0].Finding.Message != candidate.Findings[0].Message || reopened.ProductReview.Adjudications[0].Reason == "" || !reflect.DeepEqual(reopened.ProductReview.RawCandidates[0], candidate) {
		t.Fatal("deferral concealed the original concern, lost its consequence, or claimed a correction", facts)
	}
}
