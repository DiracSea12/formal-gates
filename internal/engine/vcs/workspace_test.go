package vcs

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestChangedPathsInUnbornRepository(t *testing.T) {
	root := t.TempDir()
	runner := ExecRunner{}
	if _, err := runner.Run(root, "git", "init", "-q"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"staged.txt", "untracked.txt", ".gates/config.json"} {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := runner.Run(root, "git", "add", "--", "staged.txt", ".gates/config.json"); err != nil {
		t.Fatal(err)
	}
	paths, err := New(root, runner).WithRuntimeFiles(settingsInventory()).ChangedPaths()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(paths, []string{"staged.txt", "untracked.txt"}) {
		t.Fatalf("changed paths = %v", paths)
	}
}

func TestCommitInUnbornRepositoryExcludesSettings(t *testing.T) {
	root := t.TempDir()
	runner := ExecRunner{}
	for _, args := range [][]string{{"init", "-q"}, {"config", "user.name", "Test"}, {"config", "user.email", "test@example.invalid"}} {
		if _, err := runner.Run(root, "git", args...); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"staged.txt", ".gates/config.json"} {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := runner.Run(root, "git", "add", "--", "staged.txt", ".gates/config.json"); err != nil {
		t.Fatal(err)
	}
	if err := New(root, runner).WithRuntimeFiles(settingsInventory()).Commit("base", "HEAD"); err != nil {
		t.Fatal(err)
	}
	files, err := runner.Run(root, "git", "ls-tree", "-r", "--name-only", "HEAD")
	if err != nil || files != "staged.txt" {
		t.Fatalf("committed files = %q, error = %v", files, err)
	}
	if data, err := os.ReadFile(filepath.Join(root, ".gates", "config.json")); err != nil || string(data) != ".gates/config.json" {
		t.Fatalf("settings = %q, error = %v", data, err)
	}
}

func TestTrackRefreshesNormalizedDeclaredFilesWithoutCommit(t *testing.T) {
	t.Parallel()
	p := realRepo(t)
	git := func(root string, args ...string) []byte {
		t.Helper()
		body, err := p.runner.RunRaw(root, "git", nil, args...)
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return body
	}
	git(p.Root(), "config", "core.autocrlf", "true")
	paths := []string{".gates/results/first.md", ".gates/results/second.md"}
	content := []byte("# Cases\n\n- Frozen case\n")
	for _, path := range paths {
		target := filepath.Join(p.Root(), filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, content, 0600); err != nil {
			t.Fatal(err)
		}
	}
	git(p.Root(), append([]string{"add", "--force", "--"}, paths...)...)
	git(p.Root(), "commit", "-qm", "Case manifests")
	base, err := p.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	workspace := filepath.Join(t.TempDir(), "candidate")
	git(p.Root(), "worktree", "add", "--detach", workspace, base)
	for _, path := range paths {
		body, err := os.ReadFile(filepath.Join(workspace, filepath.FromSlash(path)))
		if err != nil || !bytes.Contains(body, []byte("\r\n")) {
			t.Fatalf("native checkout did not materialize CRLF: %q %v", body, err)
		}
	}
	for call := range 2 {
		for _, path := range paths {
			if err := os.WriteFile(filepath.Join(workspace, filepath.FromSlash(path)), content, 0600); err != nil {
				t.Fatal(err)
			}
		}
		current := New(workspace, nil)
		physical := git(workspace, "status", "--porcelain=v1", "--untracked-files=all")
		if call == 0 && len(bytes.TrimSpace(physical)) == 0 {
			t.Fatal("regenerated manifests did not leave the expected physical dirty state")
		}
		pending, err := current.Pending(base, base)
		if err != nil || !pending.Clean || !pending.Equal || len(pending.Changes) != 0 {
			t.Fatalf("runtime manifests changed candidate readiness or logical values: %+v %v", pending, err)
		}
		if changed := git(workspace, append([]string{"diff", "--name-only", "--"}, paths...)...); len(changed) != 0 {
			t.Fatalf("regenerated manifests changed logical content: %q", changed)
		}
		if err := current.Track(paths); err != nil {
			t.Fatal(err)
		}
		pending, err = current.Pending(base, base)
		if err != nil || !pending.Clean || !pending.Equal || len(pending.Changes) != 0 {
			t.Fatalf("declared index refresh left a false commit prerequisite: %+v %v", pending, err)
		}
		if err := current.VerifyReady(); err != nil {
			t.Fatal(err)
		}
		if head, err := current.Resolve(); err != nil || head != base {
			t.Fatalf("normalization created an unnecessary commit: %s %v", head, err)
		}
		for _, path := range paths {
			body, err := os.ReadFile(filepath.Join(workspace, filepath.FromSlash(path)))
			if err != nil || !bytes.Equal(body, content) {
				t.Fatalf("tracking rewrote generated bytes: %q %v", body, err)
			}
		}
	}
	undeclared := filepath.Join(workspace, "undeclared.txt")
	if err := os.WriteFile(undeclared, []byte("not declared\n"), 0600); err != nil {
		t.Fatal(err)
	}
	current := New(workspace, nil)
	if err := current.Track(paths); err != nil {
		t.Fatal(err)
	}
	if staged := git(workspace, "diff", "--cached", "--name-only"); len(staged) != 0 || current.VerifyReady() == nil {
		t.Fatalf("tracking admitted an undeclared file: %q", staged)
	}
}

func TestVerifyReadyRejectsLogicalGitChanges(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"working", "staged", "staged-with-working-head", "untracked", "removed"} {
		t.Run(mode, func(t *testing.T) {
			p := realRepo(t)
			path := filepath.Join(p.Root(), "app.go")
			if mode == "untracked" {
				path = filepath.Join(p.Root(), "untracked.txt")
			}
			if mode == "removed" {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(path, []byte("actual changed bytes\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if strings.HasPrefix(mode, "staged") {
				if err := p.Track([]string{"app.go"}); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "staged-with-working-head" {
				if err := os.WriteFile(path, []byte("package main\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := p.VerifyReady(); err == nil {
				t.Fatal("logical changes were admitted as a clean snapshot")
			}
		})
	}
	p, _ := newStub(map[string]string{"git status": " M app.go\x00"}, map[string]string{"git diff --name-only": "native diff unavailable"})
	if err := p.VerifyReady(); err == nil || !strings.Contains(err.Error(), "native diff unavailable") {
		t.Fatal("native diff failure was hidden", err)
	}
}

// Assembly preserves an already staged removal from an immutable artifact.
func TestNativeArtifactRemovalRemainsStageable(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=Artifact Fixture", "GIT_AUTHOR_EMAIL=artifact@example.invalid", "GIT_COMMITTER_NAME=Artifact Fixture", "GIT_COMMITTER_EMAIL=artifact@example.invalid")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("native git %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	for _, path := range []string{"app.go", "removed_test.go"} {
		if err := os.WriteFile(filepath.Join(root, path), []byte("package app\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	git("add", "--all")
	git("commit", "-qm", "Artifact base")
	base := git("rev-parse", "HEAD")
	git("rm", "--", "removed_test.go")
	git("commit", "-qm", "Declared test removal")
	artifact := git("rev-parse", "HEAD")
	git("reset", "--hard", base)
	p := New(root, ExecRunner{})
	if err := p.ApplyArtifact(artifact, []string{"removed_test.go"}); err != nil {
		t.Fatal(err)
	}
	t.Logf("before Track native status=%s staged removal=%s", git("status", "--porcelain"), git("diff", "--cached", "--name-status"))
	if err := p.Track([]string{"removed_test.go"}); err != nil {
		t.Fatalf("declared artifact deletion failed common assembly Track: %v", err)
	}
	if got := git("diff", "--cached", "--name-status"); got != "D\tremoved_test.go" {
		t.Fatalf("staged native deletion changed: %q", got)
	}
}

// A staged edit can differ from both HEAD and the working bytes. All three
// native boundaries must remain visible before a declaration is committed.
func TestChangedPathsIncludesIndexAndWorkingBoundaries(t *testing.T) {
	root := t.TempDir()
	for _, field := range []string{"AUTHOR", "COMMITTER"} {
		t.Setenv("GIT_"+field+"_NAME", "Candidate Fixture")
		t.Setenv("GIT_"+field+"_EMAIL", "candidate@example.invalid")
	}
	p := New(root, nil)
	git := func(args ...string) string {
		t.Helper()
		out, err := p.runner.Run(root, "git", args...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	git("init", "-q")
	write := func(path, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, path), []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write("staged.txt", "base\n")
	write("working.txt", "base\n")
	git("add", "--all")
	git("commit", "-qm", "Inputs")
	write("staged.txt", "index edit\n")
	git("add", "--", "staged.txt")
	write("staged.txt", "base\n")
	write("working.txt", "working edit\n")
	write("new.txt", "untracked\n")
	if net := git("diff", "HEAD", "--", "staged.txt"); net != "" {
		t.Fatalf("fixture net change: %s", net)
	}
	before := git("write-tree")
	paths, err := p.ChangedPaths()
	if err != nil || !slices.Equal(paths, []string{"new.txt", "staged.txt", "working.txt"}) {
		t.Fatalf("complete change boundary %v %v", paths, err)
	}
	if git("write-tree") != before {
		t.Fatal("read changed index")
	}
}

func TestDirectoryIdentityPersistsAfterLeafRemoval(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(root, alias); err != nil {
		t.Fatal(err)
	}
	actual, alternate := filepath.Join(root, "workspace"), filepath.Join(alias, "workspace")
	if err := os.Mkdir(actual, 0755); err != nil {
		t.Fatal(err)
	}
	if !SamePath(actual, alternate) {
		t.Fatal("same native directory not recognized")
	}
	if err := os.Remove(actual); err != nil {
		t.Fatal(err)
	}
	if !SamePath(actual, alternate) {
		t.Fatal("deleted leaf registration lost directory identity")
	}
	if SamePath(actual, filepath.Join(root, "other")) {
		t.Fatal("distinct native resource conflated")
	}
}

// Native configuration distinguishes a missing resolver capability from a
// successful empty graph and an actual process or decoding failure.
// Only a new property-free directory containing declared descendants can be
// implicit; directory metadata, deletion and independent directories stay declared.
func TestDeclaredDirectoryContainerRequiresExactNativeChange(t *testing.T) {
	t.Parallel()
	for _, scenario := range []struct {
		name    string
		change  Change
		paths   []string
		allowed bool
	}{
		{"parent", Change{Path: "source", Kind: "A", Metadata: entryValue(nativeEntry{Kind: "dir"})}, []string{"source/command.go"}, true},
		{"metadata", Change{Path: "source", Kind: "A", Metadata: entryValue(nativeEntry{Kind: "dir", Properties: map[string][]byte{"custom": []byte("value")}})}, []string{"source/command.go"}, false},
		{"removed", Change{Path: "source", Kind: "D", BaseMetadata: entryValue(nativeEntry{Kind: "dir"})}, []string{"source/command.go"}, false},
		{"existing", Change{Path: "source", Kind: "M", BaseMetadata: entryValue(nativeEntry{Kind: "dir"}), Metadata: entryValue(nativeEntry{Kind: "dir"})}, []string{"source/command.go"}, false},
		{"empty", Change{Path: "source", Kind: "A", Metadata: entryValue(nativeEntry{Kind: "dir"})}, []string{"command.go"}, false},
		{"sibling-prefix", Change{Path: "source", Kind: "A", Metadata: entryValue(nativeEntry{Kind: "dir"})}, []string{"source-other/command.go"}, false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			if actual := scenario.change.IsDirectoryContainer(scenario.paths); actual != scenario.allowed {
				t.Fatalf("directory change allowance=%v want=%v", actual, scenario.allowed)
			}
		})
	}
}

func TestSVNChangedPathsFromPreservesNativeValuesAndReversions(t *testing.T) {
	t.Parallel()
	p, runner := svnFixture(t)
	base := nativeIdentityAt(t, p)
	paths, err := p.ChangedPathsFrom(base)
	if err != nil || len(paths) != 0 {
		t.Fatal("unchanged native source has a false diff", paths, err)
	}
	if err := os.WriteFile(filepath.Join(p.root, "body.txt"), []byte("changed material\n"), 0644); err != nil {
		t.Fatal(err)
	}
	nativeCommand(t, runner, p.root, "svn", "propset", "custom:directory", "changed", "empty")
	if err := os.Remove(filepath.Join(p.root, "link")); err != nil {
		t.Fatal(err)
	}
	svnWriteLink(t, filepath.Join(p.root, "link"), "empty")
	paths, err = p.ChangedPathsFrom(base)
	if err != nil || !reflect.DeepEqual(paths, []string{"body.txt", "empty", "link"}) {
		t.Fatal("complete native file/property/link diff differs", paths, err)
	}
	if err := p.Track(paths); err != nil {
		t.Fatal(err)
	}
	if err := p.Commit("test material values", "HEAD"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(p.root, "body.txt"), []byte(" leading\ntrailing\n\n"), 0644); err != nil {
		t.Fatal(err)
	}
	nativeCommand(t, runner, p.root, "svn", "propset", "custom:directory", " directory \n", "empty")
	if err := os.Remove(filepath.Join(p.root, "link")); err != nil {
		t.Fatal(err)
	}
	svnWriteLink(t, filepath.Join(p.root, "link"), "body.txt")
	paths, err = p.ChangedPathsFrom(base)
	if err != nil || len(paths) != 0 {
		t.Fatal("native values restored to development retained a false diff", paths, err)
	}
}
