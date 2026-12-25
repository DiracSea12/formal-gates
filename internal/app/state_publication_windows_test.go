//go:build windows

package app

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"formal-gates/internal/atomicfile"
	"formal-gates/internal/coordination"

	"golang.org/x/sys/windows"
)

func TestStateObserversReadOriginalRunDuringPublication(t *testing.T) {
	root := t.TempDir()
	transcript := filepath.Join(root, "owner.jsonl")
	writeTranscript(t, transcript, []string{intervalBaseLine})
	f := startIntervalRun(t, root, "publication-owner", transcript)
	path := filepath.Join(f.stateDir, "state.json")
	original, err := atomicfile.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	baseline, err := ReadRunRecord(path)
	if err != nil || baseline.RunID != f.runID {
		t.Fatalf("original run record = %+v, %v", baseline, err)
	}
	started := time.Now().UTC().Format(time.RFC3339Nano)
	observe := func(t *testing.T) {
		t.Run("run record", func(t *testing.T) {
			for observation := 0; observation < 2; observation++ {
				record, err := ReadRunRecord(path)
				if err != nil || record != baseline {
					t.Fatalf("published record changed original run = %+v, %v", record, err)
				}
			}
		})
		t.Run("peer interval", func(t *testing.T) {
			for observation := 0; observation < 2; observation++ {
				peers, err := scanOwnerPeers(root, "observer", transcript)
				if err != nil || len(peers) != 1 || peers[0].id != f.runID || peers[0].closed || !overlappingOwnerPeers(peers, started) {
					t.Fatalf("published peer interval = %+v, %v; want open original peer %s", peers, err, f.runID)
				}
			}
		})
	}
	t.Run("before publication", observe)

	tmp, err := os.CreateTemp(f.stateDir, ".published-state-*.tmp")
	if err != nil {
		t.Fatal(err)
	}
	tempName := tmp.Name()
	t.Cleanup(func() { os.Remove(tempName) })
	if _, err := tmp.Write(original); err != nil {
		tmp.Close()
		t.Fatal(err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		t.Fatal(err)
	}
	if err := tmp.Close(); err != nil {
		t.Fatal(err)
	}
	name, err := windows.UTF16PtrFromString(tempName)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := windows.CreateFile(name, windows.DELETE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	publisher := os.NewFile(uintptr(handle), tempName)
	t.Cleanup(func() { publisher.Close() })
	if err := atomicfile.Replace(tempName, path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.ReadFile(path); !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		t.Fatalf("reader without shared delete = %v, want sharing violation", err)
	}
	t.Run("open publication handle", observe)
	if err := publisher.Close(); err != nil {
		t.Fatal(err)
	}
	t.Run("after publication", observe)
	after, err := atomicfile.ReadFile(path)
	if err != nil || !bytes.Equal(original, after) {
		t.Fatalf("observers changed original run bytes = %q, %v", after, err)
	}
}

// A replacement can hide the state name from a concurrent open. Observers
// outside the write transaction see the run its writer leaves, not a missing
// run.
func TestStateObserversWaitForTheWriterOfAHiddenState(t *testing.T) {
	root := t.TempDir()
	transcript := filepath.Join(root, "owner.jsonl")
	writeTranscript(t, transcript, []string{intervalBaseLine})
	f := startIntervalRun(t, root, "hidden-owner", transcript)
	path := filepath.Join(f.stateDir, "state.json")
	observers := map[string]func() error{
		"native run discovery": func() error {
			states, err := nativeRunStates(root, "")
			if err == nil && states[f.runID].State == nil {
				return errors.New("discovery missed the run")
			}
			return err
		},
		"run enumeration": func() error {
			unfinished, _, err := RunIDs(root, false)
			if err == nil && !reflect.DeepEqual(unfinished, []string{f.runID}) {
				return errors.New("enumeration missed the run")
			}
			return err
		},
		"run record": func() error {
			_, err := ReadRunRecord(path)
			return err
		},
		"resource owners": func() error {
			owners := resourceOwners{paths: map[string]bool{}, refs: map[string]bool{}, gitRuns: map[string]bool{}, recorded: map[string]recordedResource{}}
			err := owners.read(root, true)
			if err == nil && !owners.paths[root] {
				return errors.New("inventory missed the active run")
			}
			return err
		},
	}
	for name, observe := range observers {
		t.Run(name, func(t *testing.T) {
			unlock, err := coordination.AcquirePath(filepath.Join(f.stateDir, "write.lock"), "engine state directory")
			if err != nil {
				t.Fatal(err)
			}
			hidden := path + ".hidden"
			if err := os.Rename(path, hidden); err != nil {
				unlock()
				t.Fatal(err)
			}
			observed := make(chan error, 1)
			go func() { observed <- observe() }()
			var early error
			waited := false
			select {
			case early = <-observed:
			case <-time.After(200 * time.Millisecond):
				waited = true
			}
			restoreErr := os.Rename(hidden, path)
			unlock()
			if restoreErr != nil {
				t.Fatal(restoreErr)
			}
			if !waited {
				t.Fatalf("observation during the writer's replacement = %v", early)
			}
			if err := <-observed; err != nil {
				t.Fatalf("observation after the writer left = %v", err)
			}
		})
	}
}
