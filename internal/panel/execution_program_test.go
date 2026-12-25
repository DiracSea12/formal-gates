package panel

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

func TestPanelExecutionProgramMetadataUsesRegisteredFields(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	b := Backend{Application: testDependencies(), Root: t.TempDir(), Home: panelHome(t)}
	state, err := b.State()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, program := range state.ExecutionPrograms {
		adapter, err := host.LookupAdapter(program.Platform)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := adapter.(host.SelectionAdapter); !ok {
			t.Fatal("non-execution adapter advertised", program)
		}
		descriptor := adapter.HostDescriptor()
		match := false
		for _, field := range descriptor.Configuration {
			if field.Name == program.Field && field.Default == program.Command {
				match = true
			}
		}
		if !match || !strings.HasSuffix(program.Field, "Executable") {
			t.Fatal("program metadata differs from original adapter", program)
		}
		if program.Platform == "cursor" {
			found = program.Field == "cursorExecutable" && program.Command == "cursor-agent"
		}
	}
	if !found {
		t.Fatal("Cursor Agent CLI metadata missing", state.ExecutionPrograms)
	}
}

func TestPanelExecutionProgramUsesSettingsOwner(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, scope := range []string{"project", "user"} {
		t.Run(scope, func(t *testing.T) {
			b := Backend{Application: testDependencies(), Root: t.TempDir(), Home: panelHome(t)}
			if scope == "user" {
				putJSON(t, userConfigPath(b.Home), `{"cursorExecutable":"missing-cursor-cli"}`)
			}
			server, host, token := panelHTTPServer(t, b)
			program := programCLI(t, "cursor-cli")
			installPanelRuntime(t, b.Home, b.Root, "cursor")
			encoded, _ := json.Marshal(map[string]any{"root": b.Root, "name": "cursorExecutable", "value": program, "expected": panelRevisions(t, b)})
			response := panelPost(t, server, host, token, "/api/settings", string(encoded))
			output, _ := io.ReadAll(response.Body)
			response.Body.Close()
			if response.StatusCode != http.StatusOK {
				t.Fatalf("program location write = %d %s", response.StatusCode, output)
			}
			effective, err := settings.Load(b.Root, b.Home)
			if err != nil {
				t.Fatal(err)
			}
			if effective.Values.NativeString("cursorExecutable") != program {
				t.Fatal("program value not persisted", effective)
			}
			want := projectConfigPath(b.Root)
			if scope == "user" {
				want = userConfigPath(b.Home)
			}
			var persisted map[string]any
			if err := json.Unmarshal([]byte(readText(t, want)), &persisted); err != nil || persisted["cursorExecutable"] != program {
				t.Fatal("original overlay content differs", persisted, err)
			}
			if !installedExecutables(effective.Values.Native, []string{"cursor"})["cursor"] {
				t.Fatal("saved location did not reach native resolver")
			}
			frozen, err := settings.Freeze("cursor", effective)
			if err != nil {
				t.Fatal(err)
			}
			binding, err := harness.NativeBinding("cursor", frozen.Values)
			if err != nil {
				t.Fatal(err)
			}
			launch := binding["launch"].(map[string]any)
			if !strings.EqualFold(filepath.Clean(launch["executable"].(string)), filepath.Clean(program)) {
				t.Fatal("execution binding did not use selected executable", binding)
			}
			beforeUser, beforeProject := overlayBytes(t, b.Root, b.Home)
			response = panelPost(t, server, host, token, "/api/settings", string(encoded))
			response.Body.Close()
			if response.StatusCode != http.StatusConflict {
				t.Fatal("stale program write accepted", response.StatusCode)
			}
			afterUser, afterProject := overlayBytes(t, b.Root, b.Home)
			if string(beforeUser) != string(afterUser) || string(beforeProject) != string(afterProject) {
				t.Fatal("stale program write touched overlays")
			}
			if _, err := b.EditPanelSetting(context.Background(), "cursorHome", "elsewhere", programSelection{}, panelRevisions(t, b)); err == nil {
				t.Fatal("unrelated native field accepted")
			}
			if _, err := b.EditPanelSetting(context.Background(), "cursorExecutable", "missing-cursor-cli", programSelection{}, panelRevisions(t, b)); err == nil {
				t.Fatal("unavailable program saved")
			}
			current, err := settings.Load(b.Root, b.Home)
			if err != nil {
				t.Fatal(err)
			}
			if current.Values.NativeString("cursorExecutable") != program || !installedExecutables(current.Values.Native, []string{"cursor"})["cursor"] {
				t.Fatal("failed validation replaced the saved program")
			}
			if frozen.Values.NativeString("cursorExecutable") != program {
				t.Fatal("program edit changed frozen native settings")
			}

		})
	}
}

