package lifecycle

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/host"
)

func TestHistoricalLifecycleReadsMatchingEvents(t *testing.T) {
	root := t.TempDir()
	binding := bindingRecord{RunID: "historical_run", DispatchID: "dispatch", Provider: host.Codex, Identity: "child"}
	writeHistoricalFixture(t, bindingPath(root, binding.RunID, binding.DispatchID), binding)
	start := runEventPath(root, binding.RunID, binding.DispatchID, eventStart)
	stop := runEventPath(root, binding.RunID, binding.DispatchID, eventStop)
	writeHistoricalFixture(t, start, eventRecord{Provider: binding.Provider, Event: eventStart, Identity: binding.Identity})
	result, err := VerifyHistoricalDispatch(root, binding.RunID, binding.DispatchID)
	if err != nil || result.Outcome != Rejected || !result.StartObserved || result.StopObserved || result.Diagnostic != "missing matching stop event" {
		t.Fatal(result, err)
	}
	writeHistoricalFixture(t, stop, eventRecord{Provider: binding.Provider, Event: eventStop, Identity: "other"})
	if _, err := VerifyHistoricalDispatch(root, binding.RunID, binding.DispatchID); err == nil || !strings.Contains(err.Error(), "inconsistent") {
		t.Fatal("different identity accepted", err)
	}
	writeHistoricalFixture(t, stop, eventRecord{Provider: binding.Provider, Event: eventStop, Identity: binding.Identity})
	result, err = VerifyHistoricalDispatch(root, binding.RunID, binding.DispatchID)
	if err != nil || result.Outcome != Verified || !result.StartObserved || !result.StopObserved || result.Provider != binding.Provider || result.Identity != binding.Identity {
		t.Fatal(result, err)
	}
}

func TestHistoricalLifecyclePreservesUnavailableProviders(t *testing.T) {
	for _, descriptor := range host.All() {
		if descriptor.LifecycleRequired {
			continue
		}
		t.Run(descriptor.ID, func(t *testing.T) {
			root := t.TempDir()
			binding := bindingRecord{RunID: "run", DispatchID: "dispatch", Provider: descriptor.ID, Identity: "child"}
			writeHistoricalFixture(t, bindingPath(root, binding.RunID, binding.DispatchID), binding)
			result, err := VerifyHistoricalDispatch(root, binding.RunID, binding.DispatchID)
			if err != nil || result.Outcome != Unavailable || result.StartObserved || result.StopObserved || result.Provider != binding.Provider || result.Identity != binding.Identity {
				t.Fatal(result, err)
			}
		})
	}
}

func writeHistoricalFixture(t *testing.T, path string, record any) {
	t.Helper()
	body, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0600); err != nil {
		t.Fatal(err)
	}
}
