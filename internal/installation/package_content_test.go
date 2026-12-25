package installation

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
)

// A checkout holds untracked, ignored and unpublished files that a release
// archive of the same commit lacks. Neither they nor undeclared scripts are
// package content.
func TestCheckoutAndArchiveHaveTheSamePackageEntries(t *testing.T) {
	t.Parallel()
	repository, checkout, archive := t.TempDir(), filepath.Join(t.TempDir(), "checkout"), t.TempDir()
	source := repoRootValidateTest(t)
	doc, err := loadPackageManifest(source)
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range append(doc.Parts, ".gitattributes", ".gitignore") {
		if part == "bin/" {
			continue
		}
		files, err := treeFiles(source, filepath.FromSlash(part))
		if err != nil {
			t.Fatal(err)
		}
		for _, file := range files {
			copyValidateTestFile(t, source, repository, file)
		}
	}
	undeclared := []string{"notes.md", "openspec/changes/draft/notes.md", "cmd/tool.py", "internal/helper.js"}
	for _, file := range undeclared {
		mustWriteValidateTest(t, filepath.Join(repository, filepath.FromSlash(file)), "tracked but undeclared\n")
	}
	git := func(root string, args ...string) []byte {
		t.Helper()
		command := exec.Command("git", append([]string{"-C", root, "-c", "user.name=fixture", "-c", "user.email=fixture@example.invalid", "-c", "commit.gpgsign=false"}, args...)...)
		var stderr bytes.Buffer
		command.Stderr = &stderr
		output, err := command.Output()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, stderr.String())
		}
		return output
	}
	git(repository, "init", "--quiet")
	git(repository, "add", "--force", "--all")
	git(repository, "commit", "--quiet", "--message", "package")
	git(filepath.Dir(checkout), "clone", "--quiet", repository, checkout)
	for _, file := range []string{".gates/engine/run/state.json", "local-notes.md", "internal/__pycache__/helper.txt"} {
		mustWriteValidateTest(t, filepath.Join(checkout, filepath.FromSlash(file)), "local file\n")
	}
	extractTar(t, git(repository, "archive", "--format=tar", "HEAD"), archive)
	if exists(filepath.Join(archive, "openspec", "changes", "draft")) {
		t.Fatal("the archive fixture kept a file the repository excludes from releases")
	}
	for _, root := range []string{checkout, archive} {
		mustWriteValidateTest(t, filepath.Join(root, "bin", NativeBinaryName()), "same program\n")
	}
	var receipts []PackageReceiptReport
	for _, root := range []string{checkout, archive} {
		receipt, err := PackageReceipt(root)
		if err != nil {
			t.Fatal(err)
		}
		for index := range receipt.Entries {
			receipt.Entries[index].RealPath = ""
		}
		receipts = append(receipts, receipt)
	}
	if !reflect.DeepEqual(receipts[0].Entries, receipts[1].Entries) || receipts[0].Digest != receipts[1].Digest {
		t.Fatalf("checkout and archive describe different packages: %d and %d entries", len(receipts[0].Entries), len(receipts[1].Entries))
	}
	paths := map[string]bool{}
	for _, entry := range receipts[0].Entries {
		paths[entry.Path] = true
	}
	for _, file := range undeclared {
		if paths[file] {
			t.Errorf("undeclared file entered the package: %s", file)
		}
	}
	for _, file := range []string{"SKILL.md", "gates/complexity-gate.md", "internal/installation/install.go", "internal/validate/codex_worker.js", "bin/" + NativeBinaryName()} {
		if !paths[file] {
			t.Errorf("declared file is missing from the package: %s", file)
		}
	}
}

func extractTar(t *testing.T, content []byte, root string) {
	t.Helper()
	reader := tar.NewReader(bytes.NewReader(content))
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		if header.Typeflag != tar.TypeReg {
			continue
		}
		path := filepath.Join(root, filepath.FromSlash(header.Name))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(reader)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, body, header.FileInfo().Mode().Perm()); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPackagePartsStayInsideThePackage(t *testing.T) {
	t.Parallel()
	for _, part := range []string{"../outside.md", "./SKILL.md", "/", "."} {
		root := copyPackageFixture(t)
		mutateFile(t, root, "formal-gates.manifest.json", `"SKILL.md",`, `"SKILL.md", "`+part+`",`)
		if _, err := PackageReceipt(root); err == nil {
			t.Errorf("part %q was accepted", part)
		}
	}
}
