package app

import (
	"os"
	"path/filepath"
	"time"

	"formal-gates/internal/atomicfile"
	"formal-gates/internal/engine/persistence"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/installation/registry"
	"formal-gates/internal/settings"
)

// watchInputs starts watching the files another process can change. Only the
// existing application path admits changes. File metadata can wake it after a
// different process writes an original input or receipt.
func (c *consumption) watchInputs(changes <-chan time.Time) {
	home, _ := os.UserHomeDir()
	registryPath := c.primary.admission.RegistryPath
	c.settingsFiles = []string{settings.UserPath(home), settings.ProjectPath(c.primary.root), settings.ProjectTokenCapPath(c.primary.root)}
	c.installationFiles = []string{registryPath, registry.TransactionPath(registryPath)}
	c.files.changed(c.settingsFiles...)
	c.files.changed(c.installationFiles...)
	c.watchRun(c.primary.runID, c.primary.stateDir)
	c.changes = changes
}

// watchRun reports whether a subscribed consumer starts watching the run now.
func (c *consumption) watchRun(id, dir string) bool {
	run := c.run(id)
	if !c.session.Subscribe || run.files != nil {
		return false
	}
	run.files = append(persistence.RecoveryFiles(dir), filepath.Join(dir, "request.json"), terminalIntentPath(dir), terminalSummaryPath(dir))
	c.files.changed(run.files...)
	return true
}

func (receipt observedOperation) needsRecheck(key operationKey) bool {
	return receipt.performed && (key.kind == workflow.ExecutionObserve || !receipt.recheck.IsZero())
}

// pollChanges queues the runs whose rechecks are due or whose inputs changed.
func (c *consumption) pollChanges(now time.Time) {
	// A native receiver keeps responsibility for operations accepted by
	// that connection. Renew only observations performed here.
	for key, receipt := range c.observed {
		if receipt.needsRecheck(key) && !c.active[key] && !now.Before(receipt.recheck) {
			delete(c.observed, key)
			c.enqueue(c.run(key.ref.RunID).owner)
		}
	}
	for _, run := range c.runs {
		for execution, wake := range run.woken {
			if !wake.recheck.IsZero() && !now.Before(wake.recheck) {
				delete(run.woken, execution)
				c.enqueue(run.owner)
			}
		}
	}
	for _, run := range c.runs {
		if !run.retryAt.IsZero() && !now.Before(run.retryAt) {
			c.enqueue(run.owner)
		}
	}
	c.pollChecks()
	c.pollFiles()
}

// pollChecks wakes a run once for each of its checks that has ended, including
// one that ended before this consumer watched it. A check that this advance
// could not record waits for the ordinary recheck.
func (c *consumption) pollChecks() {
	for id, run := range c.runs {
		for _, exit := range c.view(id).checkExits {
			if run.exited[exit] {
				continue
			}
			if _, err := os.Stat(exit); err != nil {
				continue
			}
			if run.exited == nil {
				run.exited = map[string]bool{}
			}
			run.exited[exit] = true
			c.enqueue(run.owner)
		}
	}
}

func (c *consumption) pollFiles() {
	settingsChanged := c.files.changed(c.settingsFiles...)
	installationChanged := c.files.changed(c.installationFiles...)
	childChanged := false
	for id, run := range c.runs {
		if run.files == nil {
			continue
		}
		changed := c.files.changed(run.files...)
		childChanged = childChanged || changed && id != c.primary.runID
		if changed || installationChanged || settingsChanged && !c.view(id).driveSettled() {
			c.enqueue(run.owner)
		}
	}
	if childChanged {
		c.enqueue(c.primary)
	}
}

type subscriptionFiles map[string]os.FileInfo

func (files subscriptionFiles) changed(paths ...string) bool {
	changed := false
	for _, path := range paths {
		before, known := files[path]
		var after os.FileInfo
		// Capture the identity of the opened file even during atomic replacement.
		if file, err := atomicfile.OpenRead(path); err == nil {
			after, _ = file.Stat()
			file.Close()
		}
		files[path] = after
		if !known {
			continue
		}
		if before == nil || after == nil {
			changed = changed || before != after
			continue
		}
		changed = changed || !os.SameFile(before, after) || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime())
	}
	return changed
}
