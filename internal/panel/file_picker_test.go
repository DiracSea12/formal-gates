package panel

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"formal-gates/internal/engine/testkit"
)

func TestProgramPickerRejectsInvalidWindowOrPlatform(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	server, err := NewServer(panelHome(t), testDependencies())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { server.closeAll(); server.listener.Close() })
	window, err := server.NewWindow(t.TempDir(), "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, window, platform string
		authenticated          bool
		status                 int
	}{
		{"unauthenticated", window.ID, "cursor", false, http.StatusForbidden},
		{"unknown window", "absent", "cursor", true, http.StatusNotFound},
		{"unknown platform", window.ID, "absent", true, http.StatusBadRequest},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			body, _ := json.Marshal(map[string]string{"window": test.window, "platform": test.platform})
			request := httptest.NewRequest("POST", "http://"+server.Addr()+"/api/window/program-path", strings.NewReader(string(body)))
			if test.authenticated {
				request.Header.Set("Origin", "http://"+server.Addr())
				request.Header.Set("X-Formal-Gates-Token", server.token)
			}
			result := httptest.NewRecorder()
			server.handler.ServeHTTP(result, request)
			if result.Code != test.status {
				t.Fatal(result.Code, result.Body.String())
			}
		})
	}
}

func TestProgramPickerCancelledContextIsNotAUserSelection(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	path, err := pickProgramPath(ctx, "unused")
	if path != "" || !errors.Is(err, context.Canceled) {
		t.Fatal(path, err)
	}
}

func TestProgramPickerNativeDialog(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	expected := os.Getenv("PANEL_NATIVE_PICKER_FILE")
	if expected == "" {
		t.Skip("set PANEL_NATIVE_PICKER_FILE for isolated native dialog selection and cancellation")
	}
	for _, mode := range []string{"select", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			t.Log("waiting for isolated system dialog", mode)
			path, err := pickProgramPath(context.Background(), "formal-gates isolated file picker: "+mode)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "select" && path != expected || mode == "cancel" && path != "" {
				t.Fatal("native selection differs", path, expected)
			}
		})
	}
}

func TestPanelDOMProgramFileSelection(t *testing.T) {
	if testkit.RunLimitedNativePackageTest(t, browserSlots) {
		return
	}
	browser := panelBrowser(t)
	b := Backend{Application: testDependencies(), Root: t.TempDir(), Home: panelHome(t)}
	putJSON(t, projectConfigPath(b.Root), `{"cursorExecutable":"missing-cursor-cli","codexExecutable":"missing-codex-cli"}`)
	beforeUser, beforeProject := overlayBytes(t, b.Root, b.Home)
	cursor := filepath.Join(t.TempDir(), "program + 工具.cmd")
	codex := filepath.Join(t.TempDir(), "native-cli")
	for _, path := range []string{cursor, codex} {
		if err := os.WriteFile(path, []byte("not executed"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var mu sync.Mutex
	var requests []map[string]string
	var pending chan struct{}
	var writes int
	middleware := func(next http.Handler) http.Handler {
		mux := http.NewServeMux()
		mux.HandleFunc("GET /__picker-pending", func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			active := pending != nil
			mu.Unlock()
			writeJSON(w, map[string]bool{"pending": active})
		})
		mux.HandleFunc("POST /__picker-release", func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			release := pending
			pending = nil
			mu.Unlock()
			if release == nil {
				writeError(w, 409, "no pending picker")
				return
			}
			close(release)
			w.WriteHeader(http.StatusNoContent)
		})
		mux.HandleFunc("POST /api/window/program-path", func(w http.ResponseWriter, r *http.Request) {
			var request map[string]string
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			requests = append(requests, request)
			number := len(requests)
			delayed := number == 4 || number == 5 || number == 6 || number == 8
			var release chan struct{}
			if delayed {
				release = make(chan struct{})
				pending = release
			}
			mu.Unlock()
			if len(request) != 2 || request["window"] == "" || request["platform"] == "" || r.Header.Get("Origin") != "http://"+r.Host || r.Header.Get("X-Formal-Gates-Token") == "" {
				t.Error("picker request identity or guard headers missing", request, r.Header)
			}
			if number == 1 {
				writeJSON(w, map[string]bool{"cancelled": true})
				return
			}
			if number == 3 {
				writeError(w, 503, "native picker unavailable")
				return
			}
			if delayed {
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
			}
			selected := cursor
			if request["platform"] == "codex" {
				selected = codex
			}
			writeJSON(w, map[string]string{"path": selected})
		})
		mux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost && r.URL.Path == "/api/settings" {
				mu.Lock()
				writes++
				mu.Unlock()
			}
			next.ServeHTTP(w, r)
		}))
		return mux
	}
	probe := strings.NewReplacer("CURSOR_JSON", mustJSON(t, cursor), "CODEX_JSON", mustJSON(t, codex)).Replace(programFileSelectionProbe)
	server, _ := startDomServer(t, b, nil, middleware, domProbeMiddleware(t, probe))
	window, err := server.NewWindow(b.Root, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	keepDomWindowAlive(t, server, window.ID)
	dump := cdpDOM(t, browser, window.URL, 1440, 900)
	domResults(t, dump)
	t.Log(dump)
	afterUser, afterProject := overlayBytes(t, b.Root, b.Home)
	if string(beforeUser) != string(afterUser) || string(beforeProject) != string(afterProject) {
		t.Fatal("file selection wrote settings")
	}
	mu.Lock()
	defer mu.Unlock()
	if writes != 0 || len(requests) != 8 {
		t.Fatal("unexpected writes or picker calls", writes, requests)
	}
	for i, request := range requests {
		platform := "cursor"
		if i == 6 {
			platform = "codex"
		}
		if !reflect.DeepEqual(request, map[string]string{"window": window.ID, "platform": platform}) {
			t.Fatal("picker not bound to original window/platform", i, request)
		}
	}
}