func TestPanelDOMExecutionProgramAvailableBeforeCatalogue(t *testing.T) {
	if testkit.RunLimitedNativePackageTest(t, browserSlots) {
		return
	}
	browser := panelBrowser(t)
	for _, mode := range []string{"pending", "error", "ready", "placement"} {
		t.Run(mode, func(t *testing.T) {
			b := Backend{Application: testDependencies(), Root: t.TempDir(), Home: panelHome(t)}
			program := programCLI(t, "cursor-cli")
			installPanelRuntime(t, b.Home, b.Root, "cursor")
			putJSON(t, projectConfigPath(b.Root), `{"cursorExecutable":"missing-cursor-cli","codexExecutable":`+mustJSON(t, program)+`}`)
			expected := panelRevisions(t, b)
			release := make(chan struct{})
			var released atomic.Bool
			var releaseOnce sync.Once
			var writes []settingRequest
			var writesMu sync.Mutex
			middleware := func(next http.Handler) http.Handler {
				mux := http.NewServeMux()
				mux.HandleFunc("POST /__catalogue", func(w http.ResponseWriter, r *http.Request) {
					releaseOnce.Do(func() {
						released.Store(true)
						close(release)
					})
					w.WriteHeader(http.StatusNoContent)
				})
				mux.HandleFunc("GET /api/execution-options", func(w http.ResponseWriter, r *http.Request) {
					if mode == "error" && !released.Load() {
						writeError(w, http.StatusServiceUnavailable, "CURSOR_UNAVAILABLE: fixture executable missing")
						return
					}
					if mode == "pending" {
						select {
						case <-release:
						case <-r.Context().Done():
							return
						}
					}
					projection, err := b.State()
					if err != nil {
						t.Error(err)
						return
					}
					writeJSON(w, map[string]any{"platforms": []string{"codex", "cursor"}, "effective": map[string]string{"provider": "codex"}, "platform": "codex", "installed": projection.Installed, "catalogue": map[string]any{"models": []map[string]string{{"value": "native-model"}}}})
				})
				mux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodPost && r.URL.Path == "/api/settings" {
						body, err := io.ReadAll(r.Body)
						if err != nil {
							t.Error(err)
						}
						var request settingRequest
						if err := json.Unmarshal(body, &request); err != nil {
							t.Error(err)
						}
						writesMu.Lock()
						writes = append(writes, request)
						writesMu.Unlock()
						r.Body = io.NopCloser(strings.NewReader(string(body)))
					}
					next.ServeHTTP(w, r)
				}))
				return mux
			}
			probe := strings.ReplaceAll(executionProgramProbe, "PROGRAM_JSON", mustJSON(t, program))
			if mode == "placement" {
				probe = strings.Replace(probe, "\t\tok(\"program location", "\t\tawait wait(() => q('[data-f=\"provider\"]'));\n\t\tok(\"program location", 1)
				probe = probe[:strings.Index(probe, "\t\tlet path = ")] + probe[strings.Index(probe, "\t}\n\tcatch (error)"):]
			}
			server, _ := startDomServer(t, b, nil, middleware, domProbeMiddleware(t, probe))
			window, err := server.NewWindow(b.Root, "", "", "")
			if err != nil {
				t.Fatal(err)
			}
			keepDomWindowAlive(t, server, window.ID)
			var screenshots []string
			if out := os.Getenv("PANEL_SHOT_DIR"); mode == "placement" && out != "" {
				screenshots = append(screenshots, filepath.Join(out, "program-location.png"))
			}
			dump := cdpDOM(t, browser, window.URL, 1440, 900, screenshots...)
			domResults(t, dump)
			if i := strings.Index(dump, "RESULT"); i >= 0 {
				if end := strings.Index(dump[i:], "END"); end >= 0 {
					t.Log(dump[i : i+end+3])
				}
			}
			if mode == "placement" {
				writesMu.Lock()
				defer writesMu.Unlock()
				if len(writes) != 0 {
					t.Fatal("opening program location wrote settings", writes)
				}
				return
			}
			effective, err := settings.Load(b.Root, b.Home)
			if err != nil || effective.Values.NativeString("cursorExecutable") != program {
				t.Fatal("browser did not persist real program setting", effective, err)
			}
			writesMu.Lock()
			defer writesMu.Unlock()
			if len(writes) != 1 || writes[0].Name != "cursorExecutable" || writes[0].Value != program || !reflect.DeepEqual(writes[0].Expected, expected) {
				t.Fatal("program setting did not use original field/value/revisions", writes, expected)
			}
		})
	}
}

