package protocol

import (
	"bytes"
	"reflect"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/settings"
)

func TestResetPreviewBindsRequestCommitAndRejectsLaterScopeChange(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		child, observed, stale bool
	}{
		{"master/state-materials/unchanged-scope", false, false, false},
		{"master/state-materials/later-scope-change", false, false, true},
		{"master/observed-materials/unchanged-scope", false, true, false},
		{"master/observed-materials/later-scope-change", false, true, true},
		{"child/state-materials/unchanged-scope", true, false, false},
		{"child/state-materials/later-scope-change", true, false, true},
		{"child/observed-materials/unchanged-scope", true, true, false},
		{"child/observed-materials/later-scope-change", true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var e *Engine
			var dir string
			if tc.child {
				e, dir = sliceChildEngine(t)
			} else {
				e, dir = readyReviewEngine(t)
			}
			catalogue := []string{"quality", "security"}
			e.cfg.RouteGates = func() ([]string, error) { return slices.Clone(catalogue), nil }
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
			request, err := NewRequestEvent("reset-preview", ControlReset, AskOption{ID: "proceed", Label: "Reset run"})
			if err != nil {
				t.Fatal(err)
			}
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
			reopened, err := New(mustStore(t, dir), e.cfg)
			if err != nil {
				t.Fatal(err)
			}
			e = reopened
			if replay, err := e.Submit(request, userConfirmation()); err != nil || !reflect.DeepEqual(replay, accepted) || !bytes.Equal(persisted, stateBytesOf(t, dir)) {
				t.Fatal("request replay changed its acceptance or persisted preview", replay, err)
			}
			if tc.stale {
				replacement := []string{"security"}
				library.value.Gates = &replacement
				reconcile(t, e)
				state := e.LoadMustSucceed(t).State
				if !slices.Equal(state.SelectedGates, replacement) || !reflect.DeepEqual(state.PendingAsks[string(request.ID)].Reset, preview) {
					t.Fatal("later configuration changed the published preview or failed to change scope")
				}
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
			persisted = stateBytesOf(t, dir)
			_, err = e.Submit(decision, userConfirmation())
			if tc.stale {
				if err == nil || !strings.Contains(err.Error(), "reset preview is superseded") || !bytes.Equal(persisted, stateBytesOf(t, dir)) {
					t.Fatal("superseded preview was not rejected without state effects", err)
				}
				fresh, err := NewRequestEvent("fresh-reset-preview", ControlReset, AskOption{ID: "proceed", Label: "Reset run"})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := e.Submit(fresh, userConfirmation()); err != nil {
					t.Fatal(err)
				}
				state := e.LoadMustSucceed(t).State
				if !reflect.DeepEqual(state.PendingAsks[string(request.ID)].Reset, preview) || !slices.Equal(state.PendingAsks[string(fresh.ID)].Reset.Gates, []string{"security"}) {
					t.Fatal("a fresh request rebound an older reset Ask")
				}
				return
			}
			if err != nil || e.LoadMustSucceed(t).State.Decisions[string(request.ID)].Reset == nil {
				t.Fatal("unchanged committed preview could not be confirmed after reopening", err)
			}
		})
	}
}
