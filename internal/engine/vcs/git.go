// Package vcs owns native repository operations and their observed content identities.
package vcs

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"formal-gates/internal/commandline"
)

// Runner executes a native command in its workspace and returns stdout.
// An empty directory selects the calling process working directory.
type Runner interface {
	Run(dir, command string, args ...string) (string, error)
	RunRaw(dir, command string, input []byte, args ...string) ([]byte, error)
}

// ExecRunner 是生产 runner：直接 exec，stderr 作错误详情。
type ExecRunner struct{}

func (r ExecRunner) Run(dir, command string, args ...string) (string, error) {
	body, err := r.RunRaw(dir, command, nil, args...)
	return strings.TrimSpace(string(body)), err
}

func (ExecRunner) RunRaw(dir, command string, input []byte, args ...string) ([]byte, error) {
	if command == "git" {
		if runtime.GOOS == "windows" {
			args = gitWindowsArgs(dir, args)
		}
		args = append(gitTextOptions(), args...)
	}
	if command == "p4" {
		absolute, err := filepath.Abs(dir)
		if err != nil {
			return nil, fmt.Errorf("p4 working directory: %w", err)
		}
		args = append([]string{"-d", absolute}, args...)
	}
	return commandline.RunRaw(dir, command, input, args...)
}

// gitTextOptions keeps commit messages in UTF-8 both ways, whatever encoding
// the user's Git shows logs in.
func gitTextOptions() []string {
	return []string{"-c", "i18n.commitEncoding=UTF-8", "-c", "i18n.logOutputEncoding=UTF-8"}
}

func gitWindowsArgs(dir string, args []string) []string {
	options := []string{"-c", "core.longpaths=true"}
	if body, err := os.ReadFile(filepath.Join(dir, ".git")); err == nil {
		if gitdir, ok := strings.CutPrefix(string(body), "gitdir: "); ok {
			gitdir = strings.TrimRight(gitdir, "\r\n")
			// Repository discovery precedes core.longpaths configuration.
			options = append(options, "--git-dir="+gitdir, "--work-tree=.")
		}
	}
	return append(options, args...)
}

// Provider 绑定一个工作区根并提供该工作区的快照操作。零值不可用；New 构造。
type Provider struct {
	root            string
	configRoot      string
	name            string
	handle          WorkspaceHandle
	runner          Runner
	runtimeFiles    RuntimeFiles
	preserveRecords bool
	recordPaths     []string
	deliveryPaths   []string
}

// New 返回绑定 root 的 Git provider；runner 为 nil 时用 exec。
func New(root string, runner Runner) *Provider {
	if runner == nil {
		runner = ExecRunner{}
	}
	return &Provider{root: root, configRoot: root, name: "git", runner: runner}
}

// Root 返回绑定的仓库根（登记制的隔离工作区各自构造 Provider）。
func (p *Provider) Root() string {
	return p.root
}

var gitIdentityPattern = regexp.MustCompile(`^[0-9a-fA-F]{40}(?:[0-9a-fA-F]{24})?$`)

func gitStatusState(status string) (clean, staged bool) {
	clean = true
	for _, entry := range nulPaths(status) {
		clean = false
		if entry[0] == ' ' || entry[0] == '?' || entry[1] != ' ' {
			return false, false
		}
		staged = true
	}
	return clean, staged
}

// Resolve 返回当前 HEAD 的提交身份（40/64 位 hex，小写规范化）。
func (p *Provider) Resolve() (string, error) {
	if p.name != "git" {
		return p.nativeResolve("")
	}
	if err := p.VerifyRoot(); err != nil {
		return "", err
	}
	identity, err := p.runner.Run(p.root, "git", "rev-parse", "HEAD")
	if err != nil {
		return "", fmt.Errorf("cannot resolve git snapshot: %w", err)
	}
	identity = strings.TrimSpace(identity)
	if !gitIdentityPattern.MatchString(identity) {
		return "", fmt.Errorf("git returned an invalid immutable identity %q", identity)
	}
	return strings.ToLower(identity), nil
}

// Verify 校验 identity 是可复现的提交对象（rev-parse --verify <id>^{commit}
// 且解析结果与 identity 相等）。
func (p *Provider) Verify(identity string) error {
	if p.name != "git" {
		return p.nativeVerify(identity)
	}
	identity = strings.TrimSpace(identity)
	if !gitIdentityPattern.MatchString(identity) {
		return fmt.Errorf("invalid git snapshot identity %q", identity)
	}
	if err := p.VerifyRoot(); err != nil {
		return err
	}
	resolved, err := p.runner.Run(p.root, "git", "rev-parse", "--verify", identity+"^{commit}")
	if err != nil {
		return fmt.Errorf("cannot verify git snapshot %s: %w", identity, err)
	}
	if !strings.EqualFold(strings.TrimSpace(resolved), identity) {
		return fmt.Errorf("git cannot reproduce snapshot %s", identity)
	}
	return nil
}

