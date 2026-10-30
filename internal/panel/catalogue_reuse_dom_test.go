package panel

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

type completeCataloguePlatform struct{ countedPanelPlatform }

func (p *completeCataloguePlatform) SelectionOptions(root, target string, native map[string]string, model string) (host.SelectionCatalogue, error) {
	cat, err := p.countedPanelPlatform.SelectionOptions(root, target, native, model)
	cat.Models = append(cat.Models, host.ModelOption{Value: "other-model", Efforts: []string{"high"}, Options: []host.SelectionOption{{ID: "speed", Kind: "select", Choices: []host.SelectionOptionValue{{Value: "fast", Label: "Native fast"}}}}})
	cat.Default = cat.Current
	cat.Options = []host.SelectionOption{{ID: "window", Kind: "integer", Current: "123456"}}
	return cat, err
}

func TestPanelDOMCompleteCatalogueSharedDuringModelAndNodeChanges(t *testing.T) {
	if testkit.RunLimitedNativePackageTest(t, browserSlots) {
		return
	}
	browser := panelBrowser(t)
	platform := &completeCataloguePlatform{countedPanelPlatform{descriptor: host.Descriptor{ID: "panelcompletecatalogue", InstallName: "panelcompletecatalogue", Installable: true}}}
	other := &completeCataloguePlatform{countedPanelPlatform{descriptor: host.Descriptor{ID: "panelothercatalogue", InstallName: "panelothercatalogue", Installable: true}}}
	for _, adapter := range []*completeCataloguePlatform{platform, other} {
		if err := host.Register(adapter); err != nil {
			t.Fatal(err)
		}
	}
	home, root := panelHome(t), t.TempDir()
	installPanelRuntime(t, home, root, platform.descriptor.ID)
	configuration := settings.DefaultConfiguration()
	configuration.Execution = map[string]settings.ExecutionChoice{"development": {Provider: platform.descriptor.ID, Model: "other-model"}, "gate": {Provider: other.descriptor.ID}}
	if _, err := settings.WriteConfiguration(root, home, "project", "Source", configuration, false, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := settings.UseConfiguration(root, home, "project", "Source", nil); err != nil {
		t.Fatal(err)
	}
	var reads atomic.Int32
	release := make(chan struct{})
	var once sync.Once
	defer once.Do(func() { close(release) })
	middleware := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/__directory_counts":
				json.NewEncoder(w).Encode(map[string]int32{"http": reads.Load(), "native": platform.reads.Load() + other.reads.Load()})
				return
			case "/__release_directory":
				once.Do(func() { close(release) })
				w.WriteHeader(http.StatusNoContent)
				return
			case "/api/execution-options":
				if reads.Add(1) == 1 {
					select {
					case <-release:
					case <-r.Context().Done():
						return
					}
				}
			}
			next.ServeHTTP(w, r)
		})
	}
	server, _ := startDomServer(t, Backend{Root: root, Home: home}, nil, middleware, domProbeMiddleware(t, completeCatalogueProbe))
	window, err := server.NewWindow(root, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	keepDomWindowAlive(t, server, window.ID)
	dump := cdpDOM(t, browser, window.URL, 1440, 900)
	t.Log(dump)
	domResults(t, dump)
	if reads.Load() != 4 || platform.reads.Load() != 2 || other.reads.Load() != 1 {
		t.Fatalf("directory reads http=%d native=%d/%d", reads.Load(), platform.reads.Load(), other.reads.Load())
	}
}

