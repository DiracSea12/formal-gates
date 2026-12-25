package vcs

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

// Worktree is the native registration, rather than a directory-existence claim.
type Worktree struct{ Path, Identity string }

func (p *Provider) At(root string, handles ...WorkspaceHandle) *Provider {
	child := *p
	child.root = root
	if len(handles) != 0 {
		child.handle = handles[0]
	}
	return &child
}

func (p *Provider) Worktrees() ([]Worktree, error) {
	out, err := p.runner.Run(p.root, "git", "worktree", "list", "--porcelain")
	if err != nil {
		return nil, err
	}
	var result []Worktree
	var item Worktree
	for _, line := range strings.Split(out+"\n\n", "\n") {
		switch {
		case strings.HasPrefix(line, "worktree "):
			item.Path = strings.TrimPrefix(line, "worktree ")
		case strings.HasPrefix(line, "HEAD "):
			item.Identity = strings.TrimPrefix(line, "HEAD ")
		case line == "" && item.Path != "":
			result = append(result, item)
			item = Worktree{}
		}
	}
	return result, nil
}
func (p *Provider) AddWorktree(path, base string) error {
	target := path
	if !filepath.IsAbs(target) {
		target = filepath.Join(p.root, target)
	}
	exists, err := p.WorkspaceExists(target, WorkspaceHandle{})
	if err != nil {
		return err
	}
	if !exists {
		if _, err := p.runner.Run(p.root, "git", "worktree", "add", "--no-checkout", "--detach", "--", path, base); err != nil {
			return err
		}
	}
	workspace := p.At(target)
	if exists {
		identity, err := workspace.Resolve()
		if err != nil {
			return err
		}
		if identity != base {
			return fmt.Errorf("workspace identity differs from original source")
		}
	}
	ready, err := workspace.WorkspaceCheckoutReady()
	if err != nil || ready {
		return err
	}
	_, err = p.runner.Run(target, "git", "reset", "--hard", "--no-recurse-submodules", base)
	return err
}

// WorkspaceCheckoutReady observes Git's index, atomically installed after the
// initial checkout. Native workspace registration alone also exists without it.
func (p *Provider) WorkspaceCheckoutReady() (bool, error) {
	if p.name != "git" {
		return true, nil
	}
	index, err := p.runner.Run(p.root, "git", "rev-parse", "--path-format=absolute", "--git-path", "index")
	if err != nil {
		return false, err
	}
	_, err = os.Stat(index)
	if os.IsNotExist(err) {
		return false, nil
	}
	return err == nil, err
}
func (p *Provider) RemoveWorktree(path string) error {
	_, err := p.runner.Run(p.root, "git", "worktree", "remove", "--force", path)
	return err
}
func (p *Provider) Pin(ref, identity string) error {
	_, err := p.runner.Run(p.root, "git", "update-ref", ref, identity)
	return err
}
func (p *Provider) RemoveRef(ref string) error {
	_, err := p.runner.Run(p.root, "git", "update-ref", "-d", ref)
	return err
}
func (p *Provider) Ref(ref string) (string, error) {
	out, err := p.runner.Run(p.root, "git", "for-each-ref", "--format=%(objectname)", ref)
	return strings.TrimSpace(out), err
}
func (p *Provider) FastForward(identity string) error {
	_, err := p.runner.Run(p.root, "git", "merge", "--ff-only", identity)
	return err
}
func (p *Provider) Message(identity string) (string, error) {
	if p.name != "git" {
		return p.nativeMessage(identity)
	}
	out, err := p.runner.Run(p.root, "git", "show", "-s", "--format=%B", identity)
	return strings.TrimSpace(out), err
}
func nulPaths(out string) []string {
	var paths []string
	for _, path := range strings.Split(out, "\x00") {
		if path != "" {
			paths = append(paths, path)
		}
	}
	return paths
}
func (p *Provider) ChangedPaths() ([]string, error) {
	if p.name != "git" {
		paths, err := p.nativeChangedPaths()
		return slices.DeleteFunc(p.inputPaths(paths), p.recordPath), err
	}
	return p.gitChangedPaths("", true)
}