// TreeDigest 返回 rev 指向提交的树身份（git rev-parse <rev>^{tree}）：候选与
// 晋升共用的内容摘要原生形态——同一棵树经不同提交历史组织（squash）内容仍
// 相等。
func (p *Provider) TreeDigest(rev string) (string, error) {
	if p.name != "git" {
		return p.nativeDigest(rev)
	}
	if err := p.VerifyRoot(); err != nil {
		return "", err
	}
	digest, err := p.runner.Run(p.root, "git", "rev-parse", rev+"^{tree}")
	if err != nil {
		return "", fmt.Errorf("cannot resolve git tree of %s: %w", rev, err)
	}
	digest = strings.TrimSpace(digest)
	if !gitIdentityPattern.MatchString(digest) {
		return "", fmt.Errorf("git returned an invalid tree identity %q", digest)
	}
	return strings.ToLower(digest), nil
}

// StagedTreeDigest 返回暂存区的树身份（git write-tree，只读）。干净 index 的
// 暂存树＝HEAD 提交的树；晋升以此分辨已写入暂存区、尚未提交的候选内容。
func (p *Provider) StagedTreeDigest() (string, error) {
	if p.name != "git" {
		return "", fmt.Errorf("%s has no immutable index tree", p.name)
	}
	if err := p.VerifyRoot(); err != nil {
		return "", err
	}
	digest, err := p.runner.Run(p.root, "git", "write-tree")
	if err != nil {
		return "", fmt.Errorf("cannot resolve the staged tree: %w", err)
	}
	digest = strings.TrimSpace(digest)
	if !gitIdentityPattern.MatchString(digest) {
		return "", fmt.Errorf("git returned an invalid tree identity %q", digest)
	}
	return strings.ToLower(digest), nil
}

// IsAncestorOrEqual 要求 ancestor 是 descendant 的祖先或与之相等。
func (p *Provider) IsAncestorOrEqual(ancestor, descendant string) error {
	if p.name != "git" {
		return p.nativeAncestor(ancestor, descendant)
	}
	resolved, err := p.runner.Run(p.root, "git", "merge-base", ancestor, descendant)
	if err != nil {
		return fmt.Errorf("cannot resolve git ancestry of %s: %w", ancestor, err)
	}
	if !strings.EqualFold(strings.TrimSpace(resolved), ancestor) {
		return fmt.Errorf("git snapshot %s is not an ancestor of the current snapshot", ancestor)
	}
	return nil
}

// CommitCount 统计 base..head 区间内的提交数（不含 base、含 head）。
func (p *Provider) CommitCount(base, head string) (int, error) {
	if p.name != "git" {
		return p.nativeCount(base, head)
	}
	output, err := p.runner.Run(p.root, "git", "rev-list", "--count", base+".."+head)
	if err != nil {
		return 0, err
	}
	count, err := strconv.Atoi(strings.TrimSpace(output))
	if err != nil {
		return 0, fmt.Errorf("git rev-list returned a non-numeric count %q", output)
	}
	return count, nil
}

// SquashToBase puts the verified tree of source on base as one commit. Only
// HEAD moves: the index and the working files already hold that tree, and other
// staged records stay staged.
func (p *Provider) SquashToBase(base, message, source string) error {
	if p.name != "git" {
		return fmt.Errorf("%s snapshots are not squashed", p.name)
	}
	old, err := p.Resolve()
	if err != nil {
		return err
	}
	args := []string{"commit-tree", source + "^{tree}", "-p", base, "-m", message}
	// Unlike commit, commit-tree leaves the project's signing setting to its caller.
	signed, err := p.runner.Run(p.root, "git", "config", "--type=bool", "--default=false", "commit.gpgSign")
	if err != nil {
		return err
	}
	if strings.TrimSpace(signed) == "true" {
		args = append(args, "-S")
	}
	identity, err := p.runner.Run(p.root, "git", args...)
	if err != nil {
		return err
	}
	_, err = p.runner.Run(p.root, "git", "update-ref", "HEAD", strings.TrimSpace(identity), old)
	return err
}

// gitCommit commits without the project's commit hooks. They serve the user's
// own commits: they rewrite or refuse messages, while the program recognizes
// its commits by the exact message it gave them.
func (p *Provider) gitCommit(options []string, args ...string) error {
	command := append([]string{"-c", "core.hooksPath=/dev/null"}, options...)
	_, err := p.runner.Run(p.root, "git", append(append(command, "commit"), args...)...)
	return err
}

