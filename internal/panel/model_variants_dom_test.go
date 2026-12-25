package panel

import (
	"encoding/json"
	"net/http"
	"testing"

	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/settings"
)

func TestPanelDOMNativeModelVariants(t *testing.T) {
	if testkit.RunLimitedNativePackageTest(t, browserSlots) {
		return
	}
	browser, home, root := panelBrowser(t), panelHome(t), t.TempDir()
	configuration := settings.Configuration{Execution: map[string]settings.ExecutionChoice{"development": {Provider: "devin", Model: "a-high", ReasoningEffort: "obsolete"}}}
	if _, err := settings.WriteConfiguration(root, home, "project", "variants", configuration, false, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := settings.UseConfiguration(root, home, "project", "variants", nil); err != nil {
		t.Fatal(err)
	}
	metadata := func(next http.Handler) http.Handler {
		mux := http.NewServeMux()
		mux.HandleFunc("GET /api/execution-options", func(w http.ResponseWriter, r *http.Request) {
			json.NewEncoder(w).Encode(map[string]any{"platforms": []string{"devin"}, "effective": map[string]any{"provider": "devin"}, "catalogue": map[string]any{"models": []any{
				map[string]any{"value": "a-high", "label": "A High", "family": "a", "familyLabel": "A", "contextTokens": 262000},
				map[string]any{"value": "a-low", "label": "A Low", "family": "a", "familyLabel": "A"},
				map[string]any{"value": "b-fast", "label": "B Fast", "family": "b", "familyLabel": "B"},
				map[string]any{"value": "b-large", "label": "B Large Context", "family": "b", "familyLabel": "B"},
			}, "options": []any{map[string]any{"id": "native_speed", "label": "Native speed", "kind": "select", "choices": []any{map[string]any{"value": "swift", "label": "Swift"}}}, map[string]any{"id": "native_context", "label": "Native context", "kind": "integer", "current": "12000"}, map[string]any{"id": "native_window", "label": "Auto-compact window (auto or tokens)", "kind": "text", "current": "auto"}}}})
		})
		mux.Handle("/", next)
		return mux
	}
	server, _ := startDomServer(t, Backend{Application: testDependencies(), Root: root, Home: home}, nil, metadata, domProbeMiddleware(t, modelVariantsProbe))
	window, err := server.NewWindow(root, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	keepDomWindowAlive(t, server, window.ID)
	domResults(t, runDOM(t, browser, window.URL))
}

const modelVariantsProbe = `
;(async () => {
const results = [], q = s => document.querySelector(s);
const ok = (name, value) => results.push((value ? "PASS " : "FAIL ") + name);
const wait = async fn => { for (let i=0;i<180;i++) { if(fn()) return true; await new Promise(r=>setTimeout(r,50)); } return false; };
await wait(()=>q('.node[data-resp="development"]'));
q('.node[data-resp="development"]').click();
await wait(()=>q('select[data-f="variant"]'));
ok("family selector collapses variants", q('select[data-f="model"]').options.length === 3);
ok("native limits display without editable fiction", q('#insp').textContent.includes('262,000'));
let v=q('select[data-f="variant"]'); v.value='a-low'; v.dispatchEvent(new Event('change'));
ok("variant persists exact native UID and clears conflicting effort", execOf(work,'development').model==='a-low' && !execOf(work,'development').reasoningEffort);
let m=q('select[data-f="model"]'); m.value='b-fast'; m.dispatchEvent(new Event('change'));
await wait(()=>q('select[data-f="variant"]') && [...q('select[data-f="variant"]').options].some(o=>o.value==='b-large'));
ok("family switch never carries another family's variant", [...q('select[data-f="variant"]').options].every(o=>o.value.startsWith('b-')));
v=q('select[data-f="variant"]'); v.value='b-large'; v.dispatchEvent(new Event('change'));
await wait(()=>q('select[data-f="option:native_speed"]'));
const speed=q('select[data-f="option:native_speed"]');speed.value='swift';speed.dispatchEvent(new Event('change'));
const context=q('input[data-f="option:native_context"]');context.value='24000';context.dispatchEvent(new Event('change'));
const textWindow=q('input[data-f="option:native_window"]');textWindow.value='auto';textWindow.dispatchEvent(new Event('change'));
ok("native text accepts original auto syntax",textWindow.type==='text' && execOf(work,'development').options.native_window==='auto');
ok("native writable choices stay independent", execOf(work,'development').options.native_speed==='swift' && execOf(work,'development').options.native_context==='24000');
await save('project','variants',true);
await pickConfiguration('默认'); await pickConfiguration('variants');
q('.node[data-resp="development"]').click();
await wait(()=>q('select[data-f="variant"]'));
ok("save and reopen preserve native variant", execOf(work,'development').model==='b-large' && q('select[data-f="variant"]').value==='b-large');
ok("native options survive real configuration persistence", execOf(work,'development').options.native_speed==='swift' && q('input[data-f="option:native_context"]').value==='24000');
ok("text choice persists exact native value",execOf(work,'development').options.native_window==='auto' && q('input[data-f="option:native_window"]').value==='auto');
const inheritedWindow=q('input[data-f="option:native_window"]');inheritedWindow.value='';inheritedWindow.dispatchEvent(new Event('change'));
ok("empty text inherits by deleting override",!Object.hasOwn(execOf(work,'development').options,'native_window'));
await save('project','variants',true);await pickConfiguration('默认');await pickConfiguration('variants');
q('.node[data-resp="development"]').click();await wait(()=>q('input[data-f="option:native_window"]'));
ok("text inheritance survives save and reopen",!Object.hasOwn(execOf(work,'development').options,'native_window') && q('input[data-f="option:native_window"]').value==='');
const out=document.createElement('pre');out.id='probeResult';out.textContent='RESULT\n'+results.join('\n')+'\nEND';document.body.appendChild(out);
})().catch(e=>{ const out=document.createElement('pre');out.id='probeResult';out.textContent='RESULT\nFAIL variants '+e.stack+'\nEND';document.body.appendChild(out); });
`
