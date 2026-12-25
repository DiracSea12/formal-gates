package vcs

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestSVNIgnoredFilesAreNotPendingInputs(t *testing.T) {
	for _, property := range []string{"svn:ignore", "svn:global-ignores"} {
		t.Run(property, func(t *testing.T) {
			p, r := svnFixture(t)
			nativeCommand(t, r, p.root, "svn", "propset", property, "build", ".")
			nativeCommand(t, r, p.root, "svn", "commit", "-m", "ignore build")
			nativeCommand(t, r, p.root, "svn", "update")
			writeRuntimeStatusFile(t, p.root, "build/out.bin", "ignored bytes")
			if paths, err := p.ChangedPaths(); err != nil || len(paths) != 0 {
				t.Fatalf("ignored changed paths=%v error=%v", paths, err)
			}
			if err := p.VerifyReady(); err != nil {
				t.Fatal(err)
			}
			base := nativeIdentityAt(t, p)
			if pending, err := p.Pending(base, base); err != nil || !pending.Clean || !pending.Equal {
				t.Fatalf("ignored pending=%+v error=%v", pending, err)
			}
			if index, err := p.IndexEntries(); err != nil || slices.ContainsFunc(index, func(e IndexEntry) bool { return strings.HasPrefix(e.Path, "build") }) {
				t.Fatalf("ignored index=%+v error=%v", index, err)
			}
			if err := p.Track([]string{"build/out.bin"}); err != nil {
				t.Fatal(err)
			}
			if paths, err := p.ChangedPaths(); err != nil || !slices.Contains(paths, "build/out.bin") {
				t.Fatalf("declared ignored delivery=%v %v", paths, err)
			}
		})
	}
}

func TestSVNMixedRevisionsRequestUpdate(t *testing.T) {
	p, r := svnFixture(t)
	writeRuntimeStatusFile(t, p.root, "body.txt", "changed")
	nativeCommand(t, r, p.root, "svn", "commit", "-m", "delivery", "body.txt")
	if status, err := p.Status(); err != nil || status != "" {
		t.Fatalf("mixed revisions are not changed paths: %q %v", status, err)
	}
	if err := p.VerifyReady(); err == nil || !strings.Contains(err.Error(), "svn update") {
		t.Fatalf("mixed readiness=%v", err)
	}
	nativeCommand(t, r, p.root, "svn", "update")
	if err := p.VerifyReady(); err != nil {
		t.Fatal(err)
	}
}

type entryQueryRunner struct {
	Runner
	recursive bool
	allowed   map[string]bool
}

func (r *entryQueryRunner) RunRaw(dir, command string, input []byte, args ...string) ([]byte, error) {
	if command == "p4" {
		targets := strings.Fields(string(input))
		for _, arg := range args {
			if strings.HasPrefix(arg, "//") {
				targets = append(targets, arg)
			}
		}
		for _, target := range targets {
			depot, _, _ := strings.Cut(target, "@")
			depot, _, _ = strings.Cut(depot, "#")
			if !r.allowed[depot] {
				return nil, fmt.Errorf("single path query requested unrelated depot %s", target)
			}
		}
	}
	if slices.Contains(args, "-R") {
		r.recursive = true
	}
	return r.Runner.RunRaw(dir, command, input, args...)
}
func (r *entryQueryRunner) Run(dir, command string, args ...string) (string, error) {
	body, err := r.RunRaw(dir, command, nil, args...)
	return strings.TrimSpace(string(body)), err
}
func TestNativeEntryReadsOnlyRequestedPath(t *testing.T) {
	for _, name := range []string{"svn", "p4"} {
		t.Run(name, func(t *testing.T) {
			p, _ := nativeFixture(t, name)
			writeRuntimeStatusFile(t, p.root, "unrelated.txt", "distinct unrelated content")
			if err := p.Track([]string{"unrelated.txt"}); err != nil {
				t.Fatal(err)
			}
			if err := p.Commit("second delivery", "HEAD"); err != nil {
				t.Fatal(err)
			}
			base := nativeIdentityAt(t, p)
			tree, err := p.TreeEntries(base)
			if err != nil {
				t.Fatal(err)
			}
			recorder := &entryQueryRunner{Runner: p.runner}
			p.runner = recorder
			paths := []string{"missing.txt"}
			for path := range tree {
				paths = append(paths, path)
			}
			slices.Sort(paths)
			for _, path := range paths {
				recorder.allowed = map[string]bool{}
				id, err := decodeNative(base)
				if err != nil {
					t.Fatal(err)
				}
				for _, address := range id.Files {
					if address.Path == path {
						recorder.allowed[address.Depot] = true
					}
				}
				value, err := p.Entry(base, path)
				if err != nil || value != tree[path] {
					t.Fatalf("entry %s=%s error=%v want=%s", path, value, err, tree[path])
				}
			}
			if recorder.recursive {
				t.Fatal("single path entry traversed the repository")
			}
			p.runner = recorder.Runner
			if value, err := p.Entry("HEAD", "body.txt"); err != nil || value != tree["body.txt"] {
				t.Fatalf("HEAD entry=%s error=%v", value, err)
			}

		})
	}
}
