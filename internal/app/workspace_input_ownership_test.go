package app

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
)

// The native package graph must map files back to their own workspace even
// when the runtime reports a canonical spelling of the temporary directory.
func TestNativeTestOwnershipUsesWorkspaceDirectoryIdentity(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	files := map[string]string{
		"go.mod":      "module workspace\n\ngo 1.22\n",
		"app.go":      "package app\nfunc Valid(s string) bool { return s != \"\" }\n",
		"app_test.go": "package app\nimport \"testing\"\nfunc TestValid(t *testing.T) { if !Valid(\"ok\") { t.Fatal(\"valid\") } }\n",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	command := exec.Command("go", "list", "-buildvcs=false", "-test", "-json", "./...")
	command.Dir = root
	command.Env = append(os.Environ(), "GOPROXY=off", "GOSUMDB=off", "GOTOOLCHAIN=local")
	graph, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("actual package graph: %v %s", err, graph)
	}
	t.Logf("workspace root=%s actual graph=%s", root, graph)
	owned, err := workspaceInputOwnership(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("observed ownership=%v", owned)
	if !owned["app_test.go"] || owned["app.go"] || len(owned) != 2 {
		t.Fatalf("native graph did not prove exact relative test ownership: %v", owned)
	}
}

func TestProductionEmbedOverridesTestOwnership(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for path, body := range map[string]string{
		"go.mod":      "module embedded\n\ngo 1.22\n",
		"app.go":      "package app\nimport _ \"embed\"\n//go:embed old_test.go\nvar content string\n",
		"old_test.go": "package app\nimport \"testing\"\nfunc TestOld(t *testing.T) {}\n",
	} {
		if err := os.WriteFile(filepath.Join(root, path), []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	inputs, err := workspaceInputOwnership(root)
	if err != nil {
		t.Fatal(err)
	}
	if test, known := inputs["old_test.go"]; !known || test {
		t.Fatalf("embedded production input classified as test: %v", inputs)
	}
}

// Compiler-resolved package and external-test embed inputs stay test-owned;
// an input also embedded by production must remain in the production view.
func TestInputOwnershipIncludesEmbeddedTestInputs(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	files := map[string]string{
		"go.mod":                "module embedded\n\ngo 1.22\n",
		"app.go":                "package app\nimport _ \"embed\"\n//go:embed testdata/shared.txt\nvar Shared string\n",
		"app_test.go":           "package app\nimport (\"testing\"; _ \"embed\")\n//go:embed testdata/internal.txt\nvar inputs string\n//go:embed testdata/shared.txt\nvar shared string\nfunc TestInputs(t *testing.T) {if inputs != \"internal\" || shared != Shared {t.Fatal(inputs, shared)}}\n",
		"external_test.go":      "package app_test\nimport (\"testing\"; _ \"embed\"; app \"embedded\")\n//go:embed testdata/external.txt\nvar inputs string\n//go:embed testdata/shared.txt\nvar shared string\nfunc TestExternalInputs(t *testing.T) {if inputs != \"external\" || shared != app.Shared {t.Fatal(inputs, shared)}}\n",
		"testdata/internal.txt": "internal",
		"testdata/external.txt": "external",
		"testdata/shared.txt":   "shared",
	}
	for path, body := range files {
		absolute := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(absolute), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(absolute, []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	command := exec.Command("go", "test", "-buildvcs=false", "-timeout=0", "./...")
	command.Dir = root
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("compiler rejected embed inputs: %v %s", err, out)
	}
	want := map[string]bool{"app.go": false, "app_test.go": true, "external_test.go": true, "testdata/internal.txt": true, "testdata/external.txt": true, "testdata/shared.txt": false}
	check := func(t *testing.T, path string) {
		t.Helper()
		got, err := workspaceInputOwnership(path)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("native input ownership at %s: %v %v; want %v", path, got, err, want)
		}
		if _, known := got["go.mod"]; known {
			t.Fatal("unknown build input gained test ownership")
		}
		t.Logf("native compiler inputs at %s: %v", path, got)
	}
	t.Run("workspace", func(t *testing.T) { check(t, root) })
	t.Run("directory-alias", func(t *testing.T) {
		alias := filepath.Join(t.TempDir(), "workspace")
		if err := os.Symlink(root, alias); err != nil {
			if os.PathSeparator == '\\' && errors.Is(err, syscall.Errno(1314)) {
				t.Skipf("directory symlink creation requires an unavailable privilege: %v", err)
			}
			t.Fatal(err)
		}
		check(t, alias)
	})
}

func TestOwnershipCapabilityAndQueryFailuresRemainDistinct(t *testing.T) {
	t.Parallel()
	failure := errors.New("ownership query failed")
	for _, scenario := range []struct {
		name, configuration, graph      string
		configurationError, graphError  error
		unavailable, wantError, queried bool
	}{
		{name: "no-module", configuration: fmt.Sprintf(`{"GOMOD":%q,"GOWORK":""}`, os.DevNull), unavailable: true},
		{name: "missing-tool", configurationError: exec.ErrNotFound, unavailable: true},
		{name: "empty-module-graph", configuration: `{"GOMOD":"/project/go.mod","GOWORK":""}`, queried: true},
		{name: "gopath", configuration: `{"GOMOD":"","GOWORK":""}`, queried: true},
		{name: "workspace", configuration: fmt.Sprintf(`{"GOMOD":%q,"GOWORK":"/project/go.work"}`, os.DevNull), queried: true},
		{name: "configuration-failure", configurationError: failure, wantError: true},
		{name: "configuration-json", configuration: `{`, wantError: true},
		{name: "query-failure", configuration: `{"GOMOD":"/project/go.mod"}`, graphError: failure, wantError: true, queried: true},
		{name: "graph-json", configuration: `{"GOMOD":"/project/go.mod"}`, graph: `{`, wantError: true, queried: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module capability\n\ngo 1.22\n"), 0600); err != nil {
				t.Fatal(err)
			}
			queried := false
			runner := func(dir, command string, args ...string) (string, error) {
				if dir != root || command != "go" {
					t.Fatalf("unexpected ownership input: %s %s %v", dir, command, args)
				}
				switch strings.Join(args, " ") {
				case "env -json GOMOD GOWORK":
					return scenario.configuration, scenario.configurationError
				case "list -buildvcs=false -test -json ./...":
					queried = true
					return scenario.graph, scenario.graphError
				default:
					t.Fatalf("unexpected ownership method: %v", args)
					return "", nil
				}
			}
			got, err := goInputOwnership(root, runner)
			if (err != nil) != scenario.wantError || queried != scenario.queried || !scenario.wantError && (got == nil) != scenario.unavailable {
				t.Fatalf("ownership outcome=%v err=%v queried=%v", got, err, queried)
			}
			if scenario.configurationError == failure || scenario.graphError == failure {
				if !errors.Is(err, failure) {
					t.Fatal("underlying failure identity lost")
				}
			}
		})
	}
}

func TestInputOwnershipWithoutGoConfigurationDoesNotCallGo(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "app.py"), []byte("def valid(value): return bool(value)\n"), 0600); err != nil {
		t.Fatal(err)
	}
	runner := func(dir, command string, args ...string) (string, error) {
		t.Fatalf("non-Go project invoked %s %v", command, args)
		return "", nil
	}
	owned, err := goInputOwnership(root, runner)
	if err != nil || owned != nil {
		t.Fatalf("non-Go capability became a graph: %v %v", owned, err)
	}
}

