package prompts

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/settings"
)

var packageRoot = filepath.Join("..", "..")

func writeGate(t *testing.T, dir, id, content string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, id+".md")
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestGateCatalogLayerPrecedenceAndExactSource(t *testing.T) {
	project, home := t.TempDir(), t.TempDir()
	user, local := settings.GateDirs(project, home)
	writeGate(t, user, "complexity-gate", "user content")
	content := "---\r\n简介: 项目规则\r\n---\r\n# Project gate\r\n"
	path := writeGate(t, local, "complexity-gate", content)
	writeGate(t, user, "user-example", "user only")
	writeGate(t, local, "project-example", "project only")
	sources := map[string][]byte{}
	catalog, err := LoadGateCatalog(packageRoot, project, home, func(layer, path string, data []byte) {
		sources[layer+":"+filepath.Base(path)] = append([]byte(nil), data...)
	})
	if err != nil {
		t.Fatal(err)
	}
	gate, ok := catalog.Gate("complexity-gate")
	if !ok || gate.Layer != ProjectLayer || gate.Path != path || !reflect.DeepEqual(gate.Layers, []string{PackageLayer, UserLayer, ProjectLayer}) || gate.Content != strings.TrimSpace(content) || gate.Description != "项目规则" {
		t.Fatalf("effective gate = %+v", gate)
	}
	if string(sources[ProjectLayer+":complexity-gate.md"]) != content || string(sources[UserLayer+":complexity-gate.md"]) != "user content" {
		t.Fatalf("source bytes = %q", sources)
	}
	for _, id := range []string{"user-example", "project-example"} {
		if _, ok := catalog.Gate(id); !ok {
			t.Fatalf("missing %s", id)
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	catalog, err = LoadGateCatalog(packageRoot, project, home, nil)
	if err != nil {
		t.Fatal(err)
	}
	gate, _ = catalog.Gate("complexity-gate")
	if gate.Layer != UserLayer || gate.Content != "user content" {
		t.Fatalf("fallback = %+v", gate)
	}
	if err := os.Remove(filepath.Join(user, "complexity-gate.md")); err != nil {
		t.Fatal(err)
	}
	catalog, err = LoadGateCatalog(packageRoot, project, home, nil)
	if err != nil {
		t.Fatal(err)
	}
	gate, _ = catalog.Gate("complexity-gate")
	if gate.Layer != PackageLayer || gate.Content == "" {
		t.Fatalf("package fallback = %+v", gate)
	}
}

func TestGateCatalogReadsOnlyGateSources(t *testing.T) {
	root, project, home := t.TempDir(), t.TempDir(), t.TempDir()
	writeGate(t, filepath.Join(root, "gates"), "quality", "Package quality rules")
	_, local := settings.GateDirs(project, home)
	writeGate(t, local, "quality", "Project quality rules")
	catalog, err := LoadGateCatalog(root, project, home, nil)
	if err != nil {
		t.Fatal(err)
	}
	gate, ok := catalog.Gate("quality")
	if !ok || gate.Layer != ProjectLayer || gate.Content != "Project quality rules" {
		t.Fatalf("effective gate = %+v", gate)
	}
	if routes, err := PackageRouteCandidates(root); err != nil || !reflect.DeepEqual(routes, []string{"quality"}) {
		t.Fatalf("package routes = %v, error = %v", routes, err)
	}
	if _, err := LoadPromptCatalog(root); err == nil || !strings.Contains(err.Error(), "reviewer base") {
		t.Fatalf("full package prompt validation did not check the missing reviewer contract: %v", err)
	}
}

func TestGateCatalogReportsInvalidLayerSource(t *testing.T) {
	for _, layer := range []string{UserLayer, ProjectLayer} {
		for _, invalid := range []struct{ id, body string }{
			{"broken", string([]byte{0xff})},
			{"empty", "  "},
			{"bad_name", "content"},
			{"blackbox", "content"},
			{"bad-yaml", "---\ndescription: [invalid\n---\ntext"},
		} {
			t.Run(layer+"/"+invalid.id, func(t *testing.T) {
				project, home := t.TempDir(), t.TempDir()
				user, local := settings.GateDirs(project, home)
				dir := map[string]string{UserLayer: user, ProjectLayer: local}[layer]
				writeGate(t, dir, invalid.id, invalid.body)
				_, err := LoadGateCatalog(packageRoot, project, home, nil)
				if err == nil || !strings.Contains(err.Error(), layer+" gates "+dir) || !strings.Contains(err.Error(), invalid.id) {
					t.Fatalf("error = %v", err)
				}
			})
		}
	}
}
