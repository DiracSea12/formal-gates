package testkit

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
)

func TestBuildBinarySharesCompilationAndIsolatesCopies(t *testing.T) {
	root := t.TempDir()
	t.Setenv(buildDirectoryEnvironment, filepath.Join(root, "builds"))
	source := filepath.Join(root, "main.go")
	if err := os.WriteFile(source, []byte("package main\nfunc main(){println(\"fixture\")}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var workers sync.WaitGroup
	for i := 0; i < 4; i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			binary := filepath.Join(t.TempDir(), "fixture.exe")
			BuildBinary(t, root, source, binary)
			output, err := exec.Command(binary).CombinedOutput()
			if err != nil || !bytes.Contains(output, []byte("fixture")) {
				t.Errorf("private command: %v %s", err, output)
			}
			if err := os.WriteFile(binary, []byte("private replacement"), 0700); err != nil {
				t.Error(err)
			}
		}()
	}
	workers.Wait()
	entries, err := filepath.Glob(filepath.Join(root, "builds", "*", "fixture.exe"))
	if err != nil || len(entries) != 1 {
		t.Fatalf("shared builds: %v %v", entries, err)
	}
	output, err := exec.Command(entries[0]).CombinedOutput()
	if err != nil || !bytes.Contains(output, []byte("fixture")) {
		t.Fatalf("private replacement changed shared build: %v %s", err, output)
	}
}
