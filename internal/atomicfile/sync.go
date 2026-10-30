package atomicfile

import (
	"os"
	"testing"
)

// noSyncVariable lets a test run, and the formal-gates binaries it starts,
// skip flushes. Their files live in temporary directories that are discarded
// rather than recovered after a crash, so durability buys nothing there while
// each flush costs tens of milliseconds on Windows.
const noSyncVariable = "FORMAL_GATES_UNSAFE_NO_FSYNC"

var durable = func() bool {
	if testing.Testing() {
		os.Setenv(noSyncVariable, "1")
	}
	return os.Getenv(noSyncVariable) != "1"
}()

// Sync flushes f to stable storage. It is the single flush point for state
// that must survive a crash; see noSyncVariable for the test exception.
func Sync(f *os.File) error {
	if !durable {
		return nil
	}
	return f.Sync()
}