const completeCatalogueProbe = `
(async()=>{
 const results=[],q=s=>document.querySelector(s),ok=(n,c)=>results.push((c?"PASS ":"FAIL ")+n);
 const wait=async fn=>{for(let n=0;n<1500;n++){if(await fn())return;await new Promise(r=>setTimeout(r,20));}throw Error("directory UI did not become ready");};
 const counts=async()=>await(await fetch("/__directory_counts")).json();
 const choose=id=>q('.node[data-resp="'+id+'"]').click();
 const ready=()=>q('#insp select[data-f="provider"]')&&!q('#insp [data-f="refresh-options"]').disabled;
 const loading=()=>q('#insp').textContent.includes("正在获取平台/模型选项");
 try{
  await wait(()=>q('.node[data-resp="product-review"]'));closeDrawer();choose("product-review");await wait(async()=>(await counts()).http===1);
  choose("development");await wait(async()=>(await counts()).http===2);ok("explicit platform model waits for its own answer",loading());
  await fetch("/__release_directory");await wait(ready);let c=await counts();
  ok("complete metadata answers a different model with one native call",c.http===2&&c.native===1);
  ok("requested model keeps its own effort and native option",q('#insp select[data-f="model"]').value==="other-model"&&q('#insp button[data-e="high"]')&&q('#insp [data-f="option:speed"]')&&q('#insp [data-f="option:window"]'));
  for(const id of ["repair","product-review","development"]){choose(id);ok("loaded "+id+" renders without directory or effort wait",!loading()&&!q('#insp').textContent.includes("正在获取强度档")&&ready());}
  const context=state.executionContext;await save("project","SavedCopy",false);await poll();choose("repair");
  c=await counts();ok("save and poll retain directory key and answer",context===state.executionContext&&c.http===2&&c.native===1&&!loading());
  choose("gate");await wait(ready);c=await counts();ok("another platform owns one separate directory",c.http===3&&c.native===2);
  choose("development");const draft=JSON.stringify(work);q('#insp [data-f="refresh-options"]').click();await wait(ready);choose("gate");
  c=await counts();ok("refresh replaces only its platform and preserves other directory",c.http===4&&c.native===3&&!loading()&&ready());
  ok("directory reads and refresh preserve all draft choices",draft===JSON.stringify(work));
 }catch(error){ok(error.stack,false);await fetch("/__release_directory");}
 const out=document.createElement("pre");out.id="domresult";out.style.display="none";out.textContent="RESULT\n"+results.join("\n")+"\nEND";document.body.appendChild(out);
})()
`

func TestPanelDOMCatalogueReusedAcrossNodesAndSavedConfigurations(t *testing.T) {
	if testkit.RunLimitedNativePackageTest(t, browserSlots) {
		return
	}
	browser := panelBrowser(t)
	platform := &countedPanelPlatform{descriptor: host.Descriptor{ID: "panelcataloguereuse", InstallName: "panelcataloguereuse", Installable: true}}
	if err := host.Register(platform); err != nil {
		t.Fatal(err)
	}
	home, root := panelHome(t), t.TempDir()
	installPanelRuntime(t, home, root, platform.descriptor.ID)
	if _, err := settings.WriteConfiguration(root, home, "project", "Source", settings.DefaultConfiguration(), false, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := settings.UseConfiguration(root, home, "project", "Source", nil); err != nil {
		t.Fatal(err)
	}
	var reads atomic.Int32
	counting := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/__catalogue_counts" {
				json.NewEncoder(w).Encode(map[string]int32{"http": reads.Load(), "native": platform.reads.Load()})
				return
			}
			if r.URL.Path == "/api/execution-options" {
				reads.Add(1)
			}
			next.ServeHTTP(w, r)
		})
	}
	server, _ := startDomServer(t, Backend{Root: root, Home: home}, nil, counting, domProbeMiddleware(t, catalogueReuseProbe))
	window, err := server.NewWindow(root, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	keepDomWindowAlive(t, server, window.ID)
	dump := cdpDOM(t, browser, window.URL, 1440, 900)
	t.Log(dump)
	domResults(t, dump)
	if reads.Load() != 2 || platform.reads.Load() != 2 {
		t.Fatal("directory reads", reads.Load(), platform.reads.Load())
	}
	if entries, err := os.ReadDir(filepath.Join(root, ".gates", "engine")); !os.IsNotExist(err) && (err != nil || len(entries) > 0) {
		t.Fatal("catalogue editing created workflow state", err)
	}
}

