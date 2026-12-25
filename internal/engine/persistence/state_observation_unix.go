//go:build !windows

package persistence

// ObserveState runs observe on dir's state file outside its write
// transaction. A POSIX rename never hides the replaced name.
func ObserveState(dir string, observe func(path string) error) error {
	return observe(statePath(dir))
}
