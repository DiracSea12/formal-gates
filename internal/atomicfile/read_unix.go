//go:build !windows

package atomicfile

import "os"

// OpenRead opens a published file while permitting concurrent replacement.
func OpenRead(path string) (*os.File, error) {
	return os.Open(path)
}

// ReadFile reads a published file while permitting concurrent replacement.
func ReadFile(path string) ([]byte, error) {
	return os.ReadFile(path)
}
