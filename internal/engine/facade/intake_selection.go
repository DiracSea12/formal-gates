package facade

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"formal-gates/internal/coordination"
	"formal-gates/internal/engine/encoder"
	"formal-gates/internal/settings"
)

const IntakeSelectionRequired = "INTAKE_SELECTION_REQUIRED"

// IntakeSelection is evidence of a separate choice for one published intake.
type IntakeSelection struct {
	IntakeID      string `json:"intakeID"`
	Candidate     string `json:"candidate"`
	Digest        string `json:"digest"`
	Configuration string `json:"configuration"`
}

// IdentifyIntake assigns identity only when publishing a new intake.
func IdentifyIntake(receipt *IntakeConfirmationReceipt) error {
	var identity [16]byte
	if _, err := rand.Read(identity[:]); err != nil {
		return err
	}
	receipt.IntakeID = hex.EncodeToString(identity[:])
	return nil
}

func intakeSelectionPath(root, identity string) (string, error) {
	decoded, err := hex.DecodeString(identity)
	if err != nil || len(decoded) != 16 {
		return "", fmt.Errorf("%s: precheck a new intake and explicitly select its configuration", IntakeSelectionRequired)
	}
	return filepath.Join(root, ".gates", "tmp", "intake-selection", identity), nil
}

// lockIntakeSelection locks the user's recorded choice for an intake.
func lockIntakeSelection(root, identity string) (func(), error) {
	path, err := intakeSelectionPath(root, identity)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("%s: explicitly select this intake before startup", IntakeSelectionRequired)
	}
	return coordination.AcquireExistingPathWaiting(path+".lock", "intake configuration choice")
}

// checkIntakeSelection validates the user's recorded choice for an intake
// against the named saved configuration.
func checkIntakeSelection(root string, receipt IntakeConfirmationReceipt, configuration string) error {
	unlock, err := lockIntakeSelection(root, receipt.IntakeID)
	if err != nil {
		return err
	}
	defer unlock()
	current, err := StartConfiguration(root, configuration)
	if err != nil {
		return fmt.Errorf("%s: %w", IntakeSelectionRequired, err)
	}
	return validateIntakeSelection(root, receipt, current, &IntakeSelection{})
}

// SelectIntake records a current interactive choice after rechecking its original
// candidate, saved configuration and prior selection under their write locks.
// commit may order the original write with the interaction owner's lifecycle;
// it runs after validation while configuration and selection locks are held.
func SelectIntake(ctx context.Context, root, candidate, configuration string, confirm func(IntakeSelection, settings.Configuration) error, commit func(func() error) error, home string) (IntakeSelection, error) {
	var selection IntakeSelection
	if err := ctx.Err(); err != nil {
		return selection, err
	}
	if confirm == nil {
		return selection, fmt.Errorf("%s: a current user selection interaction is required", IntakeSelectionRequired)
	}
	if configuration == "" {
		return selection, fmt.Errorf("select an explicit saved configuration")
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return selection, err
	}
	if !filepath.IsAbs(candidate) {
		candidate = filepath.Join(root, candidate)
	}
	candidate, err = filepath.Abs(candidate)
	if err != nil {
		return selection, err
	}
	if home == "" {
		var err error
		if home, err = os.UserHomeDir(); err != nil {
			return selection, err
		}
	}
	prepare := func() (IntakeSelection, settings.Configuration, error) {
		body, err := os.ReadFile(candidate)
		if err != nil {
			return IntakeSelection{}, settings.Configuration{}, err
		}
		var receipt IntakeConfirmationReceipt
		if err := json.Unmarshal(body, &receipt); err != nil {
			return IntakeSelection{}, settings.Configuration{}, err
		}
		if _, err := CheckIntakeCandidate(root, receipt, true); err != nil {
			return IntakeSelection{}, settings.Configuration{}, err
		}
		_, options, err := settings.LoadConfigurations(root, home)
		if err != nil {
			return IntakeSelection{}, settings.Configuration{}, err
		}
		selected, err := settings.SelectConfiguration(options, configuration)
		if err != nil {
			return IntakeSelection{}, settings.Configuration{}, err
		}
		if err := ValidateStartConfiguration(selected.Configuration); err != nil {
			return IntakeSelection{}, settings.Configuration{}, err
		}
		digest, err := intakeSelectionDigest(receipt, selected.Name, selected.Configuration)
		return IntakeSelection{IntakeID: receipt.IntakeID, Candidate: candidate, Digest: digest, Configuration: selected.Name}, selected.Configuration, err
	}
	selection, selected, err := prepare()
	if err != nil {
		return selection, err
	}
	path, err := intakeSelectionPath(root, selection.IntakeID)
	if err != nil {
		return selection, err
	}
	prior, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return selection, err
	}
	if err := confirm(selection, selected); err != nil {
		return selection, err
	}
	releaseConfigurations, err := settings.LockConfigurations(root, home)
	if err != nil {
		return selection, err
	}
	defer releaseConfigurations()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return selection, err
	}
	unlock, err := coordination.AcquirePathWaiting(path+".lock", "intake configuration choice")
	if err != nil {
		return selection, err
	}
	defer unlock()
	if err := ctx.Err(); err != nil {
		return selection, err
	}
	current, _, err := prepare()
	if err != nil {
		return selection, err
	}
	recorded, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return selection, err
	}
	if current != selection || !bytes.Equal(prior, recorded) {
		return selection, fmt.Errorf("%s: intake, saved configuration or selection changed during user interaction; review the current choice", IntakeSelectionRequired)
	}
	body, err := json.MarshalIndent(selection, "", "  ")
	if err != nil {
		return selection, err
	}
	write := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return WriteOriginalPayload(path, append(body, '\n'), false)
	}
	if commit != nil {
		return selection, commit(write)
	}
	return selection, write()
}