const programFileSelectionProbe = `;(async()=>{
 const results=[],q=s=>document.querySelector(s),ok=(n,v)=>results.push((v?'PASS ':'FAIL ')+n);
 const wait=async fn=>{for(let i=0;i<180;i++){if(fn())return;await new Promise(r=>setTimeout(r,30));}throw Error('timed out waiting for test page');};
 const row=p=>q('[data-program="'+p+'"]'),input=p=>row(p)?.querySelector('input'),button=p=>row(p)?.querySelector('[data-f^="program-browse:"]');
 const open=p=>{row(p).open=true;return input(p);};
 const release=()=>fetch('/__picker-release',{method:'POST'});
 const waitPicker=async()=>{for(let i=0;i<180;i++){if((await api.get('/__picker-pending')).pending)return;await new Promise(r=>setTimeout(r,30));}throw Error('picker request did not reach server');};
 try{
  await wait(()=>q('.node[data-resp="development"]'));closeDrawer();q('.node[data-resp="development"]').click();await wait(()=>row('cursor'));
  let path=open('cursor');const initial=JSON.stringify(work),value=path.value;
  await button('cursor').onclick();ok('native cancel preserves input and draft',path.value===value&&!dirty&&JSON.stringify(work)===initial);
  await button('cursor').onclick();ok('native selection fills complete original path',path.value===CURSOR_JSON);ok('browsing does not save or dirty configuration',!dirty&&JSON.stringify(work)===initial&&state.effective.values.cursorExecutable==='missing-cursor-cli');
  await button('cursor').onclick();ok('picker error preserves selected input',path.value===CURSOR_JSON);
  path.value='original';let pending=button('cursor').onclick();await waitPicker();await poll();ok('poll preserves pending browse button',button('cursor').disabled);path.value='manual edit';await release();await pending;ok('late picker does not overwrite subsequent manual input',path.value==='manual edit');
  pending=button('cursor').onclick();await waitPicker();q('.node[data-resp="repair"]').click();await wait(()=>row('cursor')&&input('cursor')!==path);const replacement=open('cursor'),unchanged=replacement.value;await release();await pending;ok('node switch discards original input response',replacement.value===unchanged);
  path=replacement;path.value='cursor draft';pending=button('cursor').onclick();await waitPicker();const other=open('codex');await button('codex').onclick();await release();await pending;ok('parallel platform replies fill only their own inputs',path.value===CURSOR_JSON&&other.value===CODEX_JSON);
  path.value='locked draft';pending=button('cursor').onclick();await waitPicker();path.disabled=true;await release();await pending;ok('locked input rejects late native response',path.value==='locked draft');
  ok('all browse actions leave configuration unmodified',!dirty&&JSON.stringify(work)===initial);
 }catch(e){ok(e.stack,false)}
 const out=document.createElement('pre');out.id='domresult';out.style.display='none';out.textContent='RESULT\n'+results.join('\n')+'\nEND';document.body.appendChild(out);
})();`
