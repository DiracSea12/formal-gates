package contracttests

import (
	"bytes"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/app/runstate"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/persistence"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
)

// TestProtocolRejectsFirstIntakeReceiptBindingMismatchBeforeWrite
// covers the protocol-side boundary that is distinct from façade start
// validation: a first-drive receipt must reproduce the selected confirmation
// bindings captured during InitWithMetadata. Each mismatch is made internally
// self-consistent by recomputing its digest, so the rejection is specifically
// attributable to the start-confirmation comparison rather than digest
// parsing.  The revision, bytes, and receipt pointer must remain unchanged.
func TestProtocolRejectsFirstIntakeReceiptBindingMismatchBeforeWrite(t *testing.T) {
	baseConfirmation := app.IntakeConfirmationReceipt{
		Source:              app.DefaultIntakeSource,
		Authority:           app.DefaultIntakeAuthority,
		Transport:           app.DefaultIntakeTransport,
		RequirementSource:   "requirements.md",
		RequirementRevision: "req-r1",
		Artifacts: []app.IntakeArtifact{
			{Path: "requirements.md", Revision: "req-r1"},
			{Path: "design.md", Revision: "sol-r1"},
		},
		SolutionRevision: "sol-r1",
		SolutionDigest:   "sha256:solution-r1",
	}

	mismatches := []struct {
		name   string
		mutate func(*app.IntakeConfirmationReceipt)
	}{
		{name: "source", mutate: func(receipt *app.IntakeConfirmationReceipt) {
			receipt.Source = "other-source"
		}},
		{name: "authority", mutate: func(receipt *app.IntakeConfirmationReceipt) {
			receipt.Authority = "other-authority"
		}},
		{name: "transport", mutate: func(receipt *app.IntakeConfirmationReceipt) {
			receipt.Transport = "other-transport"
		}},
		{name: "requirement-source", mutate: func(receipt *app.IntakeConfirmationReceipt) {
			receipt.RequirementSource = "other-requirements.md"
		}},
		{name: "requirement-revision", mutate: func(receipt *app.IntakeConfirmationReceipt) {
			receipt.RequirementRevision = "req-r2"
		}},
		{name: "artifact-set", mutate: func(receipt *app.IntakeConfirmationReceipt) {
			receipt.Artifacts = append(receipt.Artifacts, app.IntakeArtifact{Path: "notes.md", Revision: "notes-r1"})
		}},
		{name: "solution-revision", mutate: func(receipt *app.IntakeConfirmationReceipt) {
			receipt.SolutionRevision = "sol-r2"
		}},
		{name: "solution-digest", mutate: func(receipt *app.IntakeConfirmationReceipt) {
			receipt.SolutionDigest = "sha256:other-solution"
		}},
	}

	for _, mismatch := range mismatches {
		t.Run(mismatch.name, func(t *testing.T) {
			root := t.TempDir()
			store, err := persistence.NewStore(root, persistence.Config{PackageDigest: "sha256:intake-receipt-package"})
			if err != nil {
				t.Fatalf("new store: %v", err)
			}
			compiled, err := definition.Compile(definition.Workflow(), definition.WorkflowRegistry())
			if err != nil {
				t.Fatalf("compile definition: %v", err)
			}
			fingerprint := runstate.Observation{}
			engine, err := runstate.New(store, workflow.Config{
				Definition: compiled,
				Registry:   definition.WorkflowRegistry(),
				Settings:   testkit.RunSettings(0),
			}, runstate.Sources{})
			if err != nil {
				t.Fatalf("new protocol engine: %v", err)
			}
			view, err := workflow.NewPlanningState(definition.Version, workflow.PhaseIntakeRegistered)
			if err != nil {
				t.Fatalf("new state: %v", err)
			}
			confirmation := baseConfirmation
			confirmation.Artifacts = append([]app.IntakeArtifact(nil), baseConfirmation.Artifacts...)
			if err := engine.InitWithMetadata(view, "engine", fingerprint, "receipt-binding", &confirmation, "", "", nil); err != nil {
				t.Fatalf("init with confirmation: %v", err)
			}
			baseline, err := store.Load()
			if err != nil {
				t.Fatalf("load baseline: %v", err)
			}
			mismatchedConfirmation := confirmation
			mismatchedConfirmation.Artifacts = append([]app.IntakeArtifact(nil), confirmation.Artifacts...)
			mismatch.mutate(&mismatchedConfirmation)
			digest, err := app.IntakeDigest(mismatchedConfirmation)
			if err != nil {
				t.Fatalf("digest mismatched confirmation: %v", err)
			}
			receipt := workflow.IntakeReceipt{Confirmation: mismatchedConfirmation, IntakeDigest: digest}
			_, err = engine.RecordIntakeReceipt(receipt, fingerprint)
			persistenceFixtureRejectCode(t, err, workflow.CodeEventSchemaInvalid)
			after, err := store.Load()
			if err != nil {
				t.Fatalf("load after rejection: %v", err)
			}
			if after.Revision != baseline.Revision || !bytes.Equal(after.Content, baseline.Content) {
				t.Fatal("mismatched first receipt changed revision or state bytes")
			}
			loaded, err := engine.Load()
			if err != nil {
				t.Fatalf("load protocol state after rejection: %v", err)
			}
			if loaded.State.IntakeReceipt != nil {
				t.Fatalf("rejected first receipt was persisted: %+v", loaded.State.IntakeReceipt)
			}
		})
	}
}