func intakeSelectionDigest(receipt IntakeConfirmationReceipt, name string, configuration settings.Configuration) (string, error) {
	material, err := IntakeDigest(receipt)
	if err != nil {
		return "", err
	}
	canonical, err := settings.CanonicalConfiguration(configuration)
	if err != nil {
		return "", err
	}
	body, err := json.Marshal(struct {
		IntakeID      string                 `json:"intakeID"`
		Material      string                 `json:"material"`
		Name          string                 `json:"name"`
		Configuration settings.Configuration `json:"configuration"`
	}{receipt.IntakeID, material, name, canonical})
	if err != nil {
		return "", err
	}
	return encoder.Digest(body), nil
}

func validateIntakeSelection(root string, receipt IntakeConfirmationReceipt, effective settings.Effective, selected *IntakeSelection) error {
	path, err := intakeSelectionPath(root, receipt.IntakeID)
	if err != nil {
		return err
	}
	body, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("%s: explicitly select this intake's configuration before startup: %w", IntakeSelectionRequired, err)
	}
	var selection IntakeSelection
	if err := json.Unmarshal(body, &selection); err != nil {
		return err
	}
	digest, err := intakeSelectionDigest(receipt, effective.ConfigurationName, effective.Configuration)
	if err != nil {
		return err
	}
	if selection.IntakeID != receipt.IntakeID || selection.Digest != digest || selection.Configuration != effective.ConfigurationName {
		return fmt.Errorf("%s: intake or configuration changed; explicitly select the current candidate", IntakeSelectionRequired)
	}
	body, err = os.ReadFile(selection.Candidate)
	if err != nil {
		return err
	}
	var original IntakeConfirmationReceipt
	if err := json.Unmarshal(body, &original); err != nil {
		return err
	}
	originalDigest, err := IntakeDigest(original)
	if err != nil {
		return err
	}
	materialDigest, err := IntakeDigest(receipt)
	if err != nil {
		return err
	}
	if original.IntakeID != receipt.IntakeID || originalDigest != materialDigest {
		return fmt.Errorf("%s: original intake candidate changed", IntakeSelectionRequired)
	}
	if _, err := CheckIntakeCandidate(root, original, true); err != nil {
		return err
	}
	*selected = selection
	return nil
}

// CheckIntakeSelection reads the recorded choice without making a selection.
func CheckIntakeSelection(root, candidate, configuration string) (IntakeSelection, error) {
	var selection IntakeSelection
	body, err := os.ReadFile(candidate)
	if err != nil {
		return selection, err
	}
	var receipt IntakeConfirmationReceipt
	if err := json.Unmarshal(body, &receipt); err != nil {
		return selection, err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return selection, err
	}
	release, err := settings.LockConfigurations(root, home)
	if err != nil {
		return selection, err
	}
	defer release()
	effective, err := StartConfiguration(root, configuration)
	if err != nil {
		return selection, err
	}
	path, err := intakeSelectionPath(root, receipt.IntakeID)
	if err != nil {
		return selection, err
	}
	if _, err := os.Stat(path); err != nil {
		return selection, fmt.Errorf("%s: explicitly select this intake before startup", IntakeSelectionRequired)
	}
	unlock, err := coordination.AcquireExistingPathWaiting(path+".lock", "intake configuration choice")
	if err != nil {
		return selection, err
	}
	defer unlock()
	err = validateIntakeSelection(root, receipt, effective, &selection)
	return selection, err
}
