package testkit

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

// nativeChildTimeout bounds a re-executed native test process. A blocked child
// must fail with its own stack instead of hanging the package until the parent
// deadline (or forever, since the parent never sets a child timeout). The limit
// stays generous: a full portable canary legitimately takes several minutes.
const nativeChildTimeout = "20m"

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
	if os.Getenv(marker) == t.Name() {
		return false
	}
	t.Parallel()
	if slots != nil {
		slots <- struct{}{}
		defer func() { <-slots }()
	}
	root := t.TempDir()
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
	// 子进程必须有界：无超时的子进程一旦阻塞会让整个测试包挂起，
	// 也让失败只剩父进程栈而看不到真正阻塞点。
	cmd := exec.Command(target, "-test.timeout="+nativeChildTimeout, "-test.v", "-test.run=^"+t.Name()+"$")
	cmd.Env = append(os.Environ(), marker+"="+t.Name())
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("native package fixture: %v\n%s", err, output)
	}
	t.Logf("%s", output)
	return true
}
