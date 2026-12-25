package workflow

import (
	"bytes"
	"encoding/json"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/plan"
)

type workerDigestFields struct {
	Execution            ExecutionRef             `json:"execution"`
	UnresolvedReferences *plan.ProposalReferences `json:"unresolvedReferences,omitempty"`
	SourceResult         string                   `json:"sourceResult,omitempty"`
	InterruptionReason   string                   `json:"interruptionReason,omitempty"`
	InvalidReason        string                   `json:"invalidReason,omitempty"`
	Validation           *ValidationResult        `json:"validation,omitempty"`
	ActionID             string                   `json:"actionId"`
	Provider             string                   `json:"provider"`
	Outcome              string                   `json:"outcome"`
	PayloadDigest        string                   `json:"payloadDigest,omitempty"`
	FailureClass         definition.FailureClass  `json:"failureClass,omitempty"`
	Review               *ReviewResultEvidence    `json:"review,omitempty"`
}

type requirementDigestFields struct {
	Intake             *IntakeConfirmationReceipt `json:"intake,omitempty"`
	Coverage           *CoverageInventory         `json:"coverage,omitempty"`
	BaseRevision       string                     `json:"baseRevision"`
	CandidateRevision  string                     `json:"candidateRevision"`
	DeltaDigest        string                     `json:"deltaDigest"`
	ImpactDigest       string                     `json:"impactDigest"`
	Source             string                     `json:"source"`
	Classification     string                     `json:"classification"`
	RedoProductReview  bool                       `json:"redoProductReview"`
	RedoStartReadiness bool                       `json:"redoStartReadiness"`
	RedoTopology       bool                       `json:"redoTopology"`
	RedoRoute          bool                       `json:"redoRoute"`
	WorkDecisions      []RequirementWorkDecision  `json:"workDecisions,omitempty"`
	Children           []ChildRequirementDecision `json:"children,omitempty"`
	Impact             *RequirementImpact         `json:"impact,omitempty"`
	ResetRequestID     string                     `json:"resetRequestId,omitempty"`
	Reason             string                     `json:"reason"`
	FindingDigests     []string                   `json:"findingDigests,omitempty"`
}

func TestPayloadDigestFieldOrder(t *testing.T) {
	worker := WorkerResultPayload{ActionID: "action<&>", Provider: "provider", Outcome: OutcomePass, SourceResult: "source", InterruptionReason: "reason", InvalidReason: "invalid", PayloadDigest: "digest", FailureClass: definition.FailureTransientEngine, Review: &ReviewResultEvidence{}, Validation: &ValidationResult{}, UnresolvedReferences: &plan.ProposalReferences{}}
	wantWorker := workerDigestFields{ActionID: worker.ActionID, Provider: worker.Provider, Outcome: worker.Outcome, SourceResult: worker.SourceResult, InterruptionReason: worker.InterruptionReason, InvalidReason: worker.InvalidReason, PayloadDigest: worker.PayloadDigest, FailureClass: worker.FailureClass, Review: worker.Review, Validation: worker.Validation, UnresolvedReferences: worker.UnresolvedReferences}
	got, err := canonicalJSON(worker)
	if err != nil {
		t.Fatal(err)
	}
	want, err := canonicalJSON(wantWorker)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("worker canonical mismatch\ngot %s\nwant %s", got, want)
	}
	var stored WorkerResult
	persisted := bytes.TrimSpace(want)
	persisted = append(persisted[:len(persisted)-1], []byte(`,"digest":"stored"}`)...)
	if err := json.Unmarshal(persisted, &stored); err != nil {
		t.Fatal(err)
	}
	if stored.ActionID != worker.ActionID || stored.Digest != "stored" {
		t.Fatalf("stored payload lost: %#v", stored)
	}
	requirement := RequirementDecisionPackage{Intake: &IntakeConfirmationReceipt{}, Coverage: &CoverageInventory{}, CandidateRevision: "candidate", DeltaDigest: "delta", ImpactDigest: "impact", Source: "source", Classification: "classification", RedoProductReview: true, RedoStartReadiness: true, RedoTopology: true, RedoRoute: true, WorkDecisions: []RequirementWorkDecision{{}}, Children: []ChildRequirementDecision{{}}, Impact: &RequirementImpact{}, ResetRequestID: "reset", FindingDigests: []string{"finding"}}.Decision("base<&>", "reason<&>")
	expected := requirementDigestFields{Intake: requirement.Intake, Coverage: requirement.Coverage, BaseRevision: requirement.BaseRevision, CandidateRevision: requirement.CandidateRevision, DeltaDigest: requirement.DeltaDigest, ImpactDigest: requirement.ImpactDigest, Source: requirement.Source, Classification: requirement.Classification, RedoProductReview: requirement.RedoProductReview, RedoStartReadiness: requirement.RedoStartReadiness, RedoTopology: requirement.RedoTopology, RedoRoute: requirement.RedoRoute, WorkDecisions: requirement.WorkDecisions, Children: requirement.Children, Impact: requirement.Impact, ResetRequestID: requirement.ResetRequestID, Reason: requirement.Reason, FindingDigests: requirement.FindingDigests}
	got, err = canonicalJSON(requirement)
	if err != nil {
		t.Fatal(err)
	}
	want, err = canonicalJSON(expected)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("requirement canonical mismatch\ngot %s\nwant %s", got, want)
	}
	var decoded RequirementDecisionPayload
	if err := json.Unmarshal(want, &decoded); err != nil {
		t.Fatal(err)
	}
	if !sameRequirementPackage(decoded.RequirementDecisionPackage, requirement.RequirementDecisionPackage) || decoded.BaseRevision != requirement.BaseRevision || decoded.Reason != requirement.Reason {
		t.Fatal("stored requirement payload lost")
	}
}
