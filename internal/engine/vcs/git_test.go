package vcs

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// stubRunner 按 argv 前缀返回预置输出（测试替身；断言真实命令面）。
type stubRunner struct {
	responses map[string]string // 子命令空格连接的关键字 → 输出
	failures  map[string]string // 关键字 → 错误文本
	commands  [][]string        // 依序记录全部调用
}

func (s *stubRunner) Run(dir, command string, args ...string) (string, error) {
	argv := append([]string{command}, args...)
	key := strings.Join(argv, " ")
	s.commands = append(s.commands, argv)
	for prefix, msg := range s.failures {
		if strings.HasPrefix(key, prefix) {
			return "", &stubError{msg}
		}
	}
	for prefix, out := range s.responses {
		if strings.HasPrefix(key, prefix) {
			return out, nil
		}
	}
	return "", &stubError{"stub: unexpected command " + key}
}

type stubError struct{ msg string }

func (e *stubError) Error() string {
	return e.msg
}

const headIdentity = "0123456789abcdef0123456789abcdef01234567"

func newStub(responses, failures map[string]string) (*Provider, *stubRunner) {
	runner := &stubRunner{responses: responses, failures: failures}
	return New("/repo", runner), runner
}

func TestResolveValidatesIdentityShape(t *testing.T) {
	t.Parallel()
	px := map[string]string{
		"valid 40 hex":  headIdentity,
		"valid 64 hex":  headIdentity + "0123456789abcdef01234567",
		"not hex":       "zz456789abcdef0123456789abcdef01234567",
		"short":         "abc",
		"empty":         "",
		"mixed numeric": "12345",
	}
	for name, identity := range px {
		t.Run(name, func(t *testing.T) {
			p, runner := newStub(map[string]string{
				"git rev-parse --show-toplevel": "/repo",
				"git rev-parse HEAD":            identity,
			}, nil)
			got, err := p.Resolve()
			if valid := name == "valid 40 hex" || name == "valid 64 hex"; valid {
				if err != nil || got != strings.ToLower(identity) {
					t.Fatalf("resolve = %q, %v", got, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "invalid immutable identity") {
				t.Fatalf("resolve accepted %q: %v", identity, err)
			}
			if len(runner.commands) == 0 {
				t.Fatal("stub runner saw no commands")
			}
		})
	}
}

func TestVerifyRejectsInvalidAndUnreproducibleIdentities(t *testing.T) {
	t.Parallel()
	t.Run("invalid identity shape", func(t *testing.T) {
		p, _ := newStub(nil, nil)
		if err := p.Verify("abc"); err == nil || !strings.Contains(err.Error(), "invalid git snapshot identity") {
			t.Fatalf("verify accepted malformed identity: %v", err)
		}
	})
	t.Run("rev-parse fails", func(t *testing.T) {
		p, _ := newStub(map[string]string{"git rev-parse --show-toplevel": "/repo"},
			map[string]string{"git rev-parse --verify": "not an object"})
		if err := p.Verify(headIdentity); err == nil || !strings.Contains(err.Error(), "cannot verify git snapshot") {
			t.Fatalf("verify error = %v", err)
		}
	})
	t.Run("resolved identity differs", func(t *testing.T) {
		p, _ := newStub(map[string]string{
			"git rev-parse --show-toplevel": "/repo",
			"git rev-parse --verify":        "fedcba9876543210fedcba9876543210fedcba98",
		}, nil)
		if err := p.Verify(headIdentity); err == nil || !strings.Contains(err.Error(), "cannot reproduce snapshot") {
			t.Fatalf("verify error = %v", err)
		}
	})
	t.Run("reproducible identity passes case-insensitively", func(t *testing.T) {
		p, _ := newStub(map[string]string{
			"git rev-parse --show-toplevel": "/repo",
			"git rev-parse --verify":        strings.ToUpper(headIdentity),
		}, nil)
		if err := p.Verify(headIdentity); err != nil {
			t.Fatal(err)
		}
	})
}

func TestVerifyRootRejectsForeignRepositoryRoot(t *testing.T) {
	t.Parallel()
	p, _ := newStub(map[string]string{"git rev-parse --show-toplevel": "/elsewhere"}, nil)
	if _, err := p.Resolve(); err == nil || !strings.Contains(err.Error(), "does not match repository root") {
		t.Fatalf("resolve error = %v", err)
	}
	p2, _ := newStub(nil, map[string]string{"git rev-parse --show-toplevel": "boom"})
	if _, err := p2.Resolve(); err == nil || !strings.Contains(err.Error(), "cannot resolve git working root") {
		t.Fatalf("resolve error = %v", err)
	}
}

func TestIsAncestorOrEqualComparesMergeBaseResult(t *testing.T) {
	t.Parallel()
	t.Run("ancestor resolves to itself", func(t *testing.T) {
		p, _ := newStub(map[string]string{"git merge-base": headIdentity}, nil)
		if err := p.IsAncestorOrEqual(headIdentity, "head"); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("divergent base", func(t *testing.T) {
		p, _ := newStub(map[string]string{"git merge-base": "fedcba9876543210fedcba9876543210fedcba98"}, nil)
		if err := p.IsAncestorOrEqual(headIdentity, "head"); err == nil || !strings.Contains(err.Error(), "is not an ancestor of the current snapshot") {
			t.Fatalf("ancestry error = %v", err)
		}
	})
	t.Run("merge-base failure", func(t *testing.T) {
		p, _ := newStub(nil, map[string]string{"git merge-base": "no such commit"})
		if err := p.IsAncestorOrEqual(headIdentity, "head"); err == nil || !strings.Contains(err.Error(), "cannot resolve git ancestry") {
			t.Fatalf("ancestry error = %v", err)
		}
	})
}

func TestCommitCountParsesRevListOutput(t *testing.T) {
	t.Parallel()
	p, _ := newStub(map[string]string{"git rev-list --count": "2"}, nil)
	if n, err := p.CommitCount("base", "head"); err != nil || n != 2 {
		t.Fatalf("count = %d, %v", n, err)
	}
	p2, _ := newStub(map[string]string{"git rev-list --count": "two"}, nil)
	if _, err := p2.CommitCount("base", "head"); err == nil || !strings.Contains(err.Error(), "non-numeric count") {
		t.Fatalf("count error = %v", err)
	}
}

func TestStatusExcludesRuntimePathsAndPreservesDeliveryChanges(t *testing.T) {
	t.Parallel()
	p, _ := newStub(map[string]string{"git status": strings.Join([]string{
		" M tracked.go",
		"?? .gates/engine/run-1/state.json",
		"?? .gates/tmp/run-1/state.json",
		"?? .gates/run-locks/run-1.lock",
		"?? .gates/qa-isolation/case/x.md",
		"?? .gates/slices/a.json",
		"?? .gates/results/a.json",
		"?? deliverable.go",
	}, "\x00") + "\x00",
		"git diff --name-only --no-renames -z --":          "tracked.go\x00",
		"git diff --cached --name-only --no-renames -z --": "",
		"git ls-files --others --exclude-standard -z": strings.Join([]string{
			".gates/engine/run-1/state.json", ".gates/tmp/run-1/state.json", ".gates/run-locks/run-1.lock",
			".gates/qa-isolation/case/x.md", ".gates/slices/a.json", ".gates/results/a.json", "deliverable.go", "",
		}, "\x00"),
	}, nil)
	runtime := (RuntimeFiles{}).WithPathExclusions(nil, func(path string) bool {
		for _, dir := range []string{"engine", "tmp", "run-locks", "qa-isolation", "results"} {
			if strings.HasPrefix(path, ".gates/"+dir+"/") {
				return true
			}
		}
		return false
	}, nil)
	p.WithRuntimeFiles(runtime)
	got, err := p.Status()
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Join([]string{" M tracked.go", "?? .gates/slices/a.json", "?? deliverable.go"}, "\x00")
	if got != want {
		t.Fatalf("status = %q, want %q", got, want)
	}
	if err := p.VerifyReady(); err == nil || !strings.Contains(err.Error(), "unsubmitted git changes") {
		t.Fatalf("ready accepted pending changes: %v", err)
	}
	p2, _ := newStub(map[string]string{
		"git status": " M .gates/engine/run-1/state.json\x00",
		"git diff --name-only --no-renames -z --":          ".gates/engine/run-1/state.json\x00",
		"git diff --cached --name-only --no-renames -z --": "",
		"git ls-files --others --exclude-standard -z":      "",
	}, nil)
	p2.WithRuntimeFiles(runtime)
	if err := p2.VerifyReady(); err == nil {
		t.Fatal("tracked runtime modification did not block readiness")
	}
}

func TestStagedTreeDigestResolvesWriteTree(t *testing.T) {
	t.Parallel()
	t.Run("resolves and normalizes the staged identity", func(t *testing.T) {
		p, runner := newStub(map[string]string{
			"git rev-parse --show-toplevel": "/repo",
			"git write-tree":                strings.ToUpper(headIdentity),
		}, nil)
		got, err := p.StagedTreeDigest()
		if err != nil || got != headIdentity {
			t.Fatalf("staged digest = %q, %v", got, err)
		}
		if len(runner.commands) == 0 {
			t.Fatal("stub runner saw no commands")
		}
	})
	t.Run("rejects non-identity output", func(t *testing.T) {
		p, _ := newStub(map[string]string{
			"git rev-parse --show-toplevel": "/repo",
			"git write-tree":                "not a tree",
		}, nil)
		if _, err := p.StagedTreeDigest(); err == nil || !strings.Contains(err.Error(), "invalid tree identity") {
			t.Fatalf("staged digest error = %v", err)
		}
	})
	t.Run("write-tree failure wraps", func(t *testing.T) {
		p, _ := newStub(map[string]string{"git rev-parse --show-toplevel": "/repo"},
			map[string]string{"git write-tree": "index unusable"})
		if _, err := p.StagedTreeDigest(); err == nil || !strings.Contains(err.Error(), "cannot resolve the staged tree") {
			t.Fatalf("staged digest failure = %v", err)
		}
	})
}

// TestStagedOnlyClassifiesPorcelainLines：纯暂存形态判定＝porcelain 主体非空
// 且每条都是已暂存差（index 侧非空、工作区侧为空）；未暂存（含首条）、未
// 跟踪、混合与空主体（含仅剩运行期未跟踪豁免条目）都不是。
func TestStagedOnlyClassifiesPorcelainLines(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		status, tracked, staged, untracked string
		want                               bool
	}{
		"pure staged":            {"M  a.go\x00A  b.go\x00D  old\x00A  new\x00", "a.go\x00b.go\x00old\x00new\x00", "a.go\x00b.go\x00old\x00new\x00", "", true},
		"unstaged first entry":   {" M a.go\x00", "a.go\x00", "", "", false},
		"unstaged later entry":   {"M  a.go\x00 M b.go\x00", "a.go\x00b.go\x00", "a.go\x00", "", false},
		"staged and unstaged":    {"MM a.go\x00", "a.go\x00", "a.go\x00", "", false},
		"staged plus untracked":  {"M  a.go\x00?? new.go\x00", "a.go\x00", "a.go\x00", "new.go\x00", false},
		"untracked only":         {"?? new.go\x00", "", "", "new.go\x00", false},
		"empty status":           {"", "", "", "", false},
		"runtime untracked only": {"?? .gates/engine/run-1/promotion.lock\x00", "", "", ".gates/engine/run-1/promotion.lock\x00", false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			p, _ := newStub(map[string]string{
				"git status": tc.status,
				"git diff --name-only --no-renames -z --":          tc.tracked,
				"git diff --cached --name-only --no-renames -z --": tc.staged,
				"git ls-files --others --exclude-standard -z":      tc.untracked,
			}, nil)
			got, err := p.StagedOnly()
			if err != nil || got != tc.want {
				t.Fatalf("staged-only = %t, %v; want %t", got, err, tc.want)
			}
		})
	}
}

// realRepo 建立真 git 仓（exec 冒烟；无模型调用）。
func realRepo(t *testing.T) *Provider {
	t.Helper()
	root := t.TempDir()
	p := New(root, nil)
	run := func(args ...string) {
		t.Helper()
		if _, err := p.runner.Run(root, "git", args...); err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
	}
	run("init")
	run("config", "user.email", "engine-vcs@example.invalid")
	run("config", "user.name", "Engine VCS Test")
	run("config", "core.autocrlf", "false")
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte(".gates/tmp/\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "app.go"), []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run("add", "--all")
	run("commit", "-m", "base")
	return p
}

func TestAddWorktreePreservesTargetIdentity(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for _, target := range []string{filepath.Join(root, "-candidate"), "candidate"} {
		t.Run(target, func(t *testing.T) {
			runner := &stubRunner{responses: map[string]string{
				"git worktree list": "", "git worktree add": "", "git reset": "",
				"git rev-parse --path-format=absolute --git-path index": filepath.Join(root, "missing-index"),
			}}
			if err := New(root, runner).AddWorktree(target, headIdentity); err != nil {
				t.Fatal(err)
			}
			argv := []string{"git", "worktree", "add", "--no-checkout", "--detach", "--", target, headIdentity}
			if len(runner.commands) != 4 || !slices.Equal(runner.commands[1], argv) {
				t.Fatalf("worktree command = %q, want %q", runner.commands, argv)
			}
		})
	}
}

func TestGitWindowsArgumentsUseNativeWorktreeDirectory(t *testing.T) {
	t.Parallel()
	p := realRepo(t)
	base, err := p.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	workspace := filepath.Join(p.root, ".gates", "qa-isolation", "editing")
	if err := p.CreateWorkspace(workspace, base, "", WorkspaceHandle{}); err != nil {
		t.Fatal(err)
	}
	gitdir, err := p.runner.Run(workspace, "git", "rev-parse", "--absolute-git-dir")
	if err != nil {
		t.Fatal(err)
	}
	canonical, err := filepath.EvalSymlinks(workspace)
	if err != nil {
		t.Fatal(err)
	}
	relative, err := filepath.Rel(canonical, gitdir)
	if err != nil {
		t.Fatal(err)
	}
	for _, link := range []string{gitdir, relative} {
		if err := os.WriteFile(filepath.Join(workspace, ".git"), []byte("gitdir: "+link+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		for _, root := range []string{p.root, workspace} {
			args := gitWindowsArgs(root, []string{"rev-parse", "--show-toplevel"})
			got, err := p.runner.Run(root, "git", args...)
			if err != nil || !SamePath(got, root) {
				t.Fatalf("native workspace root=%q err=%v want=%q", got, err, root)
			}
		}
	}
}

type checkoutResponseRunner struct {
	Runner
	loseResponse bool
	checkouts    int
}

func (r *checkoutResponseRunner) Run(dir, command string, args ...string) (string, error) {
	output, err := r.Runner.Run(dir, command, args...)
	if command == "git" && len(args) != 0 && args[0] == "reset" {
		r.checkouts++
		if err == nil && r.loseResponse {
			r.loseResponse = false
			return output, errors.New("checkout response lost")
		}
	}
	return output, err
}

func TestGitWorkspaceCheckoutResumesNativePrefixes(t *testing.T) {
	t.Parallel()
	for _, empty := range []bool{false, true} {
		for _, prefix := range []string{"registered", "response-lost"} {
			t.Run(fmt.Sprintf("empty=%t/%s", empty, prefix), func(t *testing.T) {
				p := realRepo(t)
				if empty {
					if _, err := p.runner.Run(p.root, "git", "rm", "--", ".gitignore", "app.go"); err != nil {
						t.Fatal(err)
					}
					if err := p.Commit("empty source", "HEAD"); err != nil {
						t.Fatal(err)
					}
				}
				base, err := p.Resolve()
				if err != nil {
					t.Fatal(err)
				}
				path := filepath.Join(p.root, ".gates", "qa-isolation", "editing")
				runner := &checkoutResponseRunner{Runner: p.runner, loseResponse: prefix == "response-lost"}
				creator := New(p.root, runner)
				if prefix == "registered" {
					if _, err := p.runner.Run(p.root, "git", "worktree", "add", "--no-checkout", "--detach", path, base); err != nil {
						t.Fatal(err)
					}
					if ready, err := p.At(path).WorkspaceCheckoutReady(); err != nil || ready {
						t.Fatalf("registered workspace is ready=%t err=%v", ready, err)
					}
				}
				err = creator.CreateWorkspace(path, base, "", WorkspaceHandle{})
				if (err != nil) != (prefix == "response-lost") {
					t.Fatalf("checkout prefix %s err=%v", prefix, err)
				}
				workspace := p.At(path)
				if ready, err := workspace.WorkspaceCheckoutReady(); err != nil || !ready {
					t.Fatalf("completed workspace is ready=%t err=%v", ready, err)
				}
				want, err := p.TreeDigest(base)
				if err != nil {
					t.Fatal(err)
				}
				if got, err := workspace.StagedTreeDigest(); err != nil || got != want {
					t.Fatalf("checkout index=%q err=%v want=%q", got, err, want)
				}
				if !empty {
					if body, err := os.ReadFile(filepath.Join(path, "app.go")); err != nil || string(body) != "package main\n" {
						t.Fatalf("source file=%q err=%v", body, err)
					}
				}
				for _, name := range []string{"app.go", "user.txt"} {
					if err := os.WriteFile(filepath.Join(path, name), []byte("user content\n"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				for range 2 {
					if err := creator.CreateWorkspace(path, base, "", WorkspaceHandle{}); err != nil {
						t.Fatal(err)
					}
				}
				if runner.checkouts != 1 {
					t.Fatalf("checkout repeated after completion: %d", runner.checkouts)
				}
				for _, name := range []string{"app.go", "user.txt"} {
					if body, err := os.ReadFile(filepath.Join(path, name)); err != nil || string(body) != "user content\n" {
						t.Fatalf("repeated creation changed %s=%q err=%v", name, body, err)
					}
				}
			})
		}
	}
}

func TestNestedGitWorkspacesPreserveContentAndCleanup(t *testing.T) {
	t.Parallel()
	p := realRepo(t)
	base, err := p.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	validation := filepath.Join(p.Root(), ".gates", "qa-isolation", "validation", strings.Repeat("a", 64))
	child := filepath.Join(validation, ".gates", "qa-isolation", "child-"+strings.Repeat("b", 64), strings.Repeat("c", 64))
	if runtime.GOOS == "windows" {
		validation = filepath.Join(p.Root(), ".gates", "qa-isolation", "validation")
		child = filepath.Join(validation, ".gates", "qa-isolation", "child")
	}
	if err := p.CreateWorkspace(validation, base, "", WorkspaceHandle{}); err != nil {
		t.Fatal(err)
	}
	if err := p.At(validation).CreateWorkspace(child, base, "", WorkspaceHandle{}); err != nil {
		t.Fatal(err)
	}
	resumed := New(p.Root(), nil)
	for range 2 {
		identity, observed, err := resumed.ObservedWorkspace(child, base, "", WorkspaceHandle{})
		if err != nil || !observed || identity != base {
			t.Fatalf("observed child = %s, %t, %v", identity, observed, err)
		}
	}
	content := []byte("package main // child workspace\n")
	if err := os.WriteFile(filepath.Join(child, "app.go"), content, 0o600); err != nil {
		t.Fatal(err)
	}
	workspace := resumed.At(child)
	if err := workspace.Track([]string{"app.go"}); err != nil {
		t.Fatal(err)
	}
	if err := workspace.Commit("child content", "HEAD"); err != nil {
		t.Fatal(err)
	}
	head, err := workspace.Resolve()
	if err != nil || head == base {
		t.Fatalf("child snapshot = %s, %v", head, err)
	}
	body, err := resumed.runner.RunRaw(child, "git", nil, "show", head+":app.go")
	if err != nil || string(body) != string(content) {
		t.Fatalf("committed child content = %q, %v", body, err)
	}
	for _, path := range []string{child, validation} {
		if err := resumed.CleanupWorkspace(path, "", WorkspaceHandle{}); err != nil {
			t.Fatal(err)
		}
		if absent, err := resumed.WorkspaceAbsent(path, WorkspaceHandle{}); err != nil || !absent {
			t.Fatalf("workspace %s absent = %t, %v", path, absent, err)
		}
	}
	if err := p.VerifyReady(); err != nil {
		t.Fatal(err)
	}
}

func TestRealRepositorySmokeCoversProviderOperations(t *testing.T) {
	t.Parallel()
	p := realRepo(t)
	base, err := p.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Verify(base); err != nil {
		t.Fatal(err)
	}
	if err := p.VerifyReady(); err != nil {
		t.Fatalf("clean repository not ready: %v", err)
	}
	// 运行期未跟踪产物不阻断就绪；交付文件（未跟踪或被跟踪修改）阻断。
	if err := os.MkdirAll(filepath.Join(p.Root(), ".gates/tmp/run-1"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(p.Root(), ".gates/tmp/run-1/state.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := p.VerifyReady(); err != nil {
		t.Fatalf("runtime untracked artifact blocked readiness: %v", err)
	}
	if err := os.WriteFile(filepath.Join(p.Root(), "deliverable.go"), []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := p.VerifyReady(); err == nil {
		t.Fatal("untracked deliverable did not block readiness")
	}
	paths, err := p.ChangedPaths()
	if err != nil || len(paths) != 1 || paths[0] != "deliverable.go" {
		t.Fatalf("changed paths = %v, %v", paths, err)
	}
	if err := p.Track(paths); err != nil {
		t.Fatal(err)
	}
	if err := p.Commit("candidate work", "HEAD"); err != nil {
		t.Fatal(err)
	}
	head, err := p.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	if err := p.IsAncestorOrEqual(base, head); err != nil {
		t.Fatal(err)
	}
	if n, err := p.CommitCount(base, head); err != nil || n != 1 {
		t.Fatalf("count = %d, %v", n, err)
	}
	changes, err := p.Changes(base, head)
	if err != nil || len(changes) != 1 || changes[0].Path != "deliverable.go" {
		t.Fatalf("native changes = %v, %v", changes, err)
	}
	// 追加第二个提交后区间为 2；squash 压回 1 且最终树不变（差异面为空）。
	if err := os.WriteFile(filepath.Join(p.Root(), "deliverable.go"), []byte("package main // touched\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	paths, err = p.ChangedPaths()
	if err != nil || len(paths) != 1 || paths[0] != "deliverable.go" {
		t.Fatalf("changed paths = %v, %v", paths, err)
	}
	if err := p.Track(paths); err != nil {
		t.Fatal(err)
	}
	if err := p.Commit("second commit", "HEAD"); err != nil {
		t.Fatal(err)
	}
	head, err = p.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	if n, err := p.CommitCount(base, head); err != nil || n != 2 {
		t.Fatalf("count after second commit = %d, %v", n, err)
	}
	if err := p.SquashToBase(base, "organized candidate", head); err != nil {
		t.Fatal(err)
	}
	squashed, err := p.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	if n, err := p.CommitCount(base, squashed); err != nil || n != 1 {
		t.Fatalf("count after squash = %d, %v", n, err)
	}
	if err := p.IsAncestorOrEqual(base, squashed); err != nil {
		t.Fatal(err)
	}
	if err := p.VerifyReady(); err != nil {
		t.Fatalf("squash left pending changes: %v", err)
	}
	if squashed == head {
		t.Fatal("squash produced the pre-squash identity")
	}
	// 暂存树只读探针：干净 index 的暂存树＝HEAD 提交的树。
	staged, err := p.StagedTreeDigest()
	if err != nil {
		t.Fatal(err)
	}
	squashTree, err := p.TreeDigest(squashed)
	if err != nil {
		t.Fatal(err)
	}
	if staged != squashTree {
		t.Fatalf("clean staged tree = %s, want the HEAD tree %s", staged, squashTree)
	}
	// 纯暂存形态：HEAD 在 base、候选树只在暂存区。
	if _, err := p.runner.Run(p.Root(), "git", "reset", "-q", "--soft", base); err != nil {
		t.Fatal(err)
	}
	stagedOnly, err := p.StagedOnly()
	if err != nil || !stagedOnly {
		t.Fatalf("soft-reset midstate staged-only = %t (%v)", stagedOnly, err)
	}
	// 叠加未暂存修改后不再属于该形态。
	if err := os.WriteFile(filepath.Join(p.Root(), "app.go"), []byte("package main // user edit\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if stagedOnly, err := p.StagedOnly(); err != nil || stagedOnly {
		t.Fatalf("unstaged modification classified staged-only = %t (%v)", stagedOnly, err)
	}
}

func (s *stubRunner) RunRaw(dir, command string, input []byte, args ...string) ([]byte, error) {
	out, err := s.Run(dir, command, args...)
	return []byte(out), err
}

// A missing tool reports which program to install while keeping the
// not-found cause for callers that tolerate an absent optional tool.
func TestExecRunnerNamesMissingTool(t *testing.T) {
	_, err := ExecRunner{}.Run(t.TempDir(), "formal-gates-missing-vcs-tool")
	if err == nil || !strings.Contains(err.Error(), "TOOL_UNAVAILABLE: formal-gates-missing-vcs-tool") || !errors.Is(err, exec.ErrNotFound) {
		t.Fatalf("missing tool error = %v", err)
	}
}