// Commit records the staged or opened delivery with its bound operation
// message; Git program-owned settings keep their value in source.
func (p *Provider) Commit(message, source string) error {
	if p.preserveRecords {
		return p.CommitPaths(message, source, p.deliveryPaths)
	}
	if p.name != "git" {
		paths, err := p.ChangedPaths()
		if err != nil || len(paths) == 0 {
			return err
		}
		return p.nativeCommit(message, paths)
	}
	if err := p.PrepareSnapshot(source); err != nil {
		return err
	}
	if err := p.gitCommit(nil, "-m", message); err != nil {
		return fmt.Errorf("cannot commit: %w", err)
	}
	return nil
}

// VerifyRoot checks that the bound directory is the native working-copy root.
func (p *Provider) VerifyRoot() error {
	if p.name != "git" {
		return p.nativeRoot()
	}
	resolved, err := p.runner.Run(p.root, "git", "rev-parse", "--show-toplevel")
	if err != nil {
		return fmt.Errorf("cannot resolve git working root (the directory is not a git working copy; run `git init` and commit the current state first): %w", err)
	}
	if !SamePath(resolved, p.root) {
		return fmt.Errorf("git working root %q does not match repository root %q", resolved, p.root)
	}
	return nil
}

// RuntimeFiles carries the registered installation: its package directories,
// the installed files outside them and installer-created empty resource
// directories. Only a package directory covers the files below it.
type RuntimeFiles struct {
	Packages         []string `json:"packages,omitempty"`
	Files            []string `json:"files,omitempty"`
	EmptyDirectories []string `json:"emptyDirectories,omitempty"`
	ProjectLocations []string `json:"projectLocations,omitempty"`
	trackedPath      func(string) bool
	runtimePath      func(string) bool
	projectLocation  func(string, string) bool
}

// WithPathExclusions binds local path rules to the received inventory.
func (files RuntimeFiles) WithPathExclusions(tracked, runtime func(string) bool, location func(string, string) bool) RuntimeFiles {
	files.trackedPath, files.runtimePath, files.projectLocation = tracked, runtime, location
	return files
}

// ContainsFile reports whether path, by its canonical native identity, is a
// listed file or a regular file now present in an installed package. User files
// beside them stay project content.
func (files RuntimeFiles) ContainsFile(path string) bool {
	path = CanonicalPath(path)
	if slices.Contains(files.Files, path) {
		return true
	}
	for _, directory := range files.Packages {
		if relative, err := filepath.Rel(directory, path); err == nil && relative != "." && filepath.IsLocal(relative) {
			info, err := os.Lstat(path)
			return err == nil && info.Mode().IsRegular()
		}
	}
	for _, directory := range files.ProjectLocations {
		if files.projectLocation != nil && files.projectLocation(directory, path) {
			return true
		}
	}
	return false
}

func (p *Provider) WithRuntimeFiles(files RuntimeFiles) *Provider {
	p.runtimeFiles = files
	return p
}

func (p *Provider) isRuntimeStatusPath(path string) bool {
	return p.isRelativeRuntimePath(path) || p.runtimeFiles.ContainsFile(materialPath(p.root, path))
}

func (p *Provider) excludesTrackedPath(path string) bool {
	return p.runtimeFiles.trackedPath != nil && p.runtimeFiles.trackedPath(path)
}

func (p *Provider) isRelativeRuntimePath(path string) bool {
	return p.excludesTrackedPath(path) || p.runtimeFiles.runtimePath != nil && p.runtimeFiles.runtimePath(path)
}

func (p *Provider) isEmptyRuntimeDirectory(path string) bool {
	path = CanonicalPath(materialPath(p.root, path))
	return slices.Contains(p.runtimeFiles.EmptyDirectories, path) || slices.Contains(p.runtimeFiles.ProjectLocations, path)
}

// SamePath compares native directory identity, including a missing leaf whose
// existing parent resolves through a symlink. Cleanup uses it after deletion.
func SamePath(a, b string) bool {
	actual, actualErr := os.Stat(a)
	bound, boundErr := os.Stat(b)
	if actualErr == nil && boundErr == nil && os.SameFile(actual, bound) {
		return true
	}
	a, b = CanonicalPath(a), CanonicalPath(b)
	if os.PathSeparator == '\\' {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// CanonicalPath resolves absolute path identity through existing symlink parents.
func CanonicalPath(path string) string {
	path = absPath(path)
	parent := path
	for {
		if resolved, err := filepath.EvalSymlinks(parent); err == nil {
			suffix, _ := filepath.Rel(parent, path)
			return filepath.Join(resolved, suffix)
		}
		next := filepath.Dir(parent)
		if next == parent {
			return path
		}
		parent = next
	}
}

func absPath(path string) string {
	if path == "" {
		return path
	}
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return filepath.Clean(path)
	}
	return abs
}