const executionProgramProbe = `
;
(async () => {
	const results = [], q = s => document.querySelector(s), ok = (n, v) => results.push((v ? "PASS " : "FAIL ") + n);
	const wait = async (fn) => {
		for (let i = 0; i < 180; i++) {
			if (fn()) {
				return true;
			}
			await new Promise(r => setTimeout(r, 30));
		}
		return false;
	};
	try {
		await wait(() => q('.node[data-resp="development"]'));
		closeDrawer();
		q('.node[data-resp="development"]').click();
		await wait(() => q('[data-f="execution-program"]'));
		ok("location entry exists while native catalogue is pending", !!q('[data-f="execution-program"]'));
		if (!q('[data-f="execution-program"]')) {
			throw Error('program location entry absent');
		}
		ok("program location has no second platform selector", !q('[data-f="program-platform"]'));
		ok("targeted missing Cursor row", !!q('[data-program="cursor"]'));
		const programRows = [...q('#insp').querySelectorAll('[data-program]')], pathHints = [...q('#insp').querySelectorAll('.hint')].filter(h => h.textContent.includes('未加入 PATH'));
		ok("PATH explanation appears only within each missing platform", programRows.length > 0 && pathHints.every(h => programRows.includes(h.closest('[data-program]')) && h.textContent.includes('无法自动识别') && h.textContent.includes('指定完整路径')) && programRows.every(row => state.installed?.[row.dataset.program] === false && pathHints.filter(h => h.closest('[data-program]') === row).length === 1));
		ok("recognized Codex has no location entry", !q('[data-program="codex"]'));
		const provider = q('[data-exec="provider"]');
		ok("targeted rows directly follow the platform field", !provider || provider.nextElementSibling?.dataset.exec === 'program');
		q('[data-program="cursor"] summary').click();
		ok("Cursor help distinguishes Agent CLI and GUI", q('[data-program="cursor"]').textContent.includes('cursor-agent') && q('[data-program="cursor"]').textContent.includes('Cursor.exe'));
		let path = q('[data-program="cursor"] [data-f="program-path"]');
		path.value = 'uncommitted path';
		path.focus();
		path.setSelectionRange(3, 8);
		await poll();
		ok("poll preserves location input and caret", q('[data-program="cursor"] [data-f="program-path"]') === path && path.value === 'uncommitted path' && path.selectionStart === 3 && path.selectionEnd === 8);
		await fetch("/__catalogue", { method: "POST" });
		await optionsFor(!!optCache[sigOptKey()]?.error);
		await renderInspector();
		ok("catalogue reply preserves path input and caret", q('[data-program="cursor"] [data-f="program-path"]') === path && path.value === 'uncommitted path' && path.selectionStart === 3 && path.selectionEnd === 8);
		ok("typing does not write settings", state.effective.values.cursorExecutable === 'missing-cursor-cli');
		toggleDraftNode('development');
		await finishNodeEdits();
		const pendingDraft = JSON.stringify(work);
		path = q('[data-program="cursor"] [data-f="program-path"]');
		path.value = PROGRAM_JSON;
		q('[data-f="program-save:cursor"]').click();
		await wait(() => state.effective.values.cursorExecutable === PROGRAM_JSON);
		ok("click saves original native field", state.effective.values.cursorExecutable === PROGRAM_JSON);
		ok("program save preserves configuration draft", dirty && JSON.stringify(work) === pendingDraft);
		await wait(() => !q('[data-program="cursor"]'));
		ok("recognized saved program removes its targeted row", state.installed.cursor === true && !q('[data-program="cursor"]'));
		await optionsFor();
		await renderInspector(true);
		const cached = optCache[sigOptKey()];
		if (cached) {
			cached.installed = { codex: false, cursor: false };
		}
		await renderInspector(true);
		const cursorOption = [...q('[data-f="provider"]').options].find(option => option.value === 'cursor');
		ok("platform marks and location rows share scope availability", !!cursorOption && !cursorOption.disabled && !cursorOption.textContent.includes('未识别') && !q('[data-program="cursor"]'));
		const live = state.installed;
		state.installed = undefined;
		await renderInspector(true);
		ok("unknown availability has no location rows", !q('[data-f="execution-program"]'));
		state.installed = live;
		await renderInspector(true);
	}
	catch (error) {
		ok(error.stack, false);
	}
	const out = document.createElement('pre');
	out.id = 'domresult';
	out.style.display = 'none';
	out.textContent = 'RESULT\n' + results.join('\n') + '\nEND';
	document.body.appendChild(out);
})();
`

