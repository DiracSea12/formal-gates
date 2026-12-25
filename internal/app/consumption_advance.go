package app

import (
	"errors"
	"maps"
	"path/filepath"
	"slices"
	"time"
)

// childAdvance is a parent's request to advance one child. A zero value is a
// child the parent only lists.
type childAdvance struct {
	owner    *Application
	revision uint64
}

// advanceQueue advances each queued run and issues the work this makes ready.
// Its error ends the consumption.
func (c *consumption) advanceQueue() error {
	advanced := len(c.queue) != 0
	for len(c.queue) > 0 {
		owner := c.queue[0]
		c.queue = c.queue[1:]
		requested := map[string]childAdvance{}
		run, settled, err := c.advanceRun(owner, requested)
		if err != nil {
			return err
		}
		if settled {
			continue
		}
		c.scheduleChildren(owner, run, requested)
		c.dispatchRun(owner)
	}
	if !advanced {
		return nil
	}
	if c.session.ReportDuties != nil {
		c.result.reportDuties(c.primary.runID, c.session.ReportDuties)
	}
	for _, request := range c.requests {
		if !request.responded && request.Session.ReportDuties != nil {
			c.result.reportDuties(request.Owner.runID, request.Session.ReportDuties)
		}
	}
	return nil
}

// advanceRun advances one run locally, records its view, and collects the
// children it asks to advance. A settled run has no further work to issue.
func (c *consumption) advanceRun(owner *Application, requested map[string]childAdvance) (run Run, settled bool, err error) {
	own := failureKey{owner.runID, owner.runID}
	cost := failureKey{owner.runID, owner.runID + ":controller-cost"}
	run, retired, advanceErr := owner.RetiredTerminal()
	delete(c.failures, cost)
	if !retired {
		if shellErr := c.checkShell(); shellErr != nil {
			if c.result.Run.RunID == "" {
				var readErr error
				if c.result.Run, readErr = c.primary.Show(); readErr != nil {
					return Run{}, false, errors.Join(shellErr, readErr)
				}
			}
			return Run{}, false, shellErr
		}
		if advanceErr == nil {
			if costErr := owner.recordControllerCost(c.sessionOf(c.run(owner.runID)).Caller); costErr != nil {
				c.failures[cost] = costErr
			}
			run, advanceErr = owner.advanceLocal(func(child *Application, revision uint64) {
				requested[child.runID] = childAdvance{child, revision}
			})
		}
	}
	if owner == c.primary && c.session.Subscribe && errors.Is(advanceErr, errStaleFencingToken) {
		return Run{}, false, advanceErr
	}
	if advanceErr != nil {
		c.failures[own] = advanceErr
		var readErr error
		if run, readErr = owner.Show(); readErr != nil {
			if owner == c.primary {
				c.result.Run = Run{}
				return Run{}, false, advanceErr
			}
			return Run{}, true, nil
		}
	} else {
		delete(c.failures, own)
	}
	if owner != c.primary && c.result.Children[owner.runID].Revision != run.Revision && (c.session.Subscribe || c.failures[failureKey{c.primary.runID, c.primary.runID}] == nil) {
		c.enqueue(c.primary)
	}
	c.setView(owner.runID, run)
	c.reconcileRun(c.run(owner.runID), run, advanceErr != nil)
	return run, run.driveSettled(), nil
}

// reconcileRun aligns a run's recheck, interaction and parent wake with its
// advanced view.
func (c *consumption) reconcileRun(scheduled *consumedRun, run Run, failed bool) {
	settled := run.driveSettled()
	checkpointControl := run.Status == "SLICE_READY" && scheduled.controlled
	scheduled.retryAt = time.Time{}
	if c.session.Subscribe && (!settled || checkpointControl) && (failed || run.awaitingNativeCheck) {
		scheduled.retryAt = time.Now().Add(DeferredStartRecheck)
	}
	// An open interaction may still answer a remaining question, but
	// its display belongs to the complete group it checked.
	if interaction := scheduled.interaction; interaction != nil {
		resolved := len(scheduled.asks) != 0 && !slices.ContainsFunc(run.PendingAsks, func(ask PendingAskFace) bool {
			return slices.Contains(scheduled.asks, ask.RequestID)
		})
		if settled || resolved || interaction.command.Load() && run.Status == "ABORTING" {
			interaction.cancel()
		}
	}
	if settled || !slices.EqualFunc(scheduled.asks, run.PendingAsks, func(id string, ask PendingAskFace) bool {
		return id == ask.RequestID
	}) {
		delete(c.result.InteractionErrors, run.RunID)
	}
	if settled {
		scheduled.blocked, scheduled.woken = nil, nil
	}
}

// scheduleChildren queues the children this consumer owns and reads the view
// of each child that another consumer owns.
func (c *consumption) scheduleChildren(owner *Application, run Run, requested map[string]childAdvance) {
	for _, id := range run.SliceChildren {
		if _, found := requested[id]; !found && c.run(id).owner == nil {
			requested[id] = childAdvance{}
		}
	}
	for _, id := range slices.Sorted(maps.Keys(requested)) {
		request, scheduled := requested[id], c.run(id)
		if request.owner != nil {
			scheduled.controlled = true
		}
		if scheduled.owner != nil {
			if c.result.Children[id].Revision < request.revision {
				c.enqueue(scheduled.owner)
			}
			continue
		}
		newChild := c.watchRun(id, filepath.Join(owner.root, EngineNamespace, id))
		child := request.owner
		if child == nil {
			var err error
			child, _, err = owner.openRelated(id)
			if err != nil {
				c.failures[failureKey{id, id}] = err
				continue
			}
		}
		if c.session.OwnRun == nil || c.session.OwnRun(child.root, id) {
			scheduled.owner = child
			c.enqueue(child)
			continue
		}
		view, err := child.Show()
		if err != nil {
			c.failures[failureKey{id, id}] = err
			continue
		}
		delete(c.failures, failureKey{id, id})
		c.result.Children[id] = view
		if newChild && view.Status == "SLICE_READY" || request.owner != nil && view.Revision > request.revision {
			c.enqueue(owner)
		}
	}
}
