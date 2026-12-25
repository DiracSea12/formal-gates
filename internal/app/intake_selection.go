package app

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"formal-gates/internal/atomicfile"
	"formal-gates/internal/coordination"
	"formal-gates/internal/engine/definition"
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

// readIntakeSelection reads the user's recorded choice for an intake.
func readIntakeSelection(root, identity string) (IntakeSelection, error) {
	var selection IntakeSelection
	path, err := intakeSelectionPath(root, identity)
	if err != nil {
		return selection, err
	}
	body, err := os.ReadFile(path)
	if err != nil {
		return selection, fmt.Errorf("%s: explicitly select this intake's configuration before startup: %w", IntakeSelectionRequired, err)
	}
	return selection, json.Unmarshal(body, &selection)
}

// lockIntakeSelection locks the user's recorded choice for an intake.
func lockIntakeSelection(root, identity string) (func(), error) {
	path, err := intakeSelectionPath(root, identity)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("%s: explicitly select this intake before startup: %w", IntakeSelectionRequired, err)
	}
	return coordination.AcquireExistingPathWaiting(path+".lock", "intake configuration choice")
}

// checkIntakeSelection validates the user's recorded choice for an intake
// against the named saved configuration.
func checkIntakeSelection(root string, receipt IntakeConfirmationReceipt, configuration string, files intakeFiles) error {
	unlock, err := lockIntakeSelection(root, receipt.IntakeID)
	if err != nil {
		return err
	}
	defer unlock()
	current, err := StartConfiguration(root, configuration)
	if err != nil {
		return fmt.Errorf("%s: %w", IntakeSelectionRequired, err)
	}
	_, err = validateIntakeSelection(root, receipt, current, files)
	return err
}

// SelectIntake reuses a matching choice or records a current interaction after
// rechecking its candidate, saved configuration and prior selection under locks.
// An empty configuration proposes the one already recorded for the intake.
// commit receives the validated choice and configuration while their locks are
// held, so its owner can order either reuse or writing with its lifecycle.
func SelectIntake(ctx context.Context, root, candidate, configuration string, confirm func(IntakeSelection, settings.Effective, IntakePreview) error, commit func(IntakeSelection, settings.Configuration, func() error) error, home string) (IntakeSelection, error) {
	var selection IntakeSelection
	if err := ctx.Err(); err != nil {
		return selection, err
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
	prepare := func() (IntakeSelection, settings.Effective, IntakePreview, error) {
		body, err := atomicfile.ReadFile(candidate)
		if err != nil {
			return IntakeSelection{}, settings.Effective{}, IntakePreview{}, err
		}
		var receipt IntakeConfirmationReceipt
		if err := json.Unmarshal(body, &receipt); err != nil {
			return IntakeSelection{}, settings.Effective{}, IntakePreview{}, err
		}
		if err := checkUnusedIntake(root, receipt.IntakeID); err != nil {
			return IntakeSelection{}, settings.Effective{}, IntakePreview{}, err
		}
		preview, err := CheckIntakeCandidate(root, receipt, true)
		if err != nil {
			return IntakeSelection{}, settings.Effective{}, IntakePreview{}, fmt.Errorf("%w\n这份受理材料已经不能用来启动。重新预检，再请用户选择配置。", err)
		}
		preview.IntakeCandidate = receipt
		effective, options, err := settings.LoadConfigurations(root, home)
		if err != nil {
			return IntakeSelection{}, settings.Effective{}, IntakePreview{}, err
		}
		proposed := configuration
		if proposed == "" {
			recorded, err := readIntakeSelection(root, receipt.IntakeID)
			if errors.Is(err, os.ErrNotExist) {
				var names []string
				for _, option := range options {
					names = append(names, option.Name)
				}
				err = fmt.Errorf("%s: 用户还没有选择配置。用 configuration 提议一个已保存的配置，请用户决定：%s", IntakeSelectionRequired, strings.Join(names, "、"))
			}
			if err != nil {
				return IntakeSelection{}, settings.Effective{}, IntakePreview{}, err
			}
			proposed = recorded.Configuration
		}
		selected, err := settings.SelectConfiguration(options, proposed)
		if err != nil {
			return IntakeSelection{}, settings.Effective{}, IntakePreview{}, err
		}
		if err := ValidateStartConfiguration(selected.Configuration); err != nil {
			return IntakeSelection{}, settings.Effective{}, IntakePreview{}, err
		}
		effective.ConfigurationName, effective.Configuration, effective.ConfigurationSource = selected.Name, selected.Configuration, selected.Source
		digest, err := intakeSelectionDigest(receipt, selected.Name, selected.Configuration)
		return IntakeSelection{IntakeID: receipt.IntakeID, Candidate: candidate, Digest: digest, Configuration: selected.Name}, effective, preview, err
	}
	selection, selected, preview, err := prepare()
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
	if _, same := matchingIntakeSelection(prior, selection); !same {
		if confirm == nil {
			return selection, fmt.Errorf("%s: a current user selection interaction is required", IntakeSelectionRequired)
		}
		if err := confirm(selection, selected, preview); err != nil {
			return selection, err
		}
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
	current, _, _, err := prepare()
	if err != nil {
		return selection, err
	}
	recorded, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return selection, err
	}
	recordedSelection, reuse := matchingIntakeSelection(recorded, selection)
	if current != selection || !bytes.Equal(prior, recorded) && !reuse {
		return selection, fmt.Errorf("%s: intake, saved configuration or selection changed during user interaction; review the current choice", IntakeSelectionRequired)
	}
	if reuse {
		selection = recordedSelection
	}
	write := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if reuse {
			return nil
		}
		body, err := json.MarshalIndent(selection, "", "  ")
		if err != nil {
			return err
		}
		return WriteOriginalPayload(path, append(body, '\n'), false)
	}
	if commit != nil {
		return selection, commit(selection, selected.Configuration, write)
	}
	return selection, write()
}