func TestGoOwnershipUsesAncestorConfigurationAndExplicitReference(t *testing.T) {
	for _, variant := range []string{"ancestor-module", "explicit-gopath"} {
		t.Run(variant, func(t *testing.T) {
			parent := t.TempDir()
			root := filepath.Join(parent, "package")
			if err := os.Mkdir(root, 0700); err != nil {
				t.Fatal(err)
			}
			if variant == "ancestor-module" {
				if err := os.WriteFile(filepath.Join(parent, "go.mod"), []byte("module ancestor\n\ngo 1.22\n"), 0600); err != nil {
					t.Fatal(err)
				}
			} else {
				t.Setenv("GO111MODULE", "off")
				t.Setenv("GOWORK", "off")
			}
			for file, body := range map[string]string{"app.go": "package app\nfunc Valid()bool{return true}\n", "check_test.go": "package app\nimport \"testing\"\nfunc TestValid(t *testing.T){if !Valid(){t.Fatal(\"invalid\")}}\n"} {
				if err := os.WriteFile(filepath.Join(root, file), []byte(body), 0600); err != nil {
					t.Fatal(err)
				}
			}
			owned, err := workspaceInputOwnership(root, "check_test.go::TestValid")
			if err != nil || !owned["check_test.go"] || owned["app.go"] {
				t.Fatalf("explicit native Go ownership lost: %v %v", owned, err)
			}
		})
	}
}
