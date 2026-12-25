package harness

import (
	"formal-gates/internal/host"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNativeJobRejectsUnimplementedOptionsBeforeStartingHost(t *testing.T) {
	for _, adapter := range host.RegisteredAdapters() {
		provider := adapter.HostDescriptor().InstallName
		if _, err := nativeImplementationFor(provider); err != nil {
			continue
		}
		for _, identity := range []string{"", "original-session"} {
			t.Run(provider+identity, func(t *testing.T) {
				directory := t.TempDir()
				if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), map[string]any{"provider": provider, "options": map[string]string{"unadvertised": "value"}, "identity": identity}); err != nil {
					t.Fatal(err)
				}
				if _, err := runNativeJob(directory, ExecutionServices{}); err == nil || !strings.Contains(err.Error(), "NATIVE_OPTIONS_UNAVAILABLE") && !strings.Contains(err.Error(), "unadvertised") {
					t.Fatal("unsupported native options were discarded", err)
				}
				if _, err := os.Stat(filepath.Join(directory, "identity.json")); !os.IsNotExist(err) {
					t.Fatal("rejected options started a host")
				}
			})
		}
	}
}
