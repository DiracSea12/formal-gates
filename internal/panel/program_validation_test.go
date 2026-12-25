package panel

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

func TestProgramValidationRejectsUnusableCandidatesWithoutWriting(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	b := Backend{Application: testDependencies(), Root: t.TempDir(), Home: panelHome(t)}
	original := programCLI(t, "cursor-cli")
	putJSON(t, projectConfigPath(b.Root), `{"cursorExecutable":`+mustJSON(t, original)+`}`)
	installPanelRuntime(t, b.Home, b.Root, "cursor")
	text := filepath.Join(t.TempDir(), "notes.txt")
	if err := os.WriteFile(text, []byte("ordinary notes"), 0600); err != nil {
		t.Fatal(err)
	}
	beforeUser, beforeProject := overlayBytes(t, b.Root, b.Home)
	revisions := panelRevisions(t, b)
	cases := []struct{ name, path, reason string }{
		{"unrelated document", text, ""},
		{"other CLI", programCLI(t, "unrelated-cli"), "no models command"},
		{"authentication unavailable", programCLI(t, "signed-out-cli"), "Authentication required"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			_, err := b.EditPanelSetting(context.Background(), "cursorExecutable", test.path, programSelection{}, revisions)
			if err == nil || test.reason != "" && !strings.Contains(err.Error(), test.reason) {
				t.Fatal("candidate validation did not preserve the native reason", err)
			}
			if strings.Contains(err.Error(), "选错") {
				t.Fatal("unverified execution was labelled as the wrong file", err)
			}
			afterUser, afterProject := overlayBytes(t, b.Root, b.Home)
			if string(beforeUser) != string(afterUser) || string(beforeProject) != string(afterProject) || !reflect.DeepEqual(revisions, panelRevisions(t, b)) {
				t.Fatal("rejected candidate changed settings or revisions")
			}
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := b.EditPanelSetting(ctx, "cursorExecutable", original, programSelection{}, revisions); !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "验证已取消") {
		t.Fatal("cancellation was not reported", err)
	}
	afterUser, afterProject := overlayBytes(t, b.Root, b.Home)
	if string(beforeUser) != string(afterUser) || string(beforeProject) != string(afterProject) || !reflect.DeepEqual(revisions, panelRevisions(t, b)) {
		t.Fatal("cancellation wrote settings")
	}

}

func TestProgramValidationCancelsBindingAndCatalogueProcesses(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, entry := range []struct{ platform, field, program, argument string }{
		{"cursor", "cursorExecutable", "waiting-cli", "models"},
		{"workbuddy", "workbuddyExecutable", "binding-waiting-cli", "--help"},
	} {
		t.Run(entry.platform, func(t *testing.T) {
			b := Backend{Application: testDependencies(), Root: t.TempDir(), Home: panelHome(t)}
			product := filepath.Join(t.TempDir(), "product.json")
			putJSON(t, product, `{}`)
			putJSON(t, projectConfigPath(b.Root), `{"workbuddyProductConfig":`+mustJSON(t, product)+`}`)
			installPanelRuntime(t, b.Home, b.Root, "cursor")
			trace := filepath.Join(t.TempDir(), "native-arguments.jsonl")
			t.Setenv("FORMAL_GATES_PROGRAM_TRACE", trace)
			program := programCLI(t, entry.program)
			beforeUser, beforeProject := overlayBytes(t, b.Root, b.Home)
			revisions := panelRevisions(t, b)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			result := make(chan error, 1)
			go func() {
				_, err := b.EditPanelSetting(ctx, entry.field, program, programSelection{}, revisions)
				result <- err
			}()
			var invocation struct {
				Executable string   `json:"executable"`
				Args       []string `json:"args"`
				PID        int      `json:"pid"`
			}
			deadline := time.Now().Add(10 * time.Second)
			for time.Now().Before(deadline) {
				if body, err := os.ReadFile(trace); err == nil && json.Unmarshal(body, &invocation) == nil {
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
			if invocation.PID == 0 || !strings.EqualFold(invocation.Executable, program) || !reflect.DeepEqual(invocation.Args, []string{entry.argument}) {
				t.Fatal("the actual candidate process did not reach its original metadata command", invocation)
			}
			cancel()
			select {
			case err := <-result:
				if !errors.Is(err, context.Canceled) {
					t.Fatal("cancellation reported another result", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("candidate worker did not stop")
			}
			deadline = time.Now().Add(2 * time.Second)
			for processAlive(invocation.PID) && time.Now().Before(deadline) {
				time.Sleep(20 * time.Millisecond)
			}
			if processAlive(invocation.PID) {
				t.Fatal("candidate metadata process survived cancellation", invocation.PID)
			}
			afterUser, afterProject := overlayBytes(t, b.Root, b.Home)
			if string(beforeUser) != string(afterUser) || string(beforeProject) != string(afterProject) || !reflect.DeepEqual(revisions, panelRevisions(t, b)) {
				t.Fatal("cancelled verification wrote settings")
			}
		})
	}
}

func TestProgramValidationReusesCatalogueAfterSaving(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, model := range []string{"", "native-model"} {
		t.Run("model="+model, func(t *testing.T) {
			b := Backend{Application: testDependencies(), Root: t.TempDir(), Home: panelHome(t)}
			canonical, err := CanonicalRoot(b.Root)
			if err != nil {
				t.Fatal(err)
			}
			b.Root = canonical
			provider := "codex"
			configuration := map[string]any{"cursorExecutable": "missing-cursor-cli", "model": "codex-native-model"}
			if model != "" {
				provider = "cursor"
				configuration["model"] = model
			}
			encoded, _ := json.Marshal(configuration)
			putJSON(t, projectConfigPath(b.Root), string(encoded))
			installPanelRuntime(t, b.Home, b.Root, provider)
			trace := filepath.Join(t.TempDir(), "native-arguments.jsonl")
			t.Setenv("FORMAL_GATES_PROGRAM_TRACE", trace)
			program := programCLI(t, "cursor-cli")
			server, serverHost, token := panelHTTPServer(t, b)
			bodyFields := map[string]any{"root": b.Root, "name": "cursorExecutable", "value": program, "expected": panelRevisions(t, b)}
			if model != "" {
				bodyFields["choice"] = settings.ExecutionChoice{}
			} else {
				bodyFields["choice"] = settings.ExecutionChoice{Provider: host.Cursor}
			}
			body, _ := json.Marshal(bodyFields)
			response := panelPost(t, server, serverHost, token, "/api/settings", string(body))
			response.Body.Close()
			if response.StatusCode != http.StatusOK {
				t.Fatal("valid candidate did not save", response.StatusCode)
			}
			for _, node := range []string{"development", "product-review"} {
				if _, err := b.ExecutionDefaults(t.Context(), "", app.ExecutionSelectionInput{Node: node, Platform: "cursor", Model: model}); err != nil {
					t.Fatal(err)
				}
			}
			calls, err := os.ReadFile(trace)
			if err != nil || strings.Count(strings.TrimSpace(string(calls)), "\n") != 0 {
				t.Fatal("saved candidate catalogue was queried again", string(calls), err)
			}
			var invocation struct {
				Executable string   `json:"executable"`
				Args       []string `json:"args"`
			}
			if err := json.Unmarshal(calls, &invocation); err != nil || !strings.EqualFold(invocation.Executable, program) || !reflect.DeepEqual(invocation.Args, []string{"models"}) {
				t.Fatal("verification did not query the exact candidate metadata", invocation, err)
			}
		})
	}
}

func TestProgramValidationRequiresNativeModelCatalogue(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	b := Backend{Application: testDependencies(), Root: t.TempDir(), Home: panelHome(t)}
	putJSON(t, projectConfigPath(b.Root), `{"devinExecutable":"missing-devin-cli"}`)
	admission := installPanelRuntime(t, b.Home, b.Root, "codex")
	effective, err := settings.Load(b.Root, b.Home)
	if err != nil {
		t.Fatal(err)
	}
	adapter, err := host.LookupAdapter("devin")
	if err != nil {
		t.Fatal(err)
	}
	beforeUser, beforeProject := overlayBytes(t, b.Root, b.Home)
	revisions := panelRevisions(t, b)
	for _, entry := range []struct{ name, reason string }{{"unrelated-cli", "no models command"}, {"signed-out-cli", "Authentication required"}} {
		t.Run(entry.name, func(t *testing.T) {
			program := programCLI(t, entry.name)
			candidate := maps.Clone(effective.Values.Native)
			candidate["devinExecutable"] = program
			catalogue, err := adapter.(host.SelectionAdapter).SelectionOptionsContext(context.Background(), b.Root, admission.LauncherPath, admission.Target, candidate, "")
			if err == nil || len(catalogue.Models) != 0 || !strings.Contains(err.Error(), entry.reason) {
				t.Fatal("failed native catalogue lost its original diagnostic", catalogue, err)
			}
			if _, err := b.EditPanelSetting(context.Background(), "devinExecutable", program, programSelection{}, revisions); err == nil || !strings.Contains(err.Error(), entry.reason) || !strings.Contains(err.Error(), "未通过原生接入验证") {
				t.Fatal("unverified catalogue accepted or lost its native reason", err)
			}
			afterUser, afterProject := overlayBytes(t, b.Root, b.Home)
			if string(beforeUser) != string(afterUser) || string(beforeProject) != string(afterProject) || !reflect.DeepEqual(revisions, panelRevisions(t, b)) {
				t.Fatal("unverified native program changed settings")
			}
		})
	}
	program := programCLI(t, "devin-cli")
	if _, err := b.EditPanelSetting(context.Background(), "devinExecutable", program, programSelection{}, revisions); err != nil {
		t.Fatal("positive native catalogue rejected", err)
	}
	current, err := settings.Load(b.Root, b.Home)
	if err != nil || current.Values.NativeString("devinExecutable") != program {
		t.Fatal("verified native program was not saved", current, err)
	}
}

func TestPanelExecutionDefaultsUseCanonicalAdmissionIdentity(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	b := Backend{Application: testDependencies(), Root: t.TempDir(), Home: panelHome(t)}
	putJSON(t, projectConfigPath(b.Root), mustJSON(t, map[string]string{"model": "native-model", "cursorExecutable": programCLI(t, "cursor-cli")}))
	installPanelRuntime(t, b.Home, b.Root, "dsh")
	descriptor, err := host.Lookup("dsh")
	if err != nil {
		t.Fatal(err)
	}
	options, err := b.ExecutionDefaults(t.Context(), "", app.ExecutionSelectionInput{Node: "development", Platform: host.Cursor})
	if err != nil || options.Effective.Provider != descriptor.ID || options.Effective.Model != "native-model" {
		t.Fatal("execution defaults did not use original canonical admission identity", options.Effective, err)
	}
}

func TestPanelDOMInheritedProgramValidationReusesCatalogue(t *testing.T) {
	if testkit.RunLimitedNativePackageTest(t, browserSlots) {
		return
	}
	b := Backend{Application: testDependencies(), Root: t.TempDir(), Home: panelHome(t)}
	canonical, err := CanonicalRoot(b.Root)
	if err != nil {
		t.Fatal(err)
	}
	b.Root = canonical
	putJSON(t, projectConfigPath(b.Root), `{"cursorExecutable":"missing-cursor-cli","model":"native-model"}`)
	installPanelRuntime(t, b.Home, b.Root, "cursor")
	trace := filepath.Join(t.TempDir(), "native-arguments.jsonl")
	t.Setenv("FORMAL_GATES_PROGRAM_TRACE", trace)
	program := programCLI(t, "cursor-cli")
	probe := strings.ReplaceAll(inheritedProgramLocationProbe, "PROGRAM_JSON", mustJSON(t, program))
	server, _ := startDomServer(t, b, nil, domProbeMiddleware(t, probe))
	window, err := server.NewWindow(b.Root, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	keepDomWindowAlive(t, server, window.ID)
	dump := cdpDOM(t, panelBrowser(t), window.URL, 1440, 900)
	domResults(t, dump)
	t.Log(dump)
	calls, err := os.ReadFile(trace)
	if err != nil || len(strings.Split(strings.TrimSpace(string(calls)), "\n")) != 1 {
		t.Fatal("inherited platform catalogue was read again after verification", string(calls), err)
	}
	var invocation struct {
		Executable string   `json:"executable"`
		Args       []string `json:"args"`
	}
	if err := json.Unmarshal(calls, &invocation); err != nil || !strings.EqualFold(invocation.Executable, program) || !reflect.DeepEqual(invocation.Args, []string{"models"}) {
		t.Fatal("verification did not query the actual inherited candidate", invocation, err)
	}
}

const inheritedProgramLocationProbe = `(async()=>{
 const result=[],q=s=>document.querySelector(s),wait=async(fn,step)=>{for(let n=0;n<1500;n++){if(fn())return;await new Promise(r=>setTimeout(r,20));}throw Error('timeout: '+step)};
 try{
  await wait(()=>q('.node[data-resp="development"]'),'development node');closeDrawer();q('.node[data-resp="development"]').click();
  await wait(()=>q('[data-f="exec:provider"]'),'provider field');q('[data-program="cursor"]').open=true;
  q('[data-program="cursor"] input').value=PROGRAM_JSON;q('[data-f="program-save:cursor"]').click();
  await wait(()=>state.effective.values.cursorExecutable===PROGRAM_JSON,'saved program location');await optionsFor();await renderInspector(true);
  await wait(()=>q('[data-f="model"]'),'model field');result.push('PASS inherited platform saves through visible control after original catalogue failure');
 }catch(e){result.push('FAIL '+e.stack)}
 const out=document.createElement('pre');out.id='domresult';out.textContent='RESULT\n'+result.join('\n')+'\nEND';document.body.appendChild(out)
})()`
