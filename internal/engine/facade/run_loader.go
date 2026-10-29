package facade

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"formal-gates/internal/engine/compatibility"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/encoder"
	"formal-gates/internal/engine/persistence"
	"formal-gates/internal/engine/protocol"
)

type originalRun struct {
	root, dir string
	request   StartRequest
	envelope  Envelope
	rules     compatibility.Resolved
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
	original.envelope, err = originalEnvelope(original.dir)
	if err != nil {
		return original, err
	}
	env := original.envelope
	if err := persistence.ValidateEnvelopeAgainst(env, Envelope{Writer: env.Writer, StateSchemaVersion: env.StateSchemaVersion, WorkflowDefinitionVersion: env.WorkflowDefinitionVersion, DefinitionSource: req.DefinitionSource, DefinitionDigest: req.DefinitionDigest, PackageDigest: req.PackageDigest, InstalledTargetIdentity: req.InstalledTargetIdentity}); err != nil {
		return original, err
	}
	original.rules, err = resolveDefinitionPayload(original.dir, env)
	return original, err
}

type originalState struct {
	store      *persistence.Store
	engine     *protocol.Engine
	state      *protocol.State
	terminal   *TerminalSummary
	nativeRoot string
	capacity   int
}

func (original originalRun) loadState(cfg protocol.Config, acquire func() (func(), error)) (originalState, error) {
	var result originalState
	if acquire == nil {
		return result, fmt.Errorf("run state requires an explicit admission window")
	}
	req, env := original.request, original.envelope
	store, err := persistence.NewStore(original.dir, persistence.Config{Envelope: &env, PackageDigest: req.PackageDigest, DefinitionSource: req.DefinitionSource, InstalledTargetIdentity: req.InstalledTargetIdentity, AcquireAdmission: acquire})
	if err != nil {
		return result, err
	}
	result.store, result.capacity = store, 16
	var content []byte
	if stored, err := store.Load(); err == nil {
		content = stored.Content
		var state protocol.State
		if err := state.UnmarshalJSON(content); err != nil {
			return result, err
		}
		result.state, result.nativeRoot = &state, state.NativeRoot
		if state.Settings != nil {
			result.capacity = state.Settings.Values.Capacity
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return result, err
	} else {
		for _, name := range []string{"terminal-summary.json", terminalIntentName} {
			data, summaryErr := os.ReadFile(filepath.Join(original.dir, name))
			if summaryErr != nil {
				continue
			}
			var summary TerminalSummary
			if err := json.Unmarshal(data, &summary); err != nil {
				return result, err
			}
			if err := persistence.ValidateEnvelopeAgainst(summary.Envelope, env); err != nil {
				return result, err
			}
			result.terminal = &summary
			if summary.Termination != nil {
				result.nativeRoot = summary.Termination.NativeRoot
				content, err = json.Marshal(summary.Termination)
				if err != nil {
					return result, err
				}
			}
			break
		}
		if _, summaryErr := os.Stat(filepath.Join(original.dir, "terminal-summary.json")); summaryErr != nil {
			if _, intentErr := os.Stat(filepath.Join(original.dir, terminalIntentName)); intentErr != nil {
				return result, err
			}
		}
	}
	cfg.Definition, cfg.Registry = original.rules.Definition, definition.Registry()
	cfg.NativeRoot, cfg.Capacity = result.nativeRoot, result.capacity
	result.engine, err = protocol.New(store, cfg)
	if err != nil {
		return result, err
	}
	if err := compatibility.CheckState(env.StateSchemaVersion, content, map[string]func([]byte) error{encoder.StateSchemaVersion: result.engine.ValidateStateContent}); err != nil {
		return result, err
	}
	return result, nil
}
