//go:build !windows

package installation

import (
	"os"

	"formal-gates/internal/atomicfile"
)

func replaceInstallBinary(completed, target, retired string) error {
	return atomicfile.Replace(completed, target)
}

func retireInstallBinary(path, retired string) error { return removeInstallBinary(path) }

func reserveInstallDirectory(path string) error { return nil }

func reserveInstallBinary(path string) (*os.File, error) { return nil, nil }

func installBinaryInUse(path string, err error) bool { return false }

func deferOuterCleanup(path string, journal outerInstallJournal) error { return nil }
