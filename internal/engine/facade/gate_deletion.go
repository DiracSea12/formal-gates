package facade

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/runtime"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/settings"
)

// CheckRetainedGateDeletion reads the original run authority even when its
// installation has been removed. It cannot write the retained run.
func CheckRetainedGateDeletion(root, runID, id, path, home string, removed map[string][]string) error {
	original, err := loadOriginalRun(root, runID)
	if err != nil {
		return err
	}
	root, request := original.root, original.request
	admission := admissionFromRequest(request)
	if err := admission.validate(); err != nil {
		return err
	}
	if !admission.matchesRoot(root) || request.RunID != runID {
		return fmt.Errorf("retained run does not match its original root and identity")
	}
	loaded, err := original.loadState(protocol.Config{}, func() (func(), error) {
		return nil, fmt.Errorf("retained gate check is read-only")
	})
	if err != nil {
		return err
	}
	if loaded.state == nil {
		summary := loaded.terminal
		if summary == nil || summary.RunID != runID || (summary.Status != "COMPLETE" && summary.Status != "ABORTED") || summary.Termination == nil || summary.Termination.Phase != runtime.PhaseTerminal {
			return fmt.Errorf("retained terminal state is incomplete")
		}
		return nil
	}
	if loaded.state.RunID != runID {
		return fmt.Errorf("retained state does not match its run identity")
	}
	return checkGateDeletion(root, runID, admission.Target, id, path, home, removed, loaded.state)
}

// CheckGateDeletion reads original run authority under the caller's shared
// source/settings windows; it must not acquire native or business write windows.
func (f *Facade) CheckGateDeletion(id, path, home string, removed map[string][]string) error {
	snap, err := f.engine.Load()
	if isMissingEngineState(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return checkGateDeletion(f.root, f.runID, f.admission.Target, id, path, home, removed, snap.State)
}

func checkGateDeletion(root, runID, target, id, path, home string, removed map[string][]string, state *protocol.State) error {
	if state.Phase == runtime.PhaseTerminal || !state.RouteConfirmed || !slices.Contains(state.SelectedGates, id) {
		return nil
	}
	blocked := func() error {
		return fmt.Errorf("未结束的 run %s（%s）已在确认的路线中选用门 %s，删除会移除它的门来源或配置选择；请在 run 结束后再删除", runID, root, id)
	}
	user, project := settings.GateDirs(root, home)
	sources := []string{
		filepath.Join(target, "gates", id+".md"),
		filepath.Join(user, id+".md"),
		filepath.Join(project, id+".md"),
	}
	// File loss depends only on this ID's surviving versions. Another version
	// preserves it as an override or fallback, without requiring review prompts.
	if slices.ContainsFunc(sources, func(source string) bool { return vcs.SamePath(source, path) }) {
		removesLast := false
		for _, source := range sources {
			info, err := os.Lstat(source)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() {
				return fmt.Errorf("gate source %s is not a direct regular file", source)
			}
			if !vcs.SamePath(source, path) {
				removesLast = false
				break
			}
			removesLast = true
		}
		if removesLast {
			return blocked()
		}
	}
	if len(removed) == 0 {
		return nil
	}
	_, options, err := settings.LoadConfigurations(root, home)
	if err != nil && !errors.Is(err, settings.ErrActiveConfigurationMissing) {
		return err
	}
	for _, option := range options {
		if option.Name != state.ConfigurationName() {
			continue
		}
		for source, names := range removed {
			if slices.Contains(names, option.Name) && vcs.SamePath(source, option.Source) {
				return blocked()
			}
		}
	}
	return nil
}
