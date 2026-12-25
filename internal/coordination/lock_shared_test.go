package coordination

import (
	"path/filepath"
	"testing"
	"time"
)

type acquiredPath struct {
	release func()
	err     error
}

func acquirePathAsync(path string, acquire func(string, string) (func(), error)) <-chan acquiredPath {
	result := make(chan acquiredPath, 1)
	go func() {
		release, err := acquire(path, "shared lock test")
		result <- acquiredPath{release, err}
	}()
	return result
}

func awaitPathAcquisition(t *testing.T, result <-chan acquiredPath) func() {
	t.Helper()
	select {
	case acquired := <-result:
		if acquired.err != nil {
			t.Fatal(acquired.err)
		}
		return acquired.release
	case <-time.After(5 * time.Second):
		go func() {
			if acquired := <-result; acquired.release != nil {
				acquired.release()
			}
		}()
		t.Fatal("path acquisition did not resume")
		return nil
	}
}

func assertPathAcquisitionBlocked(t *testing.T, result <-chan acquiredPath) {
	t.Helper()
	select {
	case acquired := <-result:
		if acquired.release != nil {
			acquired.release()
		}
		t.Fatalf("conflicting lock did not wait: %v", acquired.err)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestSharedPathReadersOverlapAndWriterWaitsForAll(t *testing.T) {
	path := filepath.Join(t.TempDir(), "source.lock")
	first, err := AcquirePathSharedWaiting(path, "first reader")
	if err != nil {
		t.Fatal(err)
	}
	defer first()
	secondResult := acquirePathAsync(path, AcquirePathSharedWaiting)
	second := awaitPathAcquisition(t, secondResult)
	defer second()
	writer := acquirePathAsync(path, AcquirePathWaiting)
	assertPathAcquisitionBlocked(t, writer)
	first()
	assertPathAcquisitionBlocked(t, writer)
	second()
	awaitPathAcquisition(t, writer)()
}

func TestSharedPathReaderWaitsForWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "source.lock")
	writer, err := AcquirePath(path, "writer")
	if err != nil {
		t.Fatal(err)
	}
	defer writer()
	reader := acquirePathAsync(path, AcquirePathSharedWaiting)
	assertPathAcquisitionBlocked(t, reader)
	writer()
	awaitPathAcquisition(t, reader)()
}

func TestSharedPathOwnerExitReleasesWriter(t *testing.T) {
	dir := t.TempDir()
	path, ready, release := filepath.Join(dir, "source.lock"), filepath.Join(dir, "ready"), filepath.Join(dir, "release")
	command := startHolderProcess(t, path, ready, release, "COORDINATION_SHARED_HOLDER=1")
	t.Cleanup(func() { _ = command.Process.Kill() })
	waitUntilExists(t, ready)
	reader := awaitPathAcquisition(t, acquirePathAsync(path, AcquirePathSharedWaiting))
	reader()
	writer := acquirePathAsync(path, AcquirePathWaiting)
	assertPathAcquisitionBlocked(t, writer)
	if err := command.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := command.Wait(); err == nil {
		t.Fatal("killed lock owner exited successfully")
	}
	awaitPathAcquisition(t, writer)()
}
