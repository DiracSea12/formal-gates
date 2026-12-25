package atomicfile

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestPublishWritesCompleteFileWithRequestedMode(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "制品.json")
	for _, body := range [][]byte{[]byte("original\n"), []byte("replacement\n")} {
		if err := Publish(path, body, 0o640, false); err != nil {
			t.Fatal(err)
		}
		if got, err := ReadFile(path); err != nil || !bytes.Equal(got, body) {
			t.Fatalf("published bytes = %q, %v; want %q", got, err, body)
		}
		if err := Publish(path, []byte("unwanted replacement"), 0o640, true); !os.IsExist(err) {
			t.Fatalf("exclusive publication error = %v; want existing destination", err)
		}
		if got, err := ReadFile(path); err != nil || !bytes.Equal(got, body) {
			t.Fatalf("exclusive publication changed bytes = %q, %v", got, err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS != "windows" && info.Mode().Perm() != 0o640 {
			t.Fatalf("published permissions = %o; want 640", info.Mode().Perm())
		}
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 1 || entries[0].Name() != filepath.Base(path) {
		t.Fatalf("publication left temporary entries = %v, %v", entries, err)
	}
}

func TestPublishFailurePreservesDestination(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "destination")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(path, "original.txt")
	if err := os.WriteFile(marker, []byte("original bytes\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Publish(path, []byte("replacement bytes\n"), 0o600, false); err == nil {
		t.Fatal("publication replaced a nonempty directory")
	}
	if got, err := ReadFile(marker); err != nil || string(got) != "original bytes\n" {
		t.Fatalf("failed publication changed destination bytes = %q, %v", got, err)
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 1 || entries[0].Name() != filepath.Base(path) {
		t.Fatalf("failed publication left temporary entries = %v, %v", entries, err)
	}
}
