//go:build windows

package atomicfile

// Windows publishes through native rename handles; FlushFileBuffers rejects directory handles.
func syncDirectory(path string) error {
	return nil
}
