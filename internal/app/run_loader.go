package app

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/atomicfile"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/persistence"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/workflow"
)

type originalRun struct {
	root, dir string
	request   StartRequest
	envelope  Envelope
	rules     ruleDefinition
}

// inspectRunEvidence examines each candidate until one exists or cannot be read.
func inspectRunEvidence(dir string, includeState bool, inspect func(string) error) (string, error) {
	published := terminalSummaryPath(dir)
	// Publication installs the summary before removing the intent. If the
	// intent disappears after the first summary lookup, read the summary again.
	if includeState {
		if err := persistence.ObserveState(dir, inspect); !errors.Is(err, fs.ErrNotExist) {
			return filepath.Join(dir, "state.json"), err
		}
	}
	for _, path := range []string{published, terminalIntentPath(dir), published} {
		if err := inspect(path); !errors.Is(err, fs.ErrNotExist) {
			return path, err
		}
	}
	return "", fs.ErrNotExist
}

func readRunEvidence(dir string, includeState bool) (string, []byte, error) {
	var body []byte
	path, err := inspectRunEvidence(dir, includeState, func(path string) error {
		var readErr error
		body, readErr = atomicfile.ReadFile(path)
		return readErr
	})
	return path, body, err
}

// RunRecord is what a state or terminal summary file says about its run,
// whichever program version wrote it.
type RunRecord struct {
	RunID, OwnerSession, ParentRunID, Status string
}

// ReadRunRecord reads a file without opening the run it belongs to.
func ReadRunRecord(path string) (RunRecord, error) {
	return decodeRunRecord(persistence.ReadFile(path))
}

// CurrentRunRecord reads the evidence that currently stands for a run of this
// program and names its file.
func CurrentRunRecord(root, runID string) (string, RunRecord, error) {
	path, data, err := readRunEvidence(filepath.Join(root, EngineNamespace, runID), true)
	record, err := decodeRunRecord(data, err)
	return path, record, err
}

func decodeRunRecord(data []byte, err error) (RunRecord, error) {
	if err != nil {
		return RunRecord{}, err
	}
	type facts struct {
		RunID, OwnerSession, Status string
		SliceChild                  struct{ MasterRunID string }
	}
	var file struct {
		facts
		Content, Termination facts
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return RunRecord{}, err
	}
	var record RunRecord
	for _, part := range []facts{file.facts, file.Content, file.Termination} {
		record.RunID = cmp.Or(record.RunID, part.RunID)
		record.OwnerSession = cmp.Or(record.OwnerSession, part.OwnerSession)
		record.ParentRunID = cmp.Or(record.ParentRunID, part.SliceChild.MasterRunID)
		record.Status = cmp.Or(record.Status, part.Status)
	}
	return record, nil
}

// RunEstablished includes finished runs whose only current evidence is a published summary.
func RunEstablished(root, runID string) (bool, error) {
	return runDirectoryEstablished(filepath.Join(root, EngineNamespace, runID))
}

