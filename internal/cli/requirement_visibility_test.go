package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestRequirementSVNIgnoredDraftExcluded(t *testing.T) {
	base := t.TempDir()
	repository, root := filepath.Join(base, "repository"), filepath.Join(base, "working")
	ignore := filepath.Join(base, "ignore")
	if err := os.WriteFile(ignore, []byte("ignored.md\nignored-directory\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, command := range [][]string{{"svnadmin", "create", repository}, {"svn", "checkout", "file:///" + filepath.ToSlash(repository), root}, {"svn", "propset", "svn:ignore", "-F", ignore, root}} {
		if output, err := exec.Command(command[0], command[1:]...).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s %v", command, output, err)
		}
	}
	files := []string{"controlled/kept.md", "draft.md", "ignored.md", "ignored-directory/inside.md", "drafts/visible.md", "drafts/nested/deep.md"}
	for _, file := range files {
		target := filepath.Join(root, filepath.FromSlash(file))
		if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte(cliStructuredRequirement(file)), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var output, diagnostics strings.Builder
	if code := Run("formal-gates", []string{"requirement", "show", "--root", root}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &output, Stderr: &diagnostics}); code != 0 {
		t.Fatalf("show %d: %s", code, &diagnostics)
	}
	choices := repliedMaterials(t, output.String())
	paths := make([]string, 0, len(choices))
	for _, choice := range choices {
		paths = append(paths, choice.Path)
	}
	if !slices.Equal(paths, []string{"controlled/kept.md", "draft.md", "drafts/nested/deep.md", "drafts/visible.md"}) {
		t.Fatal("SVN visible draft discovery differs from native ignore rules", paths)
	}
	output.Reset()
	diagnostics.Reset()
	if code := Run("formal-gates", []string{"workflow", "start", "--precheck", "--materials", "--root", root}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &output, Stderr: &diagnostics}); code != 0 {
		t.Fatalf("precheck materials %d: %s", code, &diagnostics)
	}
	choices = repliedMaterials(t, output.String())
	paths = paths[:0]
	for _, choice := range choices {
		paths = append(paths, choice.Path)
	}
	if !slices.Equal(paths, []string{"controlled/kept.md", "draft.md", "drafts/nested/deep.md", "drafts/visible.md"}) {
		t.Fatal("SVN precheck materials lost unversioned drafts or included ignored material", paths)
	}
}
