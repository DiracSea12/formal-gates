//go:build !windows

package persistence

import (
	"os"

	"formal-gates/internal/atomicfile"
)

func syncDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	return atomicfile.Sync(dir)
}
