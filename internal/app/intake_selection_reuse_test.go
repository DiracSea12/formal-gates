package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"formal-gates/internal/settings"
)

// The fixture represents two legitimate selection surfaces answering the same
// original intake without changing its materials or saved configuration.
func TestConcurrentSameIntakeChoiceReusesCompletedSelection(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	verifiedStartFixture(t, root)
	_, candidate := publishSelectionIntake(t, root)
	configured, err := StartConfiguration(root, "")
	if err != nil {
		t.Fatal(err)
	}
	original, err := os.ReadFile(candidate)
	if err != nil {
		t.Fatal(err)
	}
	var first IntakeSelection
	var recorded os.FileInfo
	late, lateErr := SelectIntake(context.Background(), root, candidate, configured.ConfigurationName, func(shown IntakeSelection, configuration settings.Effective, _ IntakePreview) error {
		var err error
		first, err = SelectIntake(context.Background(), root, candidate, shown.Configuration, func(actual IntakeSelection, saved settings.Effective, _ IntakePreview) error {
			if actual != shown {
				t.Fatalf("surfaces bound different choices: %#v %#v", actual, shown)
			}
			return nil
		}, nil, home)
		if err == nil {
			recorded, err = os.Stat(filepath.Join(root, ".gates", "tmp", "intake-selection", first.IntakeID))
		}
		return err
	}, nil, home)
	current, err := CheckIntakeSelection(root, candidate, configured.ConfigurationName, home)
	if err != nil || current != first || late != first {
		t.Fatalf("original selection was not retained: first=%#v late=%#v current=%#v err=%v", first, late, current, err)
	}
	after, err := os.ReadFile(candidate)
	if err != nil || string(after) != string(original) {
		t.Fatal("candidate changed", err)
	}
	t.Logf("both surfaces used identical intake, candidate, configuration and digest; saved winner validates; late result=%v", lateErr)
	if lateErr != nil {
		t.Fatalf("the completed identical selection was reported as stale: %v", lateErr)
	}
	reused, err := os.Stat(filepath.Join(root, ".gates", "tmp", "intake-selection", first.IntakeID))
	if err != nil || !os.SameFile(recorded, reused) || !recorded.ModTime().Equal(reused.ModTime()) {
		t.Fatal("reuse rewrote the original selection", err)
	}
}

func TestRepeatedSameIntakeChoiceDoesNotReopenInteraction(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	verifiedStartFixture(t, root)
	_, candidate := publishSelectionIntake(t, root)
	configured, err := StartConfiguration(root, "")
	if err != nil {
		t.Fatal(err)
	}
	first, err := SelectIntake(context.Background(), root, candidate, configured.ConfigurationName, func(IntakeSelection, settings.Effective, IntakePreview) error { return nil }, nil, home)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, ".gates", "tmp", "intake-selection", first.IntakeID)
	recorded, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	reopened := 0
	repeated, err := SelectIntake(context.Background(), root, candidate, configured.ConfigurationName, func(IntakeSelection, settings.Effective, IntakePreview) error {
		reopened++
		return nil
	}, nil, home)
	if err != nil || repeated != first {
		t.Fatal("valid original selection changed", err)
	}
	if reopened != 0 {
		t.Fatalf("same current selection asked for %d extra interaction(s)", reopened)
	}
	reused, err := os.Stat(path)
	if err != nil || !os.SameFile(recorded, reused) || !recorded.ModTime().Equal(reused.ModTime()) {
		t.Fatal("reuse rewrote the original selection", err)
	}
}