const catalogueReuseProbe = `
(async()=>{
 const results=[],q=s=>document.querySelector(s),ok=(name,value)=>results.push((value?"PASS ":"FAIL ")+name);
 const wait=async fn=>{for(let i=0;i<200;i++){if(fn())return true;await new Promise(r=>setTimeout(r,30));}return false;};
 const counts=async()=>await(await fetch("/__catalogue_counts")).json();
 const choose=async key=>{q('.node[data-key="'+key+'"]').click();await wait(()=>q('#insp select[data-f="provider"]'));};
 try{
  await wait(()=>q('.node[data-key="n-product-review"]'));closeDrawer();
  await choose("n-product-review");let c=await counts();ok("initial real directory read",c.http===1&&c.native===1);
  for(const key of ["n-dev","v-repair","n-qa-blackbox"])await choose(key);
  c=await counts();ok("same platform shares HTTP and native read across responsibilities",c.http===1&&c.native===1);
  const context=state.executionContext;await save("project","SavedCopy",false);
  await choose("n-start-readiness");c=await counts();
  ok("saving only library metadata retains native input identity",context===state.executionContext);
  ok("saving a new configuration reuses HTTP and native answer",c.http===1&&c.native===1);
  await pickConfiguration("Source");await choose("v-repair");c=await counts();ok("configuration switching reuses both read layers",c.http===1&&c.native===1);
  const original=JSON.stringify(work);q('#insp [data-f="refresh-options"]').click();
  await wait(()=>!q('#insp [data-f="refresh-options"]').disabled);c=await counts();
  ok("explicit refresh performs exactly one HTTP and native read",c.http===2&&c.native===2);
  ok("refresh preserves the draft",JSON.stringify(work)===original);
 }catch(error){ok(error.stack,false);}
 const output=document.createElement("pre");output.id="domresult";output.style.display="none";output.textContent="RESULT\n"+results.join("\n")+"\nEND";document.body.appendChild(output);
})()
`

func TestPanelCatalogueContextTracksOnlyNativeQueryInputs(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home, root := panelHome(t), t.TempDir()
	installPanelRuntime(t, home, root, "codex")
	b := Backend{Root: root, Home: home}
	initial, err := b.State()
	if err != nil {
		t.Fatal(err)
	}
	if len(initial.ExecutionContext) != 64 {
		t.Fatal("missing native query context")
	}
	if _, err := settings.WriteConfiguration(root, home, "project", "Metadata", settings.DefaultConfiguration(), false, nil); err != nil {
		t.Fatal(err)
	}
	saved, err := b.State()
	if err != nil || saved.ExecutionContext != initial.ExecutionContext {
		t.Fatal("library metadata invalidated native input identity", err)
	}
	path := projectConfigPath(root)
	var raw map[string]any
	if err := json.Unmarshal([]byte(readText(t, path)), &raw); err != nil {
		t.Fatal(err)
	}
	raw["codexExecutable"] = "private-native-executable"
	data, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	putJSON(t, path, string(data))
	changed, err := b.State()
	if err != nil || changed.ExecutionContext == saved.ExecutionContext {
		t.Fatal("native configuration failed to invalidate identity", err)
	}
	if len(changed.ExecutionContext) != 64 || changed.ExecutionContext == "private-native-executable" {
		t.Fatal("native input identity is not an opaque digest")
	}
}

type nativeOptionPanelPlatform struct{ countedPanelPlatform }

func (p *nativeOptionPanelPlatform) SelectionOptions(root, target string, native map[string]string, model string) (host.SelectionCatalogue, error) {
	catalogue, err := p.countedPanelPlatform.SelectionOptions(root, target, native, model)
	if err != nil {
		return catalogue, err
	}
	value := native["codexExecutable"]
	integer := "10"
	if value == "directory-b" {
		integer = "20"
	}
	catalogue.Options = []host.SelectionOption{
		{ID: "count", Kind: "integer", Current: integer},
		{ID: "note", Kind: "text", Current: value},
		{ID: "mode", Kind: "choice", Current: "default", Choices: []host.SelectionOptionValue{{Value: "default", Label: value + " default"}, {Value: "selected", Label: value + " selected"}}},
	}
	return catalogue, nil
}

