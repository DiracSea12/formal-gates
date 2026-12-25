package workflow

import (
	"encoding/json"
	"testing"

	"formal-gates/internal/engine/qa"
)

// A whitebox approval lasts while the tests change around the same developed
// code. Other developed code or a changed case ends it.
func TestWhiteboxApprovalFollowsDevelopedCode(t *testing.T) {
	for name, test := range map[string]struct {
		base, digest, reference string
		want                    CaseStanding
	}{
		"another test changed":        {"developed", "digest-after", "test.js#reject", CaseCarried},
		"code developed again":        {"developed-again", "digest-after", "test.js#reject", CasePending},
		"same content under new code": {"developed-again", "digest-before", "test.js#reject", CaseCarried},
		"another test referenced":     {"developed", "digest-after", "test.js#other", CasePending},
	} {
		t.Run(name, func(t *testing.T) {
			s := &State{HostActionReceipts: map[string]HostActionReceipt{}, PendingHostActions: map[string]HostActionIntent{}}
			fields := func(value any) map[string]any {
				t.Helper()
				raw, err := json.Marshal(value)
				if err != nil {
					t.Fatal(err)
				}
				var result map[string]any
				if err := json.Unmarshal(raw, &result); err != nil {
					t.Fatal(err)
				}
				return result
			}
			add := func(action, base, identity, digest string) {
				t.Helper()
				adapter := &AdapterHostAction{Operation: "op.candidate", Params: fields(CandidateParameters{Stage: candidateStageQAArtifact, Base: base})}
				intent := HostActionIntent{ActionID: action, PayloadDigest: digestOfCanonical(adapter), Adapter: adapter}
				evidence := CandidateEvidence{ParametersDigest: intent.PayloadDigest, Identity: identity, Digest: digest}
				receipt := HostActionReceipt{ActionID: action, AdapterOperation: "op.candidate", Status: HostActionStatusExecuted, AdapterEvidence: &AdapterEvidence{Values: fields(evidence)}}
				if _, _, err := validateCandidateReceipt("git", intent, receipt); err != nil {
					t.Fatal(err)
				}
				s.PendingHostActions[action], s.HostActionReceipts[action] = intent, receipt
			}
			add("original-review", "developed", "before", "digest-before")
			add("current-review", test.base, "after", test.digest)
			manifest := func(reference string) qa.AcceptanceManifest {
				return qa.AcceptanceManifest{
					Binding: qa.ManifestBinding{ReviewKind: qa.ReviewWhitebox},
					Cases:   []qa.AcceptanceCase{{CaseID: "case", TestRef: reference}},
				}
			}
			original := qa.ReviewDecision{ID: "case", Status: qa.StatusPass, Reason: "The exact test covers the accepted input"}
			set := &CaseSet{Manifest: manifest(test.reference), Candidate: "after", ReviewHistory: []qa.CaseReviewEvidence{{
				Candidate: "before", Manifest: manifest("test.js#reject"),
				Review: qa.ReviewResult{Scope: qa.ScopeFull, CaseDecisions: []qa.ReviewDecision{original}},
			}}}
			s.Validation = &Validation{Sets: map[qa.ReviewKind]*CaseSet{qa.ReviewWhitebox: set}}
			if got := s.casePositions(qa.ReviewWhitebox); len(got) != 1 || got[0].Standing != test.want {
				t.Fatalf("the original approval holds as %+v, want %s", got, test.want)
			}
		})
	}
}
