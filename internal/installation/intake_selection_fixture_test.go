package installation

import (
	"context"
	"formal-gates/internal/settings"
	"path/filepath"

	"formal-gates/internal/app"
)

func chooseValidationIntake(root string, receipt *app.IntakeConfirmationReceipt, configuration, home string) error {
	if err := app.CompleteIntakeClarification(receipt); err != nil {
		return err
	}
	if err := app.IdentifyIntake(receipt); err != nil {
		return err
	}
	directory := filepath.Join(root, ".gates", "tmp", "intake")
	intakePath, _, err := app.SaveOriginalCandidate(directory, *receipt)
	if err != nil {
		return err
	}
	if configuration == "" {
		effective, err := app.StartConfiguration(root, "")
		if err != nil {
			return err
		}
		configuration = effective.ConfigurationName
	}
	_, err = app.SelectIntake(context.Background(), root, intakePath, configuration, func(app.IntakeSelection, settings.Effective, app.IntakePreview) error { return nil }, nil, home)
	return err
}
