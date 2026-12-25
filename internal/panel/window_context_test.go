package panel

import (
	"encoding/json"
	"fmt"
	"formal-gates/internal/installation"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

// Shared-service windows retain the installed host selected by their own caller.
func TestPanelWindowsKeepInstalledHostContext(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home, root := panelHome(t), t.TempDir()
	for _, descriptor := range host.All() {
		for _, key := range descriptor.EnvironmentKeys {
			t.Setenv(key, "")
		}
	}
	first := installPanelRuntime(t, home, root, "cursor")
	registry := filepath.Join(home, ".formal-gates", "registry.json")
	var original map[string]any
	if err := json.Unmarshal([]byte(readText(t, registry)), &original); err != nil {
		t.Fatal(err)
	}
	second := installPanelRuntime(t, home, root, "devin")
	var combined map[string]any
	if err := json.Unmarshal([]byte(readText(t, registry)), &combined); err != nil {
		t.Fatal(err)
	}
	records := append(original["records"].([]any), combined["records"].([]any)...)
	launcherCanonical := combined["records"].([]any)[0].(map[string]any)["canonicalPaths"].(map[string]any)["launcher"]
	for i, item := range records {
		item.(map[string]any)["id"] = fmt.Sprintf("panel-host-%d", i)
		item.(map[string]any)["launcherPath"] = os.Args[0]
		item.(map[string]any)["canonicalPaths"].(map[string]any)["launcher"] = launcherCanonical
	}
	combined["records"] = records
	combined["accepted"] = true
	combined["stateCreated"] = false
	data, _ := json.Marshal(combined)
	for _, name := range []string{"registry.json", "registry.json.bootstrap.json"} {
		if err := os.WriteFile(filepath.Join(filepath.Dir(registry), name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := installation.ResolveEngineAdmission(root, ""); err == nil || !strings.Contains(err.Error(), "conflicting active registry records") {
		t.Fatalf("dual-host negative control: %v", err)
	}
	t.Setenv("CURSOR_TRACE_ID", "calling-cursor-host")
	if inherited, err := installation.ResolveEngineAdmission(root, ""); err != nil || inherited.Provider != "cursor" {
		t.Fatal("automatic admission did not follow its original host environment", inherited, err)
	}
	cli := programCLI(t, "cursor-cli")
	putJSON(t, projectConfigPath(root), `{"cursorExecutable":`+mustJSON(t, cli)+`,"devinExecutable":`+mustJSON(t, cli)+`}`)
	firstState, err := (Backend{Application: testDependencies(), Root: root, Home: home, PackageRoot: first.Target}).State()
	if err != nil {
		t.Fatal(err)
	}
	secondState, err := (Backend{Application: testDependencies(), Root: root, Home: home, PackageRoot: second.Target}).State()
	if err != nil || firstState.ExecutionContext == secondState.ExecutionContext {
		t.Fatal("distinct explicit hosts shared execution context", err)
	}
	server, _, _ := startPanelServer(t, Backend{Application: testDependencies(), Root: root, Home: home})
	windows := []Window{}
	for i, target := range []string{first.Target, second.Target} {
		runID := fmt.Sprintf("context-run-%d", i)
		window, err := server.NewWindow(root, "", runID, target)
		if err != nil {
			t.Fatal(err)
		}
		windows = append(windows, window)
		again, err := server.NewWindow(root, "", runID, target)
		if err != nil || again.ID != window.ID {
			t.Fatal("same host window was not reused", err)
		}
	}
	if windows[0].ID == windows[1].ID {
		t.Fatal("different runs shared one window")
	}
	reused, err := server.NewWindow(root, "", "context-run-0", second.Target)
	if err != nil || reused.ID != windows[0].ID || reused.session.packageRoot != windows[0].session.packageRoot {
		t.Fatal("same run did not preserve its original installed context", err)
	}
	request := func(method, path, window, body string) (int, []byte) {
		t.Helper()
		req, _ := http.NewRequest(method, "http://"+server.Addr()+path, strings.NewReader(body))
		req.Header.Set("X-Formal-Gates-Window", window)
		req.Header.Set("X-Formal-Gates-Token", server.token)
		req.Header.Set("Origin", "http://"+server.Addr())
		response, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		output, _ := io.ReadAll(response.Body)
		return response.StatusCode, output
	}
	query := "?root=" + url.QueryEscape(root)
	canonicalRoot, err := CanonicalRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	for i, platform := range []string{"cursor", "devin"} {
		target := []string{first.Target, second.Target}[i]
		backend := Backend{Application: testDependencies(), Root: canonicalRoot, Home: home, PackageRoot: target}
		current, err := backend.State()
		if err != nil {
			t.Fatal(err)
		}
		status, body := request("GET", "/api/state"+query, windows[i].ID, "")
		var state State
		if status != 200 || json.Unmarshal(body, &state) != nil || state.ExecutionContext != current.ExecutionContext {
			t.Fatalf("state %s: %d %s", platform, status, body)
		}
		status, body = request("GET", "/api/gates"+query, windows[i].ID, "")
		var gates GateList
		if status != 200 || json.Unmarshal(body, &gates) != nil || !strings.EqualFold(filepath.Clean(gates.Dirs["package"]), filepath.Join(target, "gates")) {
			t.Fatalf("gate target %s: %d %s", platform, status, body)
		}
		status, body = request("GET", "/api/execution-options"+query+"&configuration="+url.QueryEscape("默认")+"&node=development", windows[i].ID, "")
		var options struct {
			Platform string `json:"platform"`
		}
		if status != 200 || json.Unmarshal(body, &options) != nil || options.Platform != platform {
			t.Fatalf("options %s: %d %s", platform, status, body)
		}
		effective, err := settings.Load(root, home)
		if err != nil {
			t.Fatal(err)
		}
		candidate := programCLI(t, platform+"-candidate-cli")
		payload, _ := json.Marshal(map[string]any{"root": root, "name": platform + "Executable", "value": candidate, "expected": effective.Revisions})
		status, body = request("POST", "/api/settings", windows[i].ID, string(payload))
		if status != 200 {
			t.Fatalf("candidate validation %s: %d %s", platform, status, body)
		}
		saved, err := settings.Load(root, home)
		if err != nil || saved.Values.NativeString(platform+"Executable") != candidate {
			t.Fatal("validated path not persisted by settings owner", saved, err)
		}
	}
	for _, entry := range []struct{ root, window string }{{root, "missing-window"}, {t.TempDir(), windows[0].ID}} {
		status, body := request("GET", "/api/state?root="+url.QueryEscape(entry.root), entry.window, "")
		if status == 200 || !strings.Contains(string(body), "window") {
			t.Fatalf("foreign request accepted: %d %s", status, body)
		}
	}
	h := &handler{server: server}
	backend, err := windows[0].session.backend(h.server.home)
	if err != nil || !strings.EqualFold(backend.PackageRoot, first.Target) {
		t.Fatal("window backend lost original package", backend, err)
	}
}
