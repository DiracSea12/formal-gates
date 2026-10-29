package validate

import (
	"context"
	"formal-gates/internal/settings"
	"path/filepath"

	"formal-gates/internal/engine/facade"
)

func chooseValidationIntake(root string, receipt *facade.IntakeConfirmationReceipt, configuration string, home ...string) error {
	if err := facade.CompleteIntakeClarification(receipt); err != nil {
		return err
	}
	if err := facade.IdentifyIntake(receipt); err != nil {
		return err
	}
	directory := filepath.Join(root, ".gates", "tmp", "intake")
	position, err := facade.SaveOriginalCandidate(directory, *receipt)
	if err != nil {
		return err
	}
	paths, err := facade.OriginalPayloadPaths(directory)
	if err != nil {
		return err
	}
	if configuration == "" {
		effective, err := facade.StartConfiguration(root, "")
		if err != nil {
			return err
		}
		configuration = effective.ConfigurationName
	}
	_, err = facade.SelectIntake(context.Background(), root, paths[position-1], configuration, func(facade.IntakeSelection, settings.Configuration) error { return nil }, nil, home...)
	return err
}
