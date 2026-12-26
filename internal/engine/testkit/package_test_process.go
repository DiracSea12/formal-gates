package testkit

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/testservice"
)

// RunNativePackageTest runs the parent test in parallel in its own native package.
// Windows uses independent executable bytes so the parent image cannot pin the
// child's package.
// It returns false in the child process so the caller executes the test body.
func RunNativePackageTest(t *testing.T) bool {
	t.Helper()
	return RunLimitedNativePackageTest(t, nil)
}

// RunLimitedNativePackageTest is RunNativePackageTest for tests that share a
// scarce machine resource: the child starts only after taking a slot, so at
// most cap(slots) such children run at once. A nil slots channel is unlimited.
func RunLimitedNativePackageTest(t *testing.T, slots chan struct{}) bool {
	t.Helper()
	const marker = "FORMAL_GATES_NATIVE_TEST_CHILD"
	if child := os.Getenv(marker); child == t.Name() || strings.HasPrefix(child, t.Name()+"/") {
		return false
	}
	t.Parallel()
	if slots != nil {
		slots <- struct{}{}
		defer func() { <-slots }()
	}
	root := ShortRoot(t)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	name := "native.test"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	target := filepath.Join(root, "bin", name)
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		payload, err := os.ReadFile(executable)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, payload, 0o700); err != nil {
			t.Fatal(err)
		}
	} else if err := os.Link(executable, target); err != nil {
		t.Fatal(err)
	}
	// The child has the package's time limit and reaches it first, so that a
	// blocked test reports its own stack.
	limit := time.Duration(0)
	if deadline, limited := t.Deadline(); limited {
		limit = time.Until(deadline) * 9 / 10
	}
	cmd := exec.Command(target, "-test.timeout="+limit.String(), "-test.v", "-test.run=^"+regexp.QuoteMeta(t.Name())+"$")
	cmd.Env = append(os.Environ(), marker+"="+t.Name())
	output, err := testservice.CombinedOutput(t, t.Context(), cmd)
	if err != nil {
		t.Fatalf("native package fixture: %v\n%s", err, output)
	}
	t.Logf("%s", output)
	return true
}