func TestPanelDOMRestoredCatalogueContextUpdatesOpenInspector(t *testing.T) {
	if testkit.RunLimitedNativePackageTest(t, browserSlots) {
		return
	}
	browser := panelBrowser(t)
	platform := &nativeOptionPanelPlatform{countedPanelPlatform{descriptor: host.Descriptor{ID: "panelrestoredcatalogue", InstallName: "panelrestoredcatalogue", Installable: true}, useNativeModel: true}}
	if err := host.Register(platform); err != nil {
		t.Fatal(err)
	}
	home, root := panelHome(t), t.TempDir()
	installPanelRuntime(t, home, root, platform.descriptor.ID)
	if _, err := settings.WriteConfiguration(root, home, "project", "Visible", settings.DefaultConfiguration(), false, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := settings.UseConfiguration(root, home, "project", "Visible", nil); err != nil {
		t.Fatal(err)
	}
	setNative := func(value string) {
		t.Helper()
		var document map[string]any
		if err := json.Unmarshal([]byte(readText(t, projectConfigPath(root))), &document); err != nil {
			t.Fatal(err)
		}
		document["codexExecutable"] = value
		data, err := json.Marshal(document)
		if err != nil {
			t.Fatal(err)
		}
		putJSON(t, projectConfigPath(root), string(data))
	}
	setNative("directory-a")
	var reads atomic.Int32
	nativeContext := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/__native_context" {
				switch value := r.URL.Query().Get("value"); value {
				case "directory-a", "directory-b":
					setNative(value)
				default:
					http.Error(w, "unknown fixture context", http.StatusBadRequest)
					return
				}
				json.NewEncoder(w).Encode(map[string]bool{"ok": true})
				return
			}
			if r.URL.Path == "/__context_counts" {
				json.NewEncoder(w).Encode(map[string]int32{"http": reads.Load(), "native": platform.reads.Load()})
				return
			}
			if r.URL.Path == "/api/execution-options" {
				reads.Add(1)
			}
			next.ServeHTTP(w, r)
		})
	}
	server, _ := startDomServer(t, Backend{Root: root, Home: home}, nil, nativeContext, domProbeMiddleware(t, restoredCatalogueContextProbe))
	window, err := server.NewWindow(root, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	keepDomWindowAlive(t, server, window.ID)
	dump := cdpDOM(t, browser, window.URL, 1440, 900)
	t.Log(dump)
	domResults(t, dump)
	if reads.Load() != 2 || platform.reads.Load() != 2 {
		t.Fatal("restoring cached native inputs fetched another directory", reads.Load(), platform.reads.Load())
	}
}