// ChangedSources lists the changed paths that identity already holds.
func (p *Provider) ChangedSources(identity string) ([]string, error) {
	changes, err := p.ChangedPaths()
	if err != nil {
		return nil, err
	}
	var sources []string
	for _, path := range changes {
		entry, err := p.Entry(identity, path)
		if err != nil {
			return nil, err
		}
		if entry != "" {
			sources = append(sources, path)
		}
	}
	return sources, nil
}

// WorkspaceEntries lists the paths on disk with their modes, without the native
// tool's own records.
func (p *Provider) WorkspaceEntries() (map[string]os.FileMode, error) {
	entries := map[string]os.FileMode{}
	err := filepath.WalkDir(p.root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(p.root, path)
		if err != nil {
			return err
		}
		if relative == ".git" || relative == ".svn" {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		entries[filepath.ToSlash(relative)] = info.Mode()
		return nil
	})
	return entries, err
}

// Discard returns the workspace to its registered identity and the earlier
// entries, whatever was edited or committed there since: other paths are
// removed, and the native tool restores the sources of that version.
func (p *Provider) Discard(identity string, earlier map[string]os.FileMode) error {
	entries, err := p.WorkspaceEntries()
	if err != nil {
		return err
	}
	for path, mode := range entries {
		before, present := earlier[path]
		target := materialPath(p.root, path)
		if !present || before.Type() != mode.Type() {
			err = os.RemoveAll(target)
		} else if before != mode {
			err = os.Chmod(target, before.Perm())
		}
		if err != nil {
			return err
		}
	}
	if p.name == "git" {
		_, err = p.runner.Run(p.root, "git", "reset", "--hard", "--no-recurse-submodules", identity)
		return err
	}
	return p.nativeRevert(identity)
}

func (p *Provider) gitChangedPaths(base string, includeIndex bool) ([]string, error) {
	args := []string{"diff", "--name-only", "--no-renames", "-z"}
	if base != "" {
		args = append(args, base)
	}
	out, err := p.runner.RunRaw(p.root, "git", nil, append(args, "--")...)
	if err != nil {
		return nil, err
	}
	paths := nulPaths(string(out))
	if includeIndex {
		staged, err := p.gitStagedPaths("")
		if err != nil {
			return nil, err
		}
		paths = append(paths, nulPaths(string(staged))...)
	}
	untracked, err := p.gitUntrackedPaths()
	if err != nil {
		return nil, err
	}
	paths = append(p.inputPaths(paths), untracked...)
	slices.Sort(paths)
	return slices.DeleteFunc(slices.Compact(paths), p.recordPath), nil
}

func (p *Provider) gitStagedPaths(source string) ([]byte, error) {
	args := []string{"diff", "--cached", "--name-only", "--no-renames", "-z"}
	if source != "" && source != "HEAD" {
		args = append(args, source)
	}
	return p.runner.RunRaw(p.root, "git", nil, append(args, "--")...)
}

func (p *Provider) inputPaths(paths []string) []string {
	return slices.DeleteFunc(paths, p.excludesTrackedPath)
}

func (p *Provider) gitUntrackedPaths() ([]string, error) {
	body, err := p.runner.RunRaw(p.root, "git", nil, "ls-files", "--others", "--exclude-standard", "-z")
	return slices.DeleteFunc(nulPaths(string(body)), p.isRuntimeStatusPath), err
}

// ChangedPathsFrom compares the actual editing workspace with its complete
// immutable source, including materials already committed in that workspace.
func (p *Provider) ChangedPathsFrom(base string) ([]string, error) {
	if p.name == "git" {
		return p.gitChangedPaths(base, false)
	}
	source, err := p.TreeEntries(base)
	if err != nil {
		return nil, err
	}
	current, err := p.workingTreeEntries()
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, change := range p.entryChanges(source, current) {
		paths = append(paths, change.Path)
	}
	return slices.DeleteFunc(paths, p.recordPath), nil
}

