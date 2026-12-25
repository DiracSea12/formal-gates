package app

import (
	"time"

	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
)

// Outcome is what a finished run leaves in the project, read from its retained
// state and the project's version control.
type Outcome struct {
	// Version is the delivered version, or the last one a terminated run committed.
	Version string `json:"version,omitempty"`
	// Committed are the files changed between the run's start and Version.
	Committed []string `json:"committed,omitempty"`
	// Pending are the changed files a terminated run leaves uncommitted.
	Pending []string `json:"pending,omitempty"`
	// Restore tells how to undo what a terminated run leaves.
	Restore []string `json:"restore,omitempty"`
	// Batches say what each batch of the confirmed plan delivers.
	Batches []string `json:"batches,omitempty"`
	// Cases count what became of the QA cases of each kind.
	Cases         []workflow.CaseTally `json:"cases,omitempty"`
	ElapsedMillis *int64               `json:"elapsedMillis,omitempty"`
	// Unread is why the facts above are incomplete.
	Unread string `json:"unread,omitempty"`
}

// ReadOutcome adds what a finished run leaves in the project. A child delivers
// through its parent and has no outcome of its own.
func (f *Application) ReadOutcome(run Run) Run {
	if !run.terminal() || run.MasterRunID != "" {
		return run
	}
	outcome, err := f.outcome(run)
	if err != nil {
		outcome.Unread = err.Error()
	}
	run.Outcome = &outcome
	return run
}

func (f *Application) outcome(run Run) (Outcome, error) {
	if run.RunID != f.runID {
		// A child's last call returns its finished parent.
		parent, _, err := f.openRelated(run.RunID)
		if err != nil {
			return Outcome{}, err
		}
		f = parent
	}
	if run.Status == "ABORTED" {
		return f.terminatedOutcome(run.Termination)
	}
	return f.deliveredOutcome(run.Termination)
}

func (f *Application) deliveredOutcome(s *workflow.State) (Outcome, error) {
	outcome := Outcome{Version: vcs.Revision(s.PromotedSnapshot()), Batches: s.ConfirmedDeliverables(), Cases: s.CaseTallies()}
	summary, err := f.readSummary()
	if err != nil {
		return outcome, err
	}
	completed, err := time.Parse(time.RFC3339Nano, summary.CompletedAt)
	if err != nil {
		return outcome, err
	}
	outcome.ElapsedMillis = elapsedMillis(s.StartedAt, completed)
	outcome.Committed, err = f.changedFiles(s.BaseSnapshot, s.PromotedSnapshot())
	return outcome, err
}

func (f *Application) terminatedOutcome(s *workflow.State) (Outcome, error) {
	var outcome Outcome
	head := s.AcceptedNativeSnapshot()
	if head != s.InitialSnapshot {
		outcome.Version = vcs.Revision(head)
		var err error
		if outcome.Committed, err = f.changedFiles(s.InitialSnapshot, head); err != nil {
			return outcome, err
		}
	}
	native, err := f.deliveryWorkspace(s)
	if err != nil {
		return outcome, err
	}
	if outcome.Pending, err = native.ChangedPaths(); err != nil {
		return outcome, err
	}
	outcome.Restore, err = native.RestoreSteps(s.InitialSnapshot, head, len(outcome.Pending) != 0)
	return outcome, err
}

// changedFiles lists the files that differ between two versions. SVN also
// reports directories, which are not files a user changed.
func (f *Application) changedFiles(base, head string) ([]string, error) {
	changes, err := f.vcs.Changes(base, head)
	var files []string
	for _, change := range changes {
		if !change.Directory() {
			files = append(files, change.Path)
		}
	}
	return files, err
}
