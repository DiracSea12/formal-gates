package workflow

import (
	"bytes"
	"reflect"
	"slices"
	"testing"

	"formal-gates/internal/settings"
)

func TestResetPreviewDescribesItsRequestCommitAndSurvivesReopening(t *testing.T) {
	for _, tc := range []struct {
		name            string
		child, observed bool
	}{
		{"master/state-materials", false, false},
		{"master/observed-materials", false, true},
		{"child/state-materials", true, false},
		{"child/observed-materials", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var e *fixtureEngine
			var dir string
			if tc.child {
				e, dir = sliceChildEngine(t)
			} else {
				e, dir = readyReviewEngine(t)
			}
			catalogue := []string{"quality", "security"}
			e.gateReader = func() ([]string, error) { return slices.Clone(catalogue), nil }
			configuration := settings.DefaultConfiguration()
			configuration.QAModes = []string{}
			configuration.Gates = &catalogue
			library := bindLibrary(t, e, configuration)
			before := e.LoadMustSucceed(t).State
			if !slices.Equal(before.SelectedGates, catalogue) {
				t.Fatal("fixture did not apply the original gate scope", before.SelectedGates)
			}
			selected := []string{"quality"}
			library.value.Gates = &selected
			request := requestEvent("reset-preview", ControlReset, AskOption{ID: "proceed", Label: "Reset run"})
			materials := before.ResetPreview()
			if tc.observed {
				materials.Intake = reviewConfirmation()
				materials.Intake.SolutionDigest = "sha256:complete-reset-solution"
				materials.RequirementRevision = "complete-reset-requirement"
				request = request.WithResetPreview(materials)
			}
			accepted, err := e.Submit(request, userConfirmation())
			if err != nil {
				t.Fatal(err)
			}
			snapshot := e.LoadMustSucceed(t)
			preview := snapshot.State.PendingAsks[string(request.ID)].Reset
			applied := snapshot.State.AppliedConfigurations[len(snapshot.State.AppliedConfigurations)-1]
			if !slices.Equal(snapshot.State.SelectedGates, selected) || applied.Revision != accepted.Revision {
				t.Fatal("request did not apply the saved configuration in its own transaction", applied)
			}
			if preview == nil || !slices.Equal(preview.Gates, selected) || !reflect.DeepEqual(preview.Work, snapshot.State.RequirementWork(e.cfg.Definition)) || preview.Digest != preview.CanonicalDigest() {
				t.Fatal("published reset preview differs from its committed scope", preview)
			}
			if preview.RequirementRevision != materials.RequirementRevision || !reflect.DeepEqual(preview.Intake, materials.Intake) {
				t.Fatal("reset lost the exact source materials", preview)
			}
			persisted := stateBytesOf(t, dir)
			reopened, err := e.reopen(mustStore(t, dir))
			if err != nil {
				t.Fatal(err)
			}
			e = reopened
			if replay, err := e.Submit(request, userConfirmation()); err != nil || !reflect.DeepEqual(replay, accepted) || !bytes.Equal(persisted, stateBytesOf(t, dir)) {
				t.Fatal("request replay changed its acceptance or persisted preview", replay, err)
			}
			token, err := e.Freshness(RequestID(request.ID))
			if err != nil {
				t.Fatal(err)
			}
			decision, err := NewDecideEvent("confirm-reset-preview", RequestID(request.ID), token, "proceed")
			if err != nil {
				t.Fatal(err)
			}
			decision.Decide.Reset = &ResetDecision{PreviewDigest: preview.Digest, Reason: "Reset the displayed scope"}
			_, err = e.Submit(decision.WithResetPreview(*preview), userConfirmation())
			if err != nil || e.LoadMustSucceed(t).State.Decisions[string(request.ID)].Reset == nil {
				t.Fatal("unchanged committed preview could not be confirmed after reopening", err)
			}
		})
	}
}
