//go:build windows

package app

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

func TestNativeClaimPublicationKeepsOpenObserverOnOriginalBytes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "native-request.json")
	original, replacement := []byte("reserved\n"), []byte("claimed\n")
	if err := writeFileAtomic(path, original, 0600); err != nil {
		t.Fatal(err)
	}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := windows.CreateFile(name, windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	observer := os.NewFile(uintptr(handle), path)
	defer observer.Close()
	if err := writeFileAtomic(path, replacement, 0600); err != nil {
		t.Fatal("claim publication", err)
	}
	if got, err := io.ReadAll(observer); err != nil || string(got) != string(original) {
		t.Fatalf("original observer = %q, %v", got, err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != string(replacement) {
		t.Fatalf("published claim = %q, %v", got, err)
	}
}

func TestNativeRequestReadersReadCompletePublication(t *testing.T) {
	directory := t.TempDir()
	source := filepath.Join(directory, "completed-request.json")
	path := filepath.Join(directory, "native-request.json")
	if err := os.WriteFile(source, []byte(`{"sentinel":"published","engine":{}}`), 0600); err != nil {
		t.Fatal(err)
	}
	name, err := windows.UTF16PtrFromString(source)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := windows.CreateFile(name, windows.DELETE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	publisher := os.NewFile(uintptr(handle), source)
	defer publisher.Close()
	if err := os.Rename(source, path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.ReadFile(path); !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		t.Fatalf("reader without shared delete = %v, want sharing violation", err)
	}
	request, err := readNativeRequest(directory)
	if err != nil || string(request.fields["sentinel"]) != `"published"` {
		t.Fatalf("did not read complete publication: %s %v", request.body, err)
	}
	if _, err := (&Application{root: directory, runID: "run"}).readNativeWorkerInvocation(directory); err == nil || err.Error() != "native worker requires its original material reference" {
		t.Fatalf("native invocation did not check published binding: %v", err)
	}
	if _, err := testDependencies().openNativeWorkerOwner(directory); err != nil {
		t.Fatal("message owner could not read complete publication", err)
	}
}