const restoredCatalogueContextProbe = `
(async()=>{
 const results=[],q=s=>document.querySelector(s),ok=(name,value)=>results.push((value?"PASS ":"FAIL ")+name);
 const wait=async fn=>{for(let i=0;i<200;i++){if(fn())return true;await new Promise(r=>setTimeout(r,30));}return false;};
 const shown=()=>q('#insp select[data-f="model"]')?.options[0]?.textContent||"";
 const changeContext=async value=>{await fetch("/__native_context?value="+value);await poll();};
 try{
  await wait(()=>q('.node[data-key="n-product-review"]'));closeDrawer();q('.node[data-key="n-product-review"]').click();
  await wait(()=>shown().includes("directory-a-model"));ok("native A supplies its actual visible default",shown().includes("directory-a-model"));
  q('#insp [data-f="enabled"]').click();const draft=JSON.stringify(work),selected=selKey;
  await changeContext("directory-b");await wait(()=>shown().includes("directory-b-model"));ok("different native input supplies different visible default",shown().includes("directory-b-model"));
  await changeContext("directory-a");await wait(()=>shown().includes("directory-a-model"));
  ok("restoring cached A refreshes the still-open inspector",shown().includes("directory-a-model")&&q("#insp.open")&&selKey===selected);
  ok("context restoration preserves original selection and draft",JSON.stringify(work)===draft&&dirty);
  await changeContext("directory-b");await wait(()=>shown().includes("directory-b-model"));
  const field=q('#insp [data-f="round"]');field.focus();field.value="5";
  await changeContext("directory-a");
  ok("native context change preserves the focused in-progress field",document.activeElement===field&&q('#insp [data-f="round"]')===field&&field.value==="5");
  field.dispatchEvent(new Event("change",{bubbles:true}));await wait(()=>shown().includes("directory-a-model"));
  ok("committed focused edit shows the current cached default",shown().includes("directory-a-model")&&q('#insp [data-f="round"]').value==="5"&&selKey===selected);
  for(const [kind,id,value] of [["integer","count","123"],["text","note","typed note"],["choice","mode","selected"]]){
   document.activeElement?.blur();
   await changeContext("directory-b");if(!await wait(()=>shown().includes("directory-b-model")))throw new Error("native B was not actually rendered before focusing "+kind);
   const option=q('#insp [data-f="option:'+id+'"]');option.focus();option.value=value;
   await changeContext("directory-a");
   ok("focused "+kind+" option survives the context change",document.activeElement===option&&q('#insp [data-f="option:'+id+'"]')===option&&option.value===value);
   option.dispatchEvent(new Event("change",{bubbles:true}));option.blur();await poll();await wait(()=>shown().includes("directory-a-model"));
   ok("committed "+kind+" option does not hide pending directory rendering",shown().includes("directory-a-model")&&q('#insp [data-f="option:'+id+'"]')?.value===value&&execOf(work,sel).options[id]===value&&selKey===selected);
  }
  const counts=await(await fetch("/__context_counts")).json();ok("A and B each read once despite cached restoration",counts.http===2&&counts.native===2);
 }catch(error){ok(error.stack,false);}
 const output=document.createElement("pre");output.id="domresult";output.style.display="none";output.textContent="RESULT\n"+results.join("\n")+"\nEND";document.body.appendChild(output);
})()
`

func TestPanelDOMPendingCatalogueRefreshReflectsNodeLock(t *testing.T) {
	if testkit.RunLimitedNativePackageTest(t, browserSlots) {
		return
	}
	home, root := panelHome(t), t.TempDir()
	release := make(chan struct{})
	var once sync.Once
	defer once.Do(func() { close(release) })
	waitRefresh := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/__release_refresh" {
				once.Do(func() { close(release) })
				w.WriteHeader(http.StatusNoContent)
				return
			}
			if r.URL.Path == "/api/execution-options" && r.URL.Query().Get("refresh") == "1" {
				select {
				case <-release:
				case <-r.Context().Done():
					return
				case <-time.After(15 * time.Second):
				}
			}
			next.ServeHTTP(w, r)
		})
	}
	server, _ := startDomServer(t, Backend{Root: root, Home: home}, nil, execselMiddleware(&tupleLog{}), waitRefresh, domProbeMiddleware(t, pendingCatalogueRefreshLockProbe))
	window, err := server.NewWindow(root, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	keepDomWindowAlive(t, server, window.ID)
	dump := cdpDOM(t, panelBrowser(t), window.URL, 1440, 900)
	t.Log(dump)
	domResults(t, dump)
}

