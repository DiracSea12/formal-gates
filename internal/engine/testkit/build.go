package testkit

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"formal-gates/internal/coordination"
	"formal-gates/internal/testservice"
)

const buildDirectoryEnvironment = "FORMAL_GATES_TEST_BUILDS"

// BuildBinary shares immutable builds with re-executed tests in this package
// invocation. Each caller receives private bytes so native execution and install
// mutations cannot pin or modify another fixture's executable.
func BuildBinary(t testing.TB, root, source, destination string) {
	t.Helper()
	directory := os.Getenv(buildDirectoryEnvironment)
	if directory == "" {
		directory = t.TempDir()
	}
	root, err := filepath.Abs(root)
	if err != nil {
		t.Fatal(err)
	}
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(root+"\x00"+source)))
	cached := filepath.Join(directory, key, "fixture.exe")
	if err := os.MkdirAll(filepath.Dir(cached), 0700); err != nil {
		t.Fatal(err)
	}
	release, err := coordination.AcquirePathWaiting(cached+".lock", "fixture build")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err := os.Stat(cached); os.IsNotExist(err) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		command := exec.Command("go", "build", "-o", cached, source)
		command.Dir = root
		if output, err := testservice.CombinedOutput(t, ctx, command); err != nil {
			_ = os.Remove(cached)
			t.Fatalf("build %s: %v\n%s", source, err, output)
		}
	} else if err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(cached)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(destination, body, 0700); err != nil {
		t.Fatal(err)
	}
}