func (p *Provider) workingTreeEntries() (map[string]string, error) {
	head, err := p.Resolve()
	if err != nil {
		return nil, err
	}
	current, err := p.TreeEntries(head)
	if err != nil {
		return nil, err
	}
	entries, err := p.IndexEntries()
	if err != nil {
		return nil, err
	}
	working := map[string]string{}
	for _, entry := range entries {
		working[entry.Path] = entry.Metadata
	}
	pending, err := p.ChangedPaths()
	if err != nil {
		return nil, err
	}
	for _, path := range pending {
		target := materialPath(p.root, path)
		info, err := os.Lstat(target)
		if os.IsNotExist(err) || errors.Is(err, syscall.ENOTDIR) {
			delete(current, path)
			continue
		}
		if err != nil {
			return nil, err
		}
		if info.IsDir() {
			current[path] = working[path]
			continue
		}
		for descendant := range current {
			if strings.HasPrefix(descendant, path+"/") {
				delete(current, descendant)
			}
		}
		value := nativeEntry{Kind: "file"}
		if working[path] != "" {
			if err := json.Unmarshal([]byte(working[path]), &value); err != nil {
				return nil, err
			}
		}
		body, err := workingBytes(target)
		if err != nil {
			return nil, err
		}
		if info.Mode()&os.ModeSymlink != 0 && value.Properties["svn:special"] != nil {
			body = append([]byte("link "), body...)
		}
		value.Content, value.Action, value.Resolve = body, "", nil
		current[path] = entryValue(value)
	}
	return current, nil
}

// ValidateDeclaredChanges admits only declared workspace changes and native
// directory containers required to hold declared descendants.
func (p *Provider) ValidateDeclaredChanges(base string, paths []string) ([]string, Pending, error) {
	changes, err := p.ChangedPaths()
	if err != nil {
		return nil, Pending{}, err
	}
	pending, err := p.Pending(base, "")
	if err != nil {
		return nil, Pending{}, err
	}
	for _, path := range changes {
		if !slices.Contains(paths, path) && !slices.ContainsFunc(pending.Changes, func(c Change) bool { return c.Path == path && c.IsDirectoryContainer(paths) }) {
			return nil, Pending{}, fmt.Errorf("candidate contains undeclared change: %s", path)
		}
	}
	return changes, pending, nil
}

// DeclaredDeliveryPaths removes installed runtime leaves that are absent from
// the observed changes. Explicitly declared ignored artifacts and observed
// tracked runtime changes remain eligible for staging.
func (p *Provider) DeclaredDeliveryPaths(paths, changes []string) []string {
	return slices.DeleteFunc(slices.Clone(paths), func(path string) bool {
		return !slices.Contains(changes, path) && p.runtimeFiles.ContainsFile(materialPath(p.root, path))
	})
}

// PrepareSnapshot restores only program-owned settings in Git's index to the
// admitted source. Working files and all delivery entries remain untouched.
func (p *Provider) PrepareSnapshot(source string) error {
	if p.name != "git" {
		return nil
	}
	staged, err := p.gitStagedPaths(source)
	if err != nil {
		return err
	}
	paths := slices.DeleteFunc(nulPaths(string(staged)), func(path string) bool { return !p.excludesTrackedPath(path) })
	if len(paths) == 0 {
		return nil
	}
	args := []string{"--literal-pathspecs", "reset", "-q"}
	if source != "HEAD" {
		args = append(args, source)
	}
	_, err = p.runner.Run(p.root, "git", append(append(args, "--"), paths...)...)
	return err
}

// Track stages only declared differences between the working files and index.
// An artifact's already staged removal or addition is an observed prefix.
func (p *Provider) Track(paths []string) error {
	if p.name != "git" {
		return p.nativeTrack(paths)
	}
	if len(paths) == 0 {
		return nil
	}
	changed, err := p.runner.RunRaw(p.root, "git", nil, append([]string{"ls-files", "--modified", "--others", "-z", "--"}, paths...)...)
	if err != nil {
		return err
	}
	remaining := nulPaths(string(changed))
	slices.Sort(remaining)
	remaining = slices.Compact(remaining)
	if len(remaining) == 0 {
		return nil
	}
	_, err = p.runner.Run(p.root, "git", append([]string{"add", "--all", "--force", "--"}, remaining...)...)
	return err
}

