package gitenv

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestFixtureGitPreservesCallingRepository(t *testing.T) {
	const marker = "FORMAL_GATES_GIT_ENV_FIXTURE"
	git := func(root string, args ...string) string {
		t.Helper()
		command := exec.Command("git", args...)
		command.Dir = root
		output, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, output)
		}
		return strings.TrimSpace(string(output))
	}
	if root := os.Getenv(marker); root != "" {
		for _, key := range strings.Fields(git(root, "rev-parse", "--local-env-vars")) {
			if value, ok := os.LookupEnv(key); ok {
				t.Fatalf("local Git environment survived initialization: %s=%q", key, value)
			}
		}
		git(root, "config", "fixture.owner", "fixture")
		git(root, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-qm", "Fixture operation")
		return
	}
	calling, fixture := t.TempDir(), t.TempDir()
	for _, root := range []string{calling, fixture} {
		git(root, "init", "-q")
		git(root, "config", "fixture.owner", "calling")
		git(root, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-qm", "Initial content")
	}
	before := map[string][]byte{}
	for _, leaf := range []string{"config", "HEAD"} {
		body, err := os.ReadFile(filepath.Join(calling, ".git", leaf))
		if err != nil {
			t.Fatal(err)
		}
		before[leaf] = body
	}
	head := git(calling, "rev-parse", "HEAD")
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command(executable, "-test.run=^TestFixtureGitPreservesCallingRepository$")
	command.Env = append(os.Environ(), marker+"="+fixture)
	for _, key := range strings.Fields(git(calling, "rev-parse", "--local-env-vars")) {
		value := "invalid"
		switch key {
		case "GIT_DIR", "GIT_COMMON_DIR":
			value = filepath.Join(calling, ".git")
		case "GIT_WORK_TREE":
			value = calling
		case "GIT_INDEX_FILE":
			value = filepath.Join(calling, ".git", "fixture-index")
		}
		command.Env = append(command.Env, key+"="+value)
	}
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("fixture process: %v\n%s", err, output)
	}
	for leaf, body := range before {
		after, err := os.ReadFile(filepath.Join(calling, ".git", leaf))
		if err != nil || !bytes.Equal(body, after) {
			t.Fatalf("calling repository %s changed: %v", leaf, err)
		}
	}
	if actual := git(calling, "rev-parse", "HEAD"); actual != head {
		t.Fatalf("calling repository commit changed: %s != %s", actual, head)
	}
	if _, err := os.Stat(filepath.Join(calling, ".git", "fixture-index")); !os.IsNotExist(err) {
		t.Fatalf("fixture wrote the calling repository index: %v", err)
	}
	if owner := git(fixture, "config", "fixture.owner"); owner != "fixture" {
		t.Fatalf("fixture configuration = %q", owner)
	}
	if count := git(fixture, "rev-list", "--count", "HEAD"); count != "2" {
		t.Fatalf("fixture commits = %q", count)
	}
}