const pendingCatalogueRefreshLockProbe = `
(async()=>{
 const R=[],q=s=>document.querySelector(s),ok=(n,c)=>R.push((c?"PASS ":"FAIL ")+n);
 const wait=async f=>{for(let n=0;n<200;n++){if(f())return;await new Promise(r=>setTimeout(r,20));}throw new Error("fixture did not become ready");};
 try{
  await wait(()=>q('.node[data-resp="repair"]'));closeDrawer();
  const lock={node:"repair",enabled:true,editable:true};
  state.runs=[{runId:"refresh-lock",status:"RUNNING",configuration:editing,nodes:[lock]}];runID="refresh-lock";render();
  q('.node[data-resp="repair"]').click();await wait(()=>q('#insp select[data-f="model"]'));
  const model=q('#insp select[data-f="model"]');model.focus();
  const refresh=q('#insp [data-f="refresh-options"]');refresh.click();
  ok("refresh is actually pending",refresh.disabled&&!!optInflight[sigOptKey()]);
  lock.editable=false;render();
  ok("pending refresh reflects the current node lock",[...q('#insp').querySelectorAll('input,select,.tg,.efforts button')].every(c=>c.disabled));
  ok("pending refresh keeps the original focused draft control",q('#insp select[data-f="model"]')===model&&document.activeElement===model);
  await fetch('/__release_refresh');await wait(()=>!q('#insp [data-f="refresh-options"]').disabled);
  ok("readonly refresh remains available after reply",!q('#insp [data-f="refresh-options"]').disabled);
 }catch(e){ok(e.stack,false);await fetch('/__release_refresh');}
 const out=document.createElement('pre');out.id='domresult';out.style.display='none';out.textContent="RESULT\n"+R.join("\n")+"\nEND";document.body.append(out);
})()
`

