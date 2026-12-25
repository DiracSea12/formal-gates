package installation

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
)

func TestWorkBuddyProjectInstallationAndRemovalKeepNativeInstructions(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	source, project, home := copyPackageFixture(t), t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CODEBUDDY_CONFIG_DIR", "")
	t.Setenv("WORKBUDDY_CONFIG_DIR", "")
	registry := filepath.Join(home, "registry.json")
	report, err := Install(InstallOptions{Source: source, Host: "workbuddy", Scope: "project", Project: project, RegistryPath: registry, BinaryTarget: filepath.Join(home, "bin", NativeBinaryName()), Force: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Targets) != 1 || report.Targets[0].TargetPath != filepath.ToSlash(filepath.Join(project, ".codebuddy", "skills", "formal-gates")) || report.Targets[0].HookConfig != "" {
		t.Fatalf("native install target=%+v", report.Targets)
	}
	control := filepath.Join(project, ".mcp.json")
	if report.Targets[0].ControlConfig != filepath.ToSlash(control) {
		t.Fatalf("native CLI project control = %q", report.Targets[0].ControlConfig)
	}
	raw, err := os.ReadFile(filepath.Join(project, "CODEBUDDY.md"))
	if err != nil || !strings.Contains(string(raw), "<formal-gates:host-instructions:start>") {
		t.Fatalf("native instruction content=%q err=%v", raw, err)
	}
	if _, err := os.Stat(filepath.Join(report.Targets[0].TargetPath, "SKILL.md")); err != nil {
		t.Fatal(err)
	}
	if _, err := Uninstall(UninstallOptions{Host: "workbuddy", Scope: "project", Project: project, RegistryPath: registry}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(report.Targets[0].TargetPath); !os.IsNotExist(err) {
		t.Fatal("removed native skill target retained")
	}
	if _, err := os.Stat(control); !os.IsNotExist(err) {
		t.Fatalf("created project control remained after uninstall: %v", err)
	}
}

func TestWorkBuddyGlobalControlSharesInstallationAndRollsBack(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	source, home := copyPackageFixture(t), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CODEBUDDY_CONFIG_DIR", "")
	t.Setenv("WORKBUDDY_CONFIG_DIR", "")
	registry := filepath.Join(home, "registry.json")
	options := InstallOptions{Source: source, Host: "workbuddy", Scope: "global", RegistryPath: registry, BinaryTarget: filepath.Join(home, "bin", NativeBinaryName()), Force: true}
	desktop := filepath.Join(home, ".workbuddy", "mcp.json")
	legacy := filepath.Join(home, ".codebuddy", "mcp.json")
	preferred := filepath.Join(home, ".codebuddy", ".mcp.json")
	original := []byte("{\n  \"mcpServers\":{\"other\":{\"command\":\"keep\"}},\"disabledMcpServers\":[\"other\"]\n}\n")
	conflict := []byte(`{"mcpServers":{"formal-gates":{"command":"someone-else"}}}`)
	write := func(path string, content []byte) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, content, 0600); err != nil {
			t.Fatal(err)
		}
	}
	read := func(path string) []byte {
		t.Helper()
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return content
	}
	write(legacy, original)
	write(desktop, conflict)
	legacyBefore, _ := os.Stat(legacy)
	if _, err := Install(options); err == nil || !strings.Contains(err.Error(), "is not owned by this installation") {
		t.Fatalf("desktop conflict was not refused: %v", err)
	}
	legacyAfter, _ := os.Stat(legacy)
	if !bytes.Equal(read(legacy), original) || !bytes.Equal(read(desktop), conflict) || legacyBefore.Mode() != legacyAfter.Mode() {
		t.Fatal("a conflict in the second configuration changed an original file")
	}
	if err := os.Remove(desktop); err != nil {
		t.Fatal(err)
	}
	report, err := Install(options)
	if err != nil {
		t.Fatal(err)
	}
	target := report.Targets[0]
	if len(target.ControlConfigs) != 2 || target.ControlConfigs[filepath.ToSlash(legacy)] == "" || target.ControlConfigs[filepath.ToSlash(desktop)] == "" {
		t.Fatalf("control configuration proofs = %v", target.ControlConfigs)
	}
	doc, err := LoadRegistry(registry)
	if err != nil || len(doc.Records) != 1 {
		t.Fatalf("one installation record expected: %+v %v", doc.Records, err)
	}
	ownership := doc.Records[0].ControlConfigs
	if len(ownership) != 2 || ownership[legacy] || !ownership[desktop] {
		t.Fatalf("recorded ownership = %v", ownership)
	}
	for _, path := range []string{legacy, desktop} {
		var body struct {
			Servers map[string]struct {
				Command string
				Args    []string
			} `json:"mcpServers"`
			Disabled []string `json:"disabledMcpServers"`
		}
		if err := json.Unmarshal(read(path), &body); err != nil {
			t.Fatal(err)
		}
		server := body.Servers["formal-gates"]
		if !vcs.SamePath(server.Command, target.LauncherPath) || len(server.Args) != 4 || strings.Join(server.Args[:3], " ") != "workflow serve --package-root" || !vcs.SamePath(server.Args[3], target.TargetPath) {
			t.Fatalf("%s does not point to the original control service: %+v", path, server)
		}
		if path == legacy && (body.Servers["other"].Command != "keep" || len(body.Disabled) != 1 || body.Disabled[0] != "other") {
			t.Fatal("existing CLI MCP servers or policy changed")
		}
	}
	if _, err := os.Stat(preferred); !os.IsNotExist(err) {
		t.Fatalf("a new CLI configuration shadows the active file: %v", err)
	}
	write(preferred, conflict)
	if _, err := Uninstall(UninstallOptions{Host: "workbuddy", Scope: "global", RegistryPath: registry}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(read(preferred), conflict) || bytes.Contains(read(legacy), []byte("formal-gates")) || !bytes.Contains(read(legacy), []byte(`"other"`)) {
		t.Fatal("uninstall did not preserve unrelated entries and use the recorded CLI config")
	}
	if _, err := os.Stat(desktop); !os.IsNotExist(err) {
		t.Fatalf("installer-created desktop configuration remained: %v", err)
	}
}
