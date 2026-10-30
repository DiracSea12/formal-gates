package facade

import (
	"context"
	"formal-gates/internal/settings"
	"path/filepath"
	"testing"
)

func prepareIdentifiedIntake(t *testing.T, root, requirement, solution string, artifacts []string, structured bool) (IntakePreview, error) {
	t.Helper()
	preview, err := PrepareIntake(root, requirement, solution, artifacts, structured)
	if err == nil {
		err = CompleteIntakeClarification(&preview.IntakeCandidate)
	}
	if err == nil {
		err = IdentifyIntake(&preview.IntakeCandidate)
	}
	return preview, err
}

func selectOriginalIntake(t *testing.T, options StartOptions) {
	t.Helper()
	configuration := options.Configuration
	if options.Settings != nil {
		configuration = options.Settings.ConfigurationName
	}
	if configuration == "" {
		effective, err := StartConfiguration(options.Root, "")
		if err != nil {
			t.Fatal(err)
		}
		configuration = effective.ConfigurationName
	}
	directory := filepath.Join(options.Root, ".gates", "tmp", "intake")
	position, err := SaveOriginalCandidate(directory, options.Request.IntakeConfirmationReceipt)
	if err != nil {
		t.Fatal(err)
	}
	paths, err := OriginalPayloadPaths(directory)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := SelectIntake(context.Background(), options.Root, paths[position-1], configuration, func(IntakeSelection, settings.Configuration) error { return nil }, nil, ""); err != nil {
		t.Fatalf("fixture intake choice: %v", err)
	}
}

func startWithSelectedIntake(t *testing.T, options StartOptions) (*Facade, Run, error) {
	t.Helper()
	selectOriginalIntake(t, options)
	return Start(options)
}
