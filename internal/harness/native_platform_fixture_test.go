package harness

import (
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"formal-gates/internal/host"
)

// RegisterExecutionPeer adds only a native protocol adapter. The peer uses the
// existing session-event codec and public execution/application boundaries.
func RegisterExecutionPeer(readCall func(map[string]json.RawMessage, *host.CallSource) (host.Call, error)) error {
	const provider = "local-execution-peer"
	original, err := host.Lookup(host.DeepSeek)
	if err != nil {
		return err
	}
	children := *original.Children
	children.DecodeInvocation = func(raw json.RawMessage) (host.Invocation, error) {
		var handle struct {
			Worker, Issuer, Epoch, ThreadLog, UsageLog string
		}
		if err := json.Unmarshal(raw, &handle); err != nil {
			return host.Invocation{}, err
		}
		if handle.Worker == "" || handle.Issuer == "" || handle.Epoch == "" || handle.ThreadLog == "" {
			return host.Invocation{}, fmt.Errorf("native peer requires its original worker, issuer, epoch and thread log")
		}
		return host.Invocation{Provider: provider, Session: handle.Worker, Parent: handle.Issuer, RunID: handle.Epoch,
			Transcript: handle.ThreadLog, UsageTranscript: handle.UsageLog}, nil
	}
	children.StopTargetActive = func(ref host.Invocation) (bool, error) {
		_, turn, err := ref.Observe()
		return turn.State == "running", err
	}
	children.StopRetryTarget = func(ref host.Invocation, target string) bool {
		return ref.Provider == provider && ref.Session == target && ref.RunID != ""
	}
	descriptor := &host.Descriptor{ID: provider, InstallName: provider, Installable: true, Configuration: []host.ConfigField{host.ExecutableConfig(provider+"Executable", "")}, Children: &children, ReadUsage: original.ReadUsage,
		ReadCall: func(metadata host.CallMetadata, source *host.CallSource) (host.Call, error) {
			return readCall(metadata.Fields, source)
		},
	}
	return registerNativePlatform(descriptor, nativeImplementation{
		nativePaths: nativePaths{provider: provider, program: func(map[string]string) (nativeFound, error) {
			path, err := os.Executable()
			return nativeFound{provider + "Executable": {path, "bundle"}}, err
		}},
		observeChild: dshChildObservation,
	})
}

// EndNativeFixtureJob stops a job that still runs and waits for its supervisor,
// which writes the exit into the run's directory before it ends.
func EndNativeFixtureJob(t *testing.T, directory string) {
	t.Helper()
	if !NativeJobAlive(directory) {
		return
	}
	if err := StopNativeJob(directory); err != nil {
		t.Logf("stop native fixture job: %v", err)
	}
	for deadline := time.Now().Add(time.Minute); !NativeJobStopped(directory); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Error("the native fixture job did not end")
			return
		}
	}
}