func runDirectoryEstablished(dir string) (bool, error) {
	_, err := inspectRunEvidence(dir, true, func(path string) error {
		_, err := os.Stat(path)
		return err
	})
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func engineRunEntries(root string) ([]os.DirEntry, error) {
	entries, err := os.ReadDir(filepath.Join(root, EngineNamespace))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return entries, err
}

// nativeRunState is a read-only discovery snapshot, without installation admission.
type nativeRunState struct {
	*workflow.State
	envelope Envelope
}

func readNativeRunState(root, id string) (nativeRunState, error) {
	dir := filepath.Join(root, EngineNamespace, id)
	body, err := persistence.ReadState(dir)
	if err != nil {
		return nativeRunState{}, err
	}
	var document struct {
		Envelope
		Content *workflow.State
	}
	if err := json.Unmarshal(body, &document); err != nil {
		return nativeRunState{}, err
	}
	if document.Content == nil {
		return nativeRunState{}, fmt.Errorf("engine state is missing from %s", dir)
	}
	return nativeRunState{State: document.Content, envelope: document.Envelope}, nil
}

func nativeRunStates(root, runID string) (map[string]nativeRunState, error) {
	entries, err := engineRunEntries(root)
	if err != nil {
		return nil, err
	}
	states := map[string]nativeRunState{}
	for _, entry := range entries {
		if !entry.IsDir() || runID != "" && entry.Name() != runID {
			continue
		}
		state, err := readNativeRunState(root, entry.Name())
		if err != nil && runID != "" && !isMissingEngineState(err) {
			return nil, err
		}
		if err == nil {
			states[entry.Name()] = state
		}
	}
	return states, nil
}

// RunIDs enumerates original runs in directory order. An unfinished run needs
// its admitted writer. A published terminal summary is read-only.
func RunIDs(root string, includeTerminal bool) (unfinished, terminal []string, err error) {
	entries, err := engineRunEntries(root)
	if err != nil {
		return nil, nil, err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dir := filepath.Join(root, EngineNamespace, entry.Name())
		path, err := unfinishedRunPath(dir)
		if err != nil {
			return nil, nil, err
		}
		if path != "" {
			unfinished = append(unfinished, entry.Name())
		} else if includeTerminal {
			if _, err := os.Stat(terminalSummaryPath(dir)); err == nil {
				terminal = append(terminal, entry.Name())
			} else if !errors.Is(err, fs.ErrNotExist) {
				return nil, nil, err
			}
		}
	}
	return unfinished, terminal, nil
}

// unfinishedRunPath identifies durable work that still requires its writer.
func unfinishedRunPath(stateDir string) (string, error) {
	stat := func(path string) error {
		_, err := os.Stat(path)
		return err
	}
	if err := persistence.ObserveState(stateDir, stat); err == nil {
		return filepath.Join(stateDir, "state.json"), nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	path := terminalIntentPath(stateDir)
	if err := stat(path); err == nil {
		return path, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	return "", nil
}

// UnfinishedRunAdmission reads the original request bound to an established
// run. A start intent without an established run still belongs to startup.
func UnfinishedRunAdmission(root, runID string) (*Admission, error) {
	if !validRunID(runID) {
		return nil, fmt.Errorf("engine open: run id %q is invalid", runID)
	}
	dir := filepath.Join(root, EngineNamespace, runID)
	path, err := unfinishedRunPath(dir)
	if path == "" || err != nil {
		return nil, err
	}
	data, err := os.ReadFile(filepath.Join(dir, "request.json"))
	if err != nil {
		return nil, err
	}
	var request StartRequest
	if err := json.Unmarshal(data, &request); err != nil {
		return nil, err
	}
	admission := admissionFromRequest(request)
	return &admission, nil
}

func loadOriginalRun(root, runID string) (originalRun, error) {
	var original originalRun
	root, err := filepath.Abs(strings.TrimSpace(root))
	if err != nil {
		return original, err
	}
	if !validRunID(runID) {
		return original, fmt.Errorf("engine open: run id %q is invalid", runID)
	}
	original.root, original.dir = root, filepath.Join(root, filepath.FromSlash(EngineNamespace), runID)
	data, err := os.ReadFile(filepath.Join(original.dir, "request.json"))
	if err != nil {
		return original, fmt.Errorf("%s: intake receipt is unavailable", InvalidIntakeConfirmation)
	}
	if err := json.Unmarshal(data, &original.request); err != nil {
		return original, fmt.Errorf("engine open: request JSON is invalid: %w", err)
	}
	req := original.request
	if req.InstalledTargetIdentity == "" || req.PackageDigest == "" {
		return original, unsupported("installedTargetIdentity", "non-empty", req.InstalledTargetIdentity)
	}
	if req.DefinitionSource != DefaultDefinitionSource {
		return original, unsupported("definitionSource", DefaultDefinitionSource, req.DefinitionSource)
	}
	original.envelope = Envelope{
		Writer: persistence.Writer, StateSchemaVersion: definition.StateSchemaVersion,
		WorkflowDefinitionVersion: definition.WorkflowDefinitionVersion,
		DefinitionSource:          req.DefinitionSource, DefinitionDigest: req.DefinitionDigest,
		PackageDigest: req.PackageDigest, InstalledTargetIdentity: req.InstalledTargetIdentity,
	}
	original.rules, err = resolveDefinitionPayload(original.dir, original.envelope)
	return original, err
}

type originalState struct {
	store      *persistence.Store
	engine     *runstate.Control
	snapshot   workflow.Snapshot
	terminal   *TerminalSummary
	nativeRoot string
}

func (original originalRun) loadState(cfg workflow.Config, acquire func() (func(), error), sources runstate.Sources) (originalState, error) {
	var result originalState
	env := original.envelope
	store, err := persistence.NewStore(original.dir, runPersistenceConfig(persistence.Config{Envelope: &env, AcquireAdmission: acquire}))
	if err != nil {
		return result, err
	}
	result.store = store
	cfg.Capacity = 16
	var state *workflow.State
	var revision uint64
	if stored, err := store.Load(); err == nil {
		state = &workflow.State{}
		if err := state.UnmarshalJSON(stored.Content); err != nil {
			return result, err
		}
		revision = stored.Revision
		if state.Settings != nil {
			cfg.Capacity = state.Settings.Values.Capacity
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return result, err
	} else {
		_, data, summaryErr := readRunEvidence(original.dir, false)
		if errors.Is(summaryErr, fs.ErrNotExist) {
			return result, err
		}
		if summaryErr != nil {
			return result, summaryErr
		}
		var summary TerminalSummary
		if err := json.Unmarshal(data, &summary); err != nil {
			return result, err
		}
		if err := persistence.ValidateEnvelopeAgainst(summary.Envelope, env); err != nil {
			return result, err
		}
		result.terminal = &summary
		state = summary.Termination
	}
	if state != nil {
		result.nativeRoot = state.NativeRoot
	}
	cfg.Definition, cfg.Registry = original.rules.Definition, definition.WorkflowRegistry()
	cfg.NativeRoot = result.nativeRoot
	result.engine, err = runstate.New(store, cfg, sources)
	if err != nil {
		return result, err
	}
	snapshot, err := result.engine.ValidateSnapshot(revision, state)
	if err := checkStateFormat(env.StateSchemaVersion, err); err != nil {
		return result, err
	}
	if result.terminal == nil {
		result.snapshot = snapshot
	}
	return result, nil
}

// runPersistenceConfig supplies the app-owned run artifact lifecycle.
// promotion.lock remains so existing waiters and new callers share one lock file.
func runPersistenceConfig(cfg persistence.Config) persistence.Config {
	cfg.RetainedEntries = []string{"request.json", "workflow.json", "materials", "checks", "native", "slice-guarantee.json", "terminal-summary.json", "terminal-summary.intent.json", "promotion.lock"}
	cfg.RemovedEntries = []string{"payloads", "slice-receipt.json", qa.CaseScratch}
	return cfg
}
