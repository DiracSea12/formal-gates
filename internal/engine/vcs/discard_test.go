package vcs

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// discardWorkspace is a run-owned copy of a project with nested sources.
func discardWorkspace(t *testing.T, name string) *Provider {
	t.Helper()
	var p *Provider
	if name == "git" {
		runner := ExecRunner{}
		root := nativeFixtureDirectory(t)
		nativeCommand(t, runner, root, "git", "init", "-q")
		nativeCommand(t, runner, root, "git", "config", "user.name", "fixture")
		nativeCommand(t, runner, root, "git", "config", "user.email", "fixture@example.invalid")
		p = NewNative(root, name, runner)
	} else {
		p, _ = nativeFixture(t, name)
	}
	files := []string{"app.txt", "lib/deep/one.txt", "lib/two.txt"}
	for _, path := range files {
		target := filepath.Join(p.root, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte("source of "+path+"\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.Track(files); err != nil {
		t.Fatal(err)
	}
	if err := p.Commit("nested sources", "HEAD"); err != nil {
		t.Fatal(err)
	}
	base := nativeIdentityAt(t, p)
	if name != "git" {
		workspace, _ := nativeWorkspaceAt(t, p, base, "trial")
		return workspace
	}
	path := filepath.Join(nativeFixtureDirectory(t), "trial")
	if err := p.AddWorktree(path, base); err != nil {
		t.Fatal(err)
	}
	return p.At(path)
}

// workspaceFiles reads every file with its permissions, without native records.
func workspaceFiles(t *testing.T, root string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Name() == ".svn" || entry.Name() == ".git" {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		key, _ := filepath.Rel(root, path)
		info, err := entry.Info()
		if err != nil {
			return err
		}
		value := info.Mode().String()
		if !entry.IsDir() {
			body, err := workingBytes(path)
			if err != nil {
				return err
			}
			value += " " + string(body)
		}
		files[filepath.ToSlash(key)] = value
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// openedChanges asks the native tool itself what is still open or in conflict.
func openedChanges(t *testing.T, p *Provider) string {
	t.Helper()
	switch p.name {
	case "git":
		return nativeCommand(t, p.runner, p.root, "git", "status", "--porcelain")
	case "svn":
		return nativeCommand(t, p.runner, p.root, "svn", "status", "--no-ignore")
	}
	for _, command := range []string{"opened", "resolve", "reconcile"} {
		args := []string{command}
		if command != "opened" {
			args = append(args, "-n")
		}
		records, err := p.p4JSON(append(args, "//"+p.handle.Client+"/...")...)
		if err != nil {
			t.Fatal(err)
		}
		for _, record := range records {
			if record["clientFile"] != "" {
				return command + ": " + record["clientFile"] + " " + record["action"]
			}
		}
	}
	return ""
}

func TestDiscardReturnsTheWorkspaceToItsSource(t *testing.T) {
	for _, name := range []string{"git", "svn", "p4"} {
		t.Run(name, func(t *testing.T) {
			p := discardWorkspace(t, name)
			identity := nativeIdentityAt(t, p)
			before := workspaceFiles(t, p.root)
			entries, err := p.WorkspaceEntries()
			if err != nil {
				t.Fatal(err)
			}
			at := func(path string) string { return filepath.Join(p.root, filepath.FromSlash(path)) }
			write := func(path, body string) {
				t.Helper()
				if err := os.MkdirAll(filepath.Dir(at(path)), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(at(path), []byte(body), 0644); err != nil {
					t.Fatal(err)
				}
			}
			native := func(args map[string][]string) {
				t.Helper()
				var err error
				if name == "p4" {
					_, err = p.p4Raw(nil, args[name]...)
				} else {
					_, err = p.runner.Run(p.root, name, args[name]...)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			for _, change := range []struct {
				name    string
				run     func()
				sources []string
			}{
				{"modified", func() { write("app.txt", "changed\n") }, []string{"app.txt"}},
				{"modified and read-only", func() { write("app.txt", "changed\n"); _ = os.Chmod(at("app.txt"), 0444) }, []string{"app.txt"}},
				{"read-only", func() { _ = os.Chmod(at("lib/two.txt"), 0444) }, []string{}},
				{"deleted", func() { _ = os.Remove(at("app.txt")) }, []string{"app.txt"}},
				{"deleted directory", func() { _ = os.RemoveAll(at("lib")) }, nil},
				{"created", func() {
					write("left.txt", "left")
					write("build/deep/out.txt", "out")
					write("lib/new.txt", "new")
					_ = os.MkdirAll(at("empty-left/inner"), 0755)
				}, []string{}},
				{"file replaced by a directory", func() { _ = os.Remove(at("app.txt")); write("app.txt/inner.txt", "inner") }, nil},
				{"directory replaced by a file", func() { _ = os.RemoveAll(at("lib")); write("lib", "file") }, nil},
				{"added in the native tool", func() {
					write("staged/new.txt", "new")
					native(map[string][]string{"git": {"add", "staged/new.txt"}, "svn": {"add", "--parents", "staged/new.txt"}, "p4": {"add", at("staged/new.txt")}})
				}, []string{}},
				{"edited in the native tool", func() {
					native(map[string][]string{"git": {"status"}, "svn": {"propset", "custom:trial", "x", "app.txt"}, "p4": {"edit", at("app.txt")}})
					write("app.txt", "changed\n")
					native(map[string][]string{"git": {"add", "app.txt"}, "svn": {"status"}, "p4": {"opened"}})
				}, []string{"app.txt"}},
				{"deleted in the native tool", func() {
					native(map[string][]string{"git": {"rm", "-q", "app.txt"}, "svn": {"delete", "app.txt"}, "p4": {"delete", at("app.txt")}})
				}, []string{"app.txt"}},
				{"committed by the command", func() {
					write("app.txt", "committed\n")
					write("committed/new.txt", "new")
					if err := p.Track([]string{"app.txt", "committed/new.txt"}); err != nil {
						t.Fatal(err)
					}
					if err := p.Commit("made by the command", "HEAD"); err != nil {
						t.Fatal(err)
					}
				}, []string{}},
			} {
				t.Run(change.name, func(t *testing.T) {
					change.run()
					sources, err := p.ChangedSources(identity)
					if err != nil {
						t.Error("changed sources", err)
					}
					if change.sources != nil && !slices.Equal(sources, change.sources) || change.sources == nil && len(sources) == 0 {
						t.Errorf("changed sources = %q", sources)
					}
					if err := p.Discard(identity, entries); err != nil {
						t.Error("discard", err)
					}
					if left := openedChanges(t, p); left != "" {
						t.Errorf("left open: %s", left)
					}
					after := workspaceFiles(t, p.root)
					for path, value := range before {
						if after[path] != value {
							t.Errorf("%s = %q, want %q", path, after[path], value)
						}
					}
					for path := range after {
						if _, ok := before[path]; !ok {
							t.Errorf("left behind: %s", path)
						}
					}
					if nativeIdentityAt(t, p) != identity {
						t.Error("discard moved the workspace")
					}
				})
			}
			// The workspace still takes and delivers an ordinary change.
			write("lib/two.txt", "delivered\n")
			if err := p.Track([]string{"lib/two.txt"}); err != nil {
				t.Fatal(err)
			}
			if err := p.Commit("after trials", "HEAD"); err != nil {
				t.Fatal(err)
			}
			if left := strings.TrimSpace(openedChanges(t, p)); left != "" {
				t.Fatal(left)
			}
		})
	}
}

// The named paths take the held revision whatever a writer did to them, and
// every other change stays.
func TestP4ArtifactReplacesTheEditsOfItsPaths(t *testing.T) {
	p := discardWorkspace(t, "p4")
	at := func(path string) string { return filepath.Join(p.root, path) }
	write := func(body string, paths ...string) {
		t.Helper()
		for _, path := range paths {
			if err := os.WriteFile(at(path), []byte(body), 0644); err != nil {
				t.Fatal(err)
			}
		}
	}
	native := func(args ...string) {
		t.Helper()
		if _, err := p.p4Raw(nil, args...); err != nil {
			t.Fatal(err)
		}
	}
	paths := []string{"app.txt", "left.txt", "held@1 #2 100%.txt"}
	write("held", paths[2])
	native("add", "-f", at(paths[2]))
	native("submit", "-d", "a name that P4 encodes")
	identity := nativeIdentityAt(t, p)
	write("kept", "kept.txt")
	want := workspaceFiles(t, p.root)
	for name, change := range map[string]func(){
		"edited": func() { write("changed", paths[:2]...) },
		"opened": func() {
			write("changed", paths[:2]...)
			native("edit", at(paths[0]))
			native("add", at(paths[1]))
		},
		"deleted": func() { _ = os.Remove(at(paths[0])) },
	} {
		t.Run(name, func(t *testing.T) {
			change()
			if err := p.ApplyArtifact(identity, paths); err != nil {
				t.Fatal(err)
			}
			if after := workspaceFiles(t, p.root); !maps.Equal(after, want) {
				t.Fatalf("files after the start: %q, want %q", after, want)
			}
			if changed, err := p.ChangedPaths(); err != nil || !slices.Equal(changed, []string{"kept.txt"}) {
				t.Fatal("changes after the start", changed, err)
			}
			if opened, err := p.p4JSON("opened"); err != nil || len(opened) != 0 {
				t.Fatal("left open", opened, err)
			}
		})
	}
}

// An earlier delivery takes back the borrowed workspace a developer edits: it
// restores the changed file and removes the added one.
func TestEarlierDeliveryReplacesTheBorrowedWorkspace(t *testing.T) {
	for _, name := range []string{"svn", "p4"} {
		t.Run(name, func(t *testing.T) {
			fixture, _ := nativeFixture(t, name)
			p := fixture.WithRecords()
			if err := os.WriteFile(filepath.Join(p.root, "app.txt"), []byte("source"), 0644); err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(p.Track([]string{"app.txt"}), p.CommitPaths("source", "HEAD", []string{"app.txt"})); err != nil {
				t.Fatal(err)
			}
			if _, err := p.PrepareEditing(true); err != nil {
				t.Fatal(err)
			}
			earlier := nativeIdentityAt(t, p)
			want := workspaceFiles(t, p.root)
			paths := []string{"added.txt", "app.txt"}
			for _, path := range paths {
				if err := os.WriteFile(filepath.Join(p.root, path), []byte("later delivery"), 0644); err != nil {
					t.Fatal(err)
				}
			}
			commit := func(message string) {
				t.Helper()
				if err := p.Track(paths); err != nil {
					t.Fatal(err)
				}
				if err := p.CommitPaths(message, "HEAD", paths); err != nil {
					t.Fatal(err)
				}
			}
			commit("later delivery")
			if err := p.ApplyArtifact(earlier, paths); err != nil {
				t.Fatal(err)
			}
			commit("earlier delivery")
			if after := workspaceFiles(t, p.root); !maps.Equal(after, want) {
				t.Fatalf("files of the earlier delivery: %q, want %q", after, want)
			}
		})
	}
}
