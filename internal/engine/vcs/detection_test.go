package vcs

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSelectRecognizesTheWorkingCopyRootedAtTheProject(t *testing.T) {
	// A Perforce client may exist on the machine; it is not rooted here.
	t.Setenv("P4PORT", "127.0.0.1:1")
	for _, test := range []struct {
		name          string
		markers       []string
		file          bool
		named, want   string
		errorContains string
	}{
		{name: "git", markers: []string{".git"}, want: "git"},
		{name: "linked git worktree", markers: []string{".git"}, file: true, want: "git"},
		{name: "svn", markers: []string{".svn"}, want: "svn"},
		{name: "both need a decision", markers: []string{".git", ".svn"}, errorContains: "git, svn"},
		{name: "the named one stands", markers: []string{".git", ".svn"}, named: "SVN", want: "svn"},
		{name: "none", errorContains: "cannot tell which version control"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			for _, marker := range test.markers {
				path := filepath.Join(root, marker)
				var err error
				if test.file {
					err = os.WriteFile(path, []byte("gitdir: elsewhere\n"), 0600)
				} else {
					err = os.Mkdir(path, 0700)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			got, err := Select(root, test.named, nil)
			if test.errorContains != "" {
				if err == nil || !strings.Contains(err.Error(), test.errorContains) {
					t.Fatalf("Select = %q, %v; want an error with %q", got, err, test.errorContains)
				}
			} else if err != nil || got != test.want {
				t.Fatalf("Select = %q, %v; want %q", got, err, test.want)
			}
		})
	}
}

func TestDetectRecognizesTheCurrentPerforceClient(t *testing.T) {
	p, runner := p4Fixture(t)
	if name, err := Detect(p.Root(), runner); err != nil || name != "p4" {
		t.Fatalf("client root = %q, %v", name, err)
	}
	if name, err := Detect(t.TempDir(), runner); err != nil || name != "" {
		t.Fatalf("directory outside the client = %q, %v", name, err)
	}
}