func matchingIntakeSelection(body []byte, selection IntakeSelection) (IntakeSelection, bool) {
	var recorded IntakeSelection
	if json.Unmarshal(body, &recorded) != nil {
		return recorded, false
	}
	return recorded, recorded.IntakeID == selection.IntakeID &&
		recorded.Digest == selection.Digest &&
		recorded.Configuration == selection.Configuration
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
	return definition.Digest(body), nil
}

func validateIntakeSelection(root string, receipt IntakeConfirmationReceipt, effective settings.Effective, files intakeFiles) (IntakeSelection, error) {
	selection, err := readIntakeSelection(root, receipt.IntakeID)
	if err != nil {
		return IntakeSelection{}, err
	}
	digest, err := intakeSelectionDigest(receipt, effective.ConfigurationName, effective.Configuration)
	if err != nil {
		return IntakeSelection{}, err
	}
	if selection.IntakeID != receipt.IntakeID || selection.Digest != digest || selection.Configuration != effective.ConfigurationName {
		return IntakeSelection{}, fmt.Errorf("%s: intake or configuration changed; explicitly select the current candidate", IntakeSelectionRequired)
	}
	body, err := atomicfile.ReadFile(selection.Candidate)
	if err != nil {
		return IntakeSelection{}, err
	}
	var original IntakeConfirmationReceipt
	if err := json.Unmarshal(body, &original); err != nil {
		return IntakeSelection{}, err
	}
	originalDigest, err := IntakeDigest(original)
	if err != nil {
		return IntakeSelection{}, err
	}
	materialDigest, err := IntakeDigest(receipt)
	if err != nil {
		return IntakeSelection{}, err
	}
	if original.IntakeID != receipt.IntakeID || originalDigest != materialDigest {
		return IntakeSelection{}, fmt.Errorf("%s: original intake candidate changed", IntakeSelectionRequired)
	}
	if _, err := files.checkCandidate(root, original, true); err != nil {
		return IntakeSelection{}, err
	}
	return selection, nil
}

// IntakeRun names the run started from an intake, or "" when there is none. It
// reads the startup binding retained by established runs, including terminal
// runs. Incomplete startup prefixes do not consume an intake.
func IntakeRun(root, identity string) (string, error) {
	directory := filepath.Join(root, filepath.FromSlash(EngineNamespace))
	entries, err := os.ReadDir(directory)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		stateDir := filepath.Join(directory, entry.Name())
		established, err := runDirectoryEstablished(stateDir)
		if err != nil {
			return "", err
		}
		if !established {
			continue
		}
		body, err := os.ReadFile(filepath.Join(stateDir, "request.json"))
		// A directory without a request provides no intake binding.
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return "", err
		}
		var request StartRequest
		if err := json.Unmarshal(body, &request); err != nil {
			return "", err
		}
		if request.IntakeSelection != nil && request.IntakeSelection.IntakeID == identity {
			return request.RunID, nil
		}
	}
	return "", nil
}

func checkUnusedIntake(root, identity string) error {
	runID, err := IntakeRun(root, identity)
	if err != nil {
		return err
	}
	if runID != "" {
		return fmt.Errorf("%s: 该受理已启动 run %s，如需继续请打开该 run；如需新 run 请重新预检并选择", IntakeSelectionRequired, runID)
	}
	return nil
}

// CheckIntakeSelection reads the recorded choice without making a selection.
// An empty configuration reads and validates the recorded configuration name.
func CheckIntakeSelection(root, candidate, configuration, home string) (IntakeSelection, error) {
	var selection IntakeSelection
	body, err := atomicfile.ReadFile(candidate)
	if err != nil {
		return selection, err
	}
	var receipt IntakeConfirmationReceipt
	if err := json.Unmarshal(body, &receipt); err != nil {
		return selection, err
	}
	if err := checkUnusedIntake(root, receipt.IntakeID); err != nil {
		return selection, err
	}
	if home == "" {
		home, err = os.UserHomeDir()
		if err != nil {
			return selection, err
		}
	}
	release, err := settings.LockConfigurations(root, home)
	if err != nil {
		return selection, err
	}
	defer release()
	unlock, err := lockIntakeSelection(root, receipt.IntakeID)
	if err != nil {
		return selection, err
	}
	defer unlock()
	if configuration == "" {
		if selection, err = readIntakeSelection(root, receipt.IntakeID); err != nil {
			return selection, err
		}
		configuration = selection.Configuration
	}
	effective, options, err := settings.LoadConfigurations(root, home)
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
	effective.ConfigurationName, effective.Configuration, effective.ConfigurationSource = selected.Name, selected.Configuration, selected.Source
	return validateIntakeSelection(root, receipt, effective, intakeFiles{})
}