// ApplyArtifact uses Git's tree checkout, including executable and symlink modes.
// Missing entries are removals; both endpoints of a rename are declared paths.
func (p *Provider) ApplyArtifact(identity string, paths []string) error {
	if p.name != "git" {
		return p.nativeApply(identity, paths)
	}
	for _, path := range paths {
		working, err := p.runner.RunRaw(p.root, "git", nil, "diff", "--name-only", "--no-renames", "-z", identity, "--", path)
		if err != nil {
			return err
		}
		staged, err := p.runner.RunRaw(p.root, "git", nil, "diff", "--cached", "--name-only", "--no-renames", "-z", identity, "--", path)
		if err != nil {
			return err
		}
		if len(working) == 0 && len(staged) == 0 {
			continue
		}
		entry, err := p.Entry(identity, path)
		if err != nil {
			return err
		}
		if strings.TrimSpace(entry) == "" {
			if _, err = p.runner.Run(p.root, "git", "rm", "--force", "--ignore-unmatch", "--", path); err != nil {
				return err
			}
		} else if _, err = p.runner.Run(p.root, "git", "restore", "--source="+identity, "--staged", "--worktree", "--", path); err != nil {
			return err
		}
	}
	return nil
}

func (p *Provider) Entry(identity, path string) (string, error) {
	if p.name != "git" {
		id, err := p.snapshotIdentity(identity)
		if err != nil {
			return "", err
		}
		if p.name == "svn" {
			return p.svnEntry(id, path)
		}
		id.Files = slices.DeleteFunc(slices.Clone(id.Files), func(address nativeAddress) bool { return address.Path != path })
		entries, err := p.p4Entries(id)
		return entries[path], err
	}
	return p.runner.Run(p.root, "git", "ls-tree", identity, "--", path)
}

// Change is the complete native tree entry transition. Rename endpoints are
// represented as a deletion and addition so neither path can be omitted.
type Change struct {
	Path         string `json:"path"`
	Kind         string `json:"kind"`
	BaseMode     string `json:"baseMode"`
	Mode         string `json:"mode"`
	BaseObject   string `json:"baseObject"`
	Object       string `json:"object"`
	BaseMetadata string `json:"baseMetadata,omitempty"`
	Metadata     string `json:"metadata,omitempty"`
}

// Directory reports a change to a directory itself, which SVN records apart
// from the files in it.
func (c Change) Directory() bool {
	return c.Mode == "040000" || c.BaseMode == "040000"
}

func (p *Provider) Changes(base, identity string) ([]Change, error) {
	if p.name != "git" {
		return p.nativeChanges(base, identity)
	}
	args := []string{"diff", "--raw", "--no-abbrev", "--no-renames", "-z", base}
	if identity != "" {
		args = append(args, identity)
	}
	args = append(args, "--")
	out, err := p.runner.RunRaw(p.root, "git", nil, args...)
	if err != nil {
		return nil, err
	}
	fields := nulPaths(string(out))
	if len(fields)%2 != 0 {
		return nil, fmt.Errorf("native change inventory is incomplete")
	}
	var changes []Change
	for i := 0; i < len(fields); i += 2 {
		metadata := strings.Fields(strings.TrimPrefix(fields[i], ":"))
		if len(metadata) != 5 {
			return nil, fmt.Errorf("native change metadata is incomplete")
		}
		changes = append(changes, Change{Path: fields[i+1], Kind: metadata[4], BaseMode: metadata[0], Mode: metadata[1], BaseObject: metadata[2], Object: metadata[3]})
	}
	return slices.DeleteFunc(changes, func(change Change) bool { return p.excludesTrackedPath(change.Path) }), nil
}
