package prompts

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/settings"
)

func TestGateCatalogRejectsMergeIdentifierInEveryLayer(t *testing.T) {
	for _, layer := range []string{PackageLayer, UserLayer, ProjectLayer} {
		t.Run(layer, func(t *testing.T) {
			project, home, packaged := t.TempDir(), t.TempDir(), packageRoot
			userDir, projectDir := settings.GateDirs(project, home)
			dir := map[string]string{UserLayer: userDir, ProjectLayer: projectDir}[layer]
			if layer == PackageLayer {
				packaged = t.TempDir()
				if err := os.MkdirAll(filepath.Join(packaged, "prompts"), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.CopyFS(filepath.Join(packaged, "prompts"), os.DirFS(filepath.Join(packageRoot, "prompts"))); err != nil {
					t.Fatal(err)
				}
				dir = filepath.Join(packaged, "gates")
			}
			path := writeGate(t, dir, "merge", "# Reserved merge\n")
			_, err := LoadGateCatalog(packaged, project, home, nil)
			if err == nil || !strings.Contains(err.Error(), layer+" gates "+filepath.Dir(path)) || !strings.Contains(err.Error(), `"merge" is reserved`) {
				t.Fatalf("reserved file diagnostic = %v", err)
			}
		})
	}
}
