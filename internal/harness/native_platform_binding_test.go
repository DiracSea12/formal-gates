package harness

import (
	"os"
	"path/filepath"
	"testing"

	"formal-gates/internal/host"
)

func TestNativePlatformBindingKeepsOriginalProviderAndFiles(t *testing.T) {
	for _, entry := range host.RegisteredAdapters() {
		provider := entry.HostDescriptor().InstallName
		t.Run(provider, func(t *testing.T) {
			implementation := registeredNativeImplementation(t, provider)
			path := filepath.Join(t.TempDir(), "native-entry")
			if err := os.WriteFile(path, []byte("original native bytes"), 0600); err != nil {
				t.Fatal(err)
			}
			proof, err := fileProofOf(path)
			if err != nil {
				t.Fatal(err)
			}
			binding := map[string]any{"provider": provider, "files": map[string]any{path: proof}}
			for range 2 {
				if err := implementation.validateBinding(binding); err != nil {
					t.Fatal("original provider/file proof was rejected", err)
				}
			}
			foreign := map[string]any{"provider": provider + ":foreign", "files": binding["files"]}
			if err := implementation.validateBinding(foreign); err == nil || err.Error() != "HOST_BINDING: provider differs" {
				t.Fatal("another provider supplied the original binding", err)
			}
			if err := os.WriteFile(path, []byte("different native bytes"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := implementation.validateBinding(binding); err == nil || err.Error() != "HOST_CHANGED: bound native executable/script changed: "+path {
				t.Fatal("changed native file retained its original proof", err)
			}
		})
	}
}