func TestPanelDOMNodeProgressPreservesFocusedDraft(t *testing.T) {
	if testkit.RunLimitedNativePackageTest(t, browserSlots) {
		return
	}
	home, root := panelHome(t), t.TempDir()
	directoryError := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/execution-options" {
				http.Error(w, `{"error":"native directory unavailable"}`, http.StatusServiceUnavailable)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
	server, _ := startDomServer(t, Backend{Root: root, Home: home}, nil, directoryError, domProbeMiddleware(t, nodeProgressFocusProbe))
	window, err := server.NewWindow(root, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	keepDomWindowAlive(t, server, window.ID)
	dump := cdpDOM(t, panelBrowser(t), window.URL, 1440, 900)
	t.Log(dump)
	domResults(t, dump)
}

const nodeProgressFocusProbe = `
(async()=>{
 const R=[],q=s=>document.querySelector(s),ok=(n,c)=>R.push((c?"PASS ":"FAIL ")+n);
 const wait=async f=>{for(let n=0;n<200;n++){if(f())return;await new Promise(r=>setTimeout(r,20));}throw new Error("fixture did not become ready");};
 try{
  await wait(()=>q('.node[data-resp="development"]'));closeDrawer();
  const batch={id:"work",required:true,status:"RUNNING"};
  state.runs=[{runId:"batch-progress",status:"RUNNING",configuration:editing,nodes:[{node:"development",enabled:true,editable:true}],flow:{planConfirmed:true,developmentBatches:[batch]}}];runID="batch-progress";render();
  q('.node[data-key="n-dev-work"]').click();await wait(()=>q('#insp input[data-f="exec:model"]'));
  const field=q('#insp input[data-f="exec:model"]');field.focus();field.value="uncommitted-model";const draft=JSON.stringify(work),selected=selKey;
  batch.status="VALIDATING";render();
  ok("same native graph node receives its real progress text",graph.nodes.find(n=>n.key===selected).sub.includes("验证中"));
  ok("progress preserves the original focused uncommitted input",q('#insp input[data-f="exec:model"]')===field&&document.activeElement===field&&field.value==="uncommitted-model");
  ok("progress does not commit the input or change selection",JSON.stringify(work)===draft&&selKey===selected);
  field.blur();await renderInspector();ok("leaving the field displays current progress information",q("#insp").textContent.includes("验证中"));
 }catch(e){ok(e.stack,false);}
 const out=document.createElement('pre');out.id='domresult';out.style.display='none';out.textContent="RESULT\n"+R.join("\n")+"\nEND";document.body.append(out);
})()
`

// Gate discovery and execution selection load independently. Gate completion
// must preserve both an in-progress input and the execution content applied meanwhile.
func TestPanelDOMGateCataloguePreservesExecutionEdits(t *testing.T) {
	if testkit.RunLimitedNativePackageTest(t, browserSlots) {
		return
	}
	home, root := panelHome(t), t.TempDir()
	release := make(chan struct{})
	var once sync.Once
	defer once.Do(func() { close(release) })
	var gateReads, executionReads atomic.Int32
	middleware := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/__release_gates":
				once.Do(func() { close(release) })
				w.WriteHeader(http.StatusNoContent)
				return
			case "/api/gates":
				gateReads.Add(1)
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"gates":[{"id":"quality","title":"Quality"}]}`))
				return
			case "/api/execution-options":
				executionReads.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "native catalogue temporarily unavailable for model " + r.URL.Query().Get("model")})
				return
			}
			next.ServeHTTP(w, r)
		})
	}
	server, _ := startDomServer(t, Backend{Root: root, Home: home}, nil, middleware, domProbeMiddleware(t, independentGateCatalogueProbe))
	window, err := server.NewWindow(root, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	keepDomWindowAlive(t, server, window.ID)
	dump := cdpDOM(t, panelBrowser(t), window.URL, 1440, 900)
	t.Log(dump)
	domResults(t, dump)
	if gateReads.Load() != 1 || executionReads.Load() != 2 {
		t.Fatalf("gate and execution reads = %d, %d; want 1, 2", gateReads.Load(), executionReads.Load())
	}
}

const independentGateCatalogueProbe = `
(async()=>{
 const results=[],q=s=>document.querySelector(s),ok=(name,value)=>results.push((value?"PASS ":"FAIL ")+name);
 const wait=async predicate=>{for(let n=0;n<200;n++){if(predicate())return;await new Promise(r=>setTimeout(r,20));}throw new Error("normal UI control did not become ready");};
 try{
  await wait(()=>q('.node[data-resp="gate"]'));closeDrawer();q('.node[data-resp="gate"]').click();
  await wait(()=>q('#insp input[data-f="exec:model"]'));
  const field=q('#insp input[data-f="exec:model"]'),initial=JSON.stringify(work),selected=selKey;
  field.focus();field.value="uncommitted-model";await poll();
  ok("unavailable execution directory is editable while gates are pending",!q('#insp [data-f="gates:all"]')&&q('#insp input[data-f="exec:model"]')===field&&!field.disabled);
  ok("ordinary poll preserves the focused uncommitted execution input",document.activeElement===field&&field.value==="uncommitted-model"&&JSON.stringify(work)===initial);
  field.value="committed-model";field.dispatchEvent(new Event("change",{bubbles:true}));
  await wait(()=>q('#insp input[data-f="exec:model"]')?.value==="committed-model"&&!q('#insp [data-f="refresh-options"]').disabled);
  const model=q('#insp input[data-f="exec:model"]'),draft=JSON.stringify(work);
  ok("execution reply reflects its actual committed model before gates load",!q('#insp [data-f="gates:all"]')&&q('#insp .lockmsg[title]').title.includes("committed-model")&&execOf(work,sel).model==="committed-model");
  await fetch('/__release_gates');await wait(()=>q('#insp input[data-f="gate:quality"]'));await poll();
  ok("gate completion preserves the actually rendered execution control",q('#insp input[data-f="exec:model"]')===model&&model.value==="committed-model");
  ok("gate completion preserves current execution answer draft and selection",q('#insp .lockmsg[title]').title.includes("committed-model")&&JSON.stringify(work)===draft&&selKey===selected&&q('#insp input[data-f="gate:quality"]').checked);
 }catch(error){ok(error.stack,false);await fetch('/__release_gates');}
 const out=document.createElement('pre');out.id='domresult';out.style.display='none';out.textContent="RESULT\n"+results.join("\n")+"\nEND";document.body.append(out);
})();
`
