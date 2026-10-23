package facade

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"formal-gates/internal/coordination"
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
	return filepath.Join(root, ".gates", "payloads", "intake-selection", identity), nil
}

// SelectIntake validates and records an explicit configuration choice. Saving
// or activating a configuration and confirming startup do not call this method.
func SelectIntake(root, candidate, configuration string, homes ...string) (IntakeSelection, error) {
	var selection IntakeSelection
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
	body, err := os.ReadFile(candidate)
	if err != nil {
		return selection, err
	}
	var receipt IntakeConfirmationReceipt
	if err := json.Unmarshal(body, &receipt); err != nil {
		return selection, err
	}
	path, err := intakeSelectionPath(root, receipt.IntakeID)
	if err != nil {
		return selection, err
	}
	if _, err := CheckIntakeCandidate(root, receipt, true); err != nil {
		return selection, err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return selection, err
	}
	if len(homes) != 0 {
		home = homes[0]
	}
	_, options, err := settings.LoadConfigurations(root, home)
	if err != nil {
		return selection, err
	}
	selected, err := settings.SelectConfiguration(options, configuration)
	if err != nil {
		return selection, err
	}
	if err := ValidateStartConfiguration(selected.Configuration); err != nil {
		return selection, err
	}
	digest, err := IntakeDigest(receipt)
	if err != nil {
		return selection, err
	}
	selection = IntakeSelection{IntakeID: receipt.IntakeID, Candidate: candidate, Digest: digest, Configuration: selected.Name}
	body, err = json.MarshalIndent(selection, "", "  ")
	if err != nil {
		return selection, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return selection, err
	}
	unlock, err := coordination.AcquirePathWaiting(path+".lock", "intake configuration choice")
	if err != nil {
		return selection, err
	}
	defer unlock()
	return selection, WriteOriginalPayload(path, append(body, '\n'), false)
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
	digest, err := IntakeDigest(receipt)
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
	if original.IntakeID != receipt.IntakeID || originalDigest != digest {
		return fmt.Errorf("%s: original intake candidate changed", IntakeSelectionRequired)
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
	effective, err := StartConfiguration(root, configuration)
	if err != nil {
		return selection, err
	}
	err = validateIntakeSelection(root, receipt, effective, &selection)
	return selection, err
}
