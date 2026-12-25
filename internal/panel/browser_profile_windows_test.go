//go:build windows

package panel

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestBrowserProfileRemovalWaitsForCachedFileRelease(t *testing.T) {
	profile := t.TempDir()
	path, err := windows.UTF16PtrFromString(filepath.Join(profile, "cache"))
	if err != nil {
		t.Fatal(err)
	}
	file, err := windows.CreateFile(path, windows.GENERIC_READ|windows.GENERIC_WRITE, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.CREATE_ALWAYS, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	released := make(chan struct{})
	go func() {
		time.Sleep(100 * time.Millisecond)
		windows.CloseHandle(file)
		close(released)
	}()
	err = removeBrowserProfile(profile)
	<-released
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(profile); !os.IsNotExist(err) {
		t.Fatalf("browser profile remains after file release: %v", err)
	}
}

func TestBrowserProfileRemovalReportsPersistentLock(t *testing.T) {
	profile := t.TempDir()
	cache := filepath.Join(profile, "cache")
	path, err := windows.UTF16PtrFromString(cache)
	if err != nil {
		t.Fatal(err)
	}
	file, err := windows.CreateFile(path, windows.GENERIC_READ|windows.GENERIC_WRITE, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.CREATE_ALWAYS, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(file)
	err = removeBrowserProfile(profile)
	var pathError *os.PathError
	if !errors.Is(err, windows.ERROR_SHARING_VIOLATION) || !errors.As(err, &pathError) || pathError.Path != cache {
		t.Fatalf("persistent cache lock lost its original error: %v", err)
	}
}