type programAvailabilityPlatform struct {
	countedPanelPlatform
	resolutions     atomic.Int32
	resolutionError error
}

func (p *programAvailabilityPlatform) ResolveNativePaths(native, sources map[string]string) error {
	p.resolutions.Add(1)
	return p.resolutionError
}

func TestPanelStateProgramAvailabilityDoesNotQueryCatalogue(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	platform := &programAvailabilityPlatform{countedPanelPlatform: countedPanelPlatform{descriptor: host.Descriptor{ID: strings.ToLower(t.Name()), Configuration: []host.ConfigField{host.ExecutableConfig("availabilityProgram", "native-program")}}}}
	if err := host.Register(platform); err != nil {
		t.Fatal(err)
	}
	b := Backend{Application: testDependencies(), Root: t.TempDir(), Home: panelHome(t)}
	handler := panelTestHandler(t, b.Home, "127.0.0.1:1234", "token")
	var context string
	cases := []struct {
		err        error
		recognized bool
	}{
		{recognized: true},
		{err: fmt.Errorf("native capability unavailable: %w", host.ErrNativeProgramRecognized), recognized: true},
		{err: os.ErrNotExist},
	}
	for _, candidate := range cases {
		platform.resolutionError = candidate.err
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest("GET", "http://127.0.0.1:1234/api/state?root="+url.QueryEscape(b.Root), nil))
		var state State
		if recorder.Code != http.StatusOK || json.Unmarshal(recorder.Body.Bytes(), &state) != nil {
			t.Fatal(recorder.Code, recorder.Body.String())
		}
		if state.Installed[platform.descriptor.ID] != candidate.recognized {
			t.Fatal("resolver verdict not projected", candidate.err, state.Installed)
		}
		if context != "" && context != state.ExecutionContext {
			t.Fatal("availability invalidated catalogue context")
		}
		context = state.ExecutionContext
	}
	if platform.reads.Load() != 0 || platform.resolutions.Load() != int32(len(cases)) {
		t.Fatal("state read queried catalogue or repeated resolution", platform.reads.Load(), platform.resolutions.Load())
	}
}

func TestPanelRunProgramAvailabilityUsesFrozenNative(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	b := Backend{Application: testDependencies(), Root: t.TempDir(), Home: panelHome(t)}
	putJSON(t, projectConfigPath(b.Root), `{"cursorExecutable":"missing-cursor-cli"}`)
	live, err := b.State()
	if err != nil || live.Installed["cursor"] {
		t.Fatal("live missing executable not projected", live.Installed, err)
	}
	frozen := &settings.Effective{Values: settings.Values{Native: map[string]string{"cursorExecutable": program}}}
	if summary := runSummary(app.Run{Settings: frozen}, nil, nil); !summary.Installed["cursor"] {
		t.Fatal("frozen path replaced by live settings", summary.Installed)
	}
	if summary := runSummary(app.Run{}, nil, nil); summary.Installed != nil {
		t.Fatal("absent snapshot should be unknown", summary.Installed)
	}
	if summary := runSummary(app.Run{Settings: &settings.Effective{}}, nil, nil); !reflect.DeepEqual(summary.Installed, installedExecutionPrograms(nil)) {
		t.Fatal("nil frozen native did not use resolver defaults", summary.Installed)
	}
	if frozen.Values.Native["cursorExecutable"] != program || len(frozen.Values.Native) != 1 {
		t.Fatal("projection changed frozen settings", frozen)
	}
}

var programCLIBuild struct {
	sync.Once
	data []byte
	err  error
}

func programCLI(t *testing.T, name string) string {
	t.Helper()
	extension := ""
	if runtime.GOOS == "windows" {
		extension = ".exe"
	}
	programCLIBuild.Do(func() {
		binary := filepath.Join(t.TempDir(), "native-cli"+extension)
		command := exec.Command("go", "build", "-o", binary, "./testdata/program_cli.go")
		if output, err := command.CombinedOutput(); err != nil {
			programCLIBuild.err = fmt.Errorf("build program peer: %w: %s", err, output)
			return
		}
		programCLIBuild.data, programCLIBuild.err = os.ReadFile(binary)
	})
	if programCLIBuild.err != nil {
		t.Fatal(programCLIBuild.err)
	}
	path := filepath.Join(t.TempDir(), name+extension)
	if err := os.WriteFile(path, programCLIBuild.data, 0700); err != nil {
		t.Fatal(err)
	}
	return path
}
