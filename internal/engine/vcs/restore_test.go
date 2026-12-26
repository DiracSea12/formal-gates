package vcs

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// Following the steps the user is given brings the project back to where the
// run started, on every version control system.
func TestRestoreStepsReturnTheProjectToItsStart(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"git", "svn", "p4"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var native *Provider
			var runner Runner
			if name == "git" {
				native, runner = gitMessageFixture(t), ExecRunner{}
			} else {
				native, runner = nativeFixture(t, name)
			}
			write := func(path, body string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(native.Root(), path), []byte(body), 0644); err != nil {
					t.Fatal(err)
				}
			}
			commit := func(paths ...string) string {
				t.Helper()
				if err := native.Track(paths); err != nil {
					t.Fatal(err)
				}
				if err := native.Commit("step", "HEAD"); err != nil {
					t.Fatal(err)
				}
				// Development keeps the project's files writable between commits.
				if _, err := native.WithRecords().PrepareEditing(true); err != nil {
					t.Fatal(err)
				}
				return nativeIdentityAt(t, native)
			}
			write("kept.txt", "original\n")
			write("draft.txt", "original\n")
			base := commit("draft.txt", "kept.txt")
			write("kept.txt", "first step\n")
			write("added.txt", "first step\n")
			commit("added.txt", "kept.txt")
			write("kept.txt", "second step\n")
			head := commit("kept.txt")
			write("draft.txt", "unfinished\n")
			write("new file.txt", "unfinished\n")
			pending, err := native.ChangedPaths()
			if want := []string{"draft.txt", "new file.txt"}; err != nil || !reflect.DeepEqual(pending, want) {
				t.Fatalf("pending = %q, %v", pending, err)
			}
			if steps, err := native.RestoreSteps(base, base, false); err != nil || len(steps) != 0 {
				t.Fatalf("nothing is left to restore: %q, %v", steps, err)
			}

			steps, err := native.RestoreSteps(base, head, true)
			if err != nil || len(steps) != 2 {
				t.Fatalf("steps = %q, %v", steps, err)
			}
			commands := regexp.MustCompile("`([^`]+)`")
			arguments := regexp.MustCompile(`"[^"]*"|\S+`)
			for _, step := range steps {
				_, instruction, _ := strings.Cut(step, "：")
				for _, command := range commands.FindAllStringSubmatch(instruction, -1) {
					var args []string
					for _, arg := range arguments.FindAllString(command[1], -1) {
						if arg == "<文件>" {
							args = append(args, pending...)
						} else {
							args = append(args, strings.Trim(arg, `"`))
						}
					}
					nativeCommand(t, runner, native.Root(), args[0], args[1:]...)
				}
				if name == "svn" && strings.Contains(step, "手动删除") {
					if err := os.Remove(filepath.Join(native.Root(), "new file.txt")); err != nil {
						t.Fatal(err)
					}
				}
			}

			for path, want := range map[string]string{"kept.txt": "original\n", "draft.txt": "original\n", "added.txt": "", "new file.txt": ""} {
				body, err := os.ReadFile(filepath.Join(native.Root(), path))
				if string(body) != want && strings.ReplaceAll(string(body), "\r\n", "\n") != want || want == "" && !os.IsNotExist(err) {
					t.Fatalf("%s = %q, %v", path, body, err)
				}
			}
			if left, err := native.ChangedPaths(); err != nil || len(left) != 0 {
				t.Fatalf("changes left after restoring: %q, %v", left, err)
			}
			if name == "svn" {
				nativeCommand(t, runner, native.Root(), "svn", "update")
			}
			changes, err := native.Changes(base, nativeIdentityAt(t, native))
			if err != nil || slices.ContainsFunc(changes, func(change Change) bool { return !change.Directory() }) {
				t.Fatalf("committed content differs from the start: %+v, %v", changes, err)
			}
			if name == "git" {
				nativeCommand(t, runner, native.Root(), "git", "stash", "pop")
				if again, err := native.ChangedPaths(); err != nil || !reflect.DeepEqual(again, pending) {
					t.Fatalf("stashed files do not come back: %q, %v", again, err)
				}
			}
		})
	}
}

// Windows users paste the steps into PowerShell, which reads an unquoted ,@ as
// its own syntax.
func TestRestoreStepsAreValidPowerShell(t *testing.T) {
	t.Parallel()
	powershell, err := exec.LookPath("powershell")
	if err != nil {
		t.Skip("PowerShell is not installed")
	}
	for _, name := range []string{"git", "svn", "p4"} {
		native := &Provider{name: name, handle: WorkspaceHandle{Client: "main"}}
		identity := func(revision int) string {
			return encodeNative(nativeIdentity{Provider: "p4", Repository: "server", Scope: "//main", Revision: revision})
		}
		steps, err := native.RestoreSteps(identity(1), identity(5), true)
		if err != nil {
			t.Fatal(err)
		}
		for _, command := range regexp.MustCompile("`([^`]+)`").FindAllStringSubmatch(strings.Join(steps, "\n"), -1) {
			line := strings.ReplaceAll(command[1], "<文件>", "app.go")
			parse := exec.Command(powershell, "-NoProfile", "-NonInteractive", "-Command", "$found = $null; [void][Management.Automation.Language.Parser]::ParseInput($env:RESTORE_COMMAND, [ref]$null, [ref]$found); $found | ForEach-Object ErrorId")
			parse.Env = append(os.Environ(), "RESTORE_COMMAND="+line)
			if found, err := parse.CombinedOutput(); err != nil || len(found) != 0 {
				t.Errorf("PowerShell rejects %s: %s %v", line, found, err)
			}
		}
	}
}
