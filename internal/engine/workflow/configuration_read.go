package workflow

import (
	"errors"
	"fmt"

	"formal-gates/internal/settings"
)

// ConfigurationReadProblem retains the original failed configuration read.
// Its owner is the bound configuration; it never selects a worker recovery.
type ConfigurationReadProblem struct {
	Detail   string `json:"detail"`
	Revision uint64 `json:"revision"`
}

func (s *State) ConfigurationReadFailure() *ConfigurationReadProblem {
	return s.ConfigurationFailure
}

// configurationEvaluation retains the failure history at the start of an operation.
type configurationEvaluation struct {
	assessed        bool
	failedBefore    bool
	failureRevision uint64
}

func (e *Engine) evaluatingConfiguration() *Engine {
	if e.configuration != nil {
		return e
	}
	local := *e
	local.configuration = &configurationEvaluation{}
	return &local
}

func (e *Engine) assessConfigurationRead(s *State) {
	if !e.configuration.assessed {
		e.configuration.failedBefore = s.ConfigurationReadFailure() != nil
		e.configuration.assessed = true
	}
}

func (e *Engine) configurationRead(name string) (*ConfigurationRead, error) {
	sample := e.controlFacts().Configuration
	if sample == nil || sample.Name != name {
		return nil, e.requireFact(BoundConfigurationFact, name)
	}
	return sample, nil
}

func (e *Engine) readConfiguration(name string) (settings.Configuration, error) {
	sample, err := e.configurationRead(name)
	if err != nil {
		return settings.Configuration{}, err
	}
	var unavailable *ConfigurationUnavailable
	if sample.Err != nil && !errors.As(sample.Err, &unavailable) && e.configuration != nil && e.configuration.failedBefore {
		return sample.Value, &ConfigurationUnavailable{Reason: fmt.Sprintf("configuration %q could not be read in consecutive evaluations: %v", name, sample.Err)}
	}
	return sample.Value, sample.Err
}

func (e *Engine) readParent(id string) (Snapshot, error) {
	sample := e.controlFacts().Parent
	if sample == nil || sample.RunID != id {
		return Snapshot{}, e.requireFact(ParentSnapshotFact, id)
	}
	if sample.Err == nil && (sample.Snapshot.State == nil || sample.Snapshot.State.RunID != id) {
		return Snapshot{}, fmt.Errorf("parent snapshot differs from the bound run %q", id)
	}
	return sample.Snapshot, sample.Err
}

func (e *Engine) readBoundParent(s *State) (*Snapshot, error) {
	if s.SliceChild == nil || !e.controlFacts().Sources.Parent {
		return nil, nil
	}
	parent, err := e.readParent(s.SliceChild.MasterRunID)
	return &parent, err
}

func (e *Engine) recordConfigurationRead(s *State, readErr error, nextRevision uint64) bool {
	previous := s.ConfigurationReadFailure()
	if readErr == nil {
		if previous == nil {
			return false
		}
		s.clearConfigurationReadFailure()
		return true
	}
	var unavailable *ConfigurationUnavailable
	if errors.As(readErr, &unavailable) {
		return false
	}
	if e.configuration.failureRevision == 0 {
		e.configuration.failureRevision = nextRevision
	}
	failure := ConfigurationReadProblem{Detail: readErr.Error(), Revision: e.configuration.failureRevision}
	if previous != nil && previous.Detail == failure.Detail && previous.Revision == failure.Revision {
		return false
	}
	s.ConfigurationFailure = &failure
	return true
}

func (s *State) clearConfigurationReadFailure() {
	s.ConfigurationFailure = nil
}
