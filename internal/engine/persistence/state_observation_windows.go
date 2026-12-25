//go:build windows

package persistence

import (
	"os"
	"path/filepath"

	"formal-gates/internal/coordination"
)

// ObserveState runs observe on dir's state file outside its write
// transaction. Windows can hide a replaced name from a concurrent open, so an
// absent state is observed again once the directory's writer has left its
// transaction. A directory without a write lock has never committed a state.
func ObserveState(dir string, observe func(path string) error) error {
	err := observe(statePath(dir))
	if !os.IsNotExist(err) {
		return err
	}
	release, lockErr := coordination.WaitPathWork(filepath.Join(dir, lockFileName))
	if os.IsNotExist(lockErr) {
		return err
	}
	if lockErr != nil {
		return lockErr
	}
	defer release()
	return observe(statePath(dir))
}
