package panel

import (
	"testing"

	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/host"
)

func TestPanelDOMInheritsHostDefaultsAcrossConfigurations(t *testing.T) {
	if testkit.RunLimitedNativePackageTest(t, browserSlots) {
		return
	}
	browser, home, root := panelBrowser(t), panelHome(t), t.TempDir()
	base := &countedPanelPlatform{descriptor: host.Descriptor{ID: "domdefaultshost", InstallName: "domdefaultshost", Installable: true}}
	override := &countedPanelPlatform{descriptor: host.Descriptor{ID: "domdefaultsoverride", InstallName: "domdefaultsoverride", Installable: true}}
	for _, platform := range []*countedPanelPlatform{base, override} {
		if err := host.Register(platform); err != nil {
			t.Fatal(err)
		}
	}
	installPanelRuntime(t, home, root, base.descriptor.ID)
	putJSON(t, projectConfigPath(root), `{"configurations":{"默认":{"execution":{"development":{"provider":"domdefaultsoverride"}}},"副本":{}}}`)
	server, _ := startDomServer(t, Backend{Root: root, Home: home}, nil, domProbeMiddleware(t, executionDefaultsProbe))
	window, err := server.NewWindow(root, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	keepDomWindowAlive(t, server, window.ID)
	domResults(t, runDOM(t, browser, window.URL))
	if base.reads.Load() != 1 || override.reads.Load() != 1 {
		t.Fatalf("native reads base=%d override=%d", base.reads.Load(), override.reads.Load())
	}
}

func TestPanelDOMShowsFrozenRunExecutionDefaults(t *testing.T) {
	if testkit.RunLimitedNativePackageTest(t, browserSlots) {
		return
	}
	browser, home, root := panelBrowser(t), panelHome(t), t.TempDir()
	platform := &countedPanelPlatform{descriptor: host.Descriptor{ID: "domfrozenhost", InstallName: "domfrozenhost", Installable: true}}
	panelFrozenExecutionRuns(t, home, root, platform)
	server, _ := startDomServer(t, Backend{Root: root, Home: home}, nil, domProbeMiddleware(t, frozenExecutionProbe))
	window, err := server.NewWindow(root, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	keepDomWindowAlive(t, server, window.ID)
	domResults(t, runDOM(t, browser, window.URL))
	if platform.reads.Load() != 3 {
		t.Fatalf("native catalogue reads across two runs and library = %d", platform.reads.Load())
	}
}

const frozenExecutionProbe = `
;(async () => {
const results = [], q = s => document.querySelector(s);
const ok = (name, value) => results.push((value ? "PASS " : "FAIL ") + name);
const wait = async fn => { for (let i=0;i<180;i++) { if(fn()) return true; await new Promise(r=>setTimeout(r,50)); } return false; };
const node = name => q('.node[data-resp="'+name+'"]');
const hasModel = value => [...(q('select[data-f="model"]')?.options || [])].some(o => o.value === value);
const selectRun = async id => { const s=q('#runSel'); s.value=id; await s.onchange(); await wait(()=>runID===id); };
const open = async (name, native) => { await wait(()=>node(name)); node(name).click(); await wait(()=>hasModel(native+'-model')); };
await wait(()=>q('#runSel')?.options.length >= 3);
await selectRun('first-run');
ok('selected run exposes its current revision', selectedRun().revision > 0);
await open('gate', 'first-native');
ok('first run displays frozen model and native catalogue', q('select[data-f="model"]').options[0].text.includes('first-model') && hasModel('first-native-model'));
node('development').click(); await wait(()=>hasModel('first-native-model'));
ok('same run shares its catalogue across nodes', hasModel('first-native-model'));
await selectRun('second-run');
await open('gate', 'second-native');
ok('second run displays its own frozen model and native catalogue', q('select[data-f="model"]').options[0].text.includes('second-model') && hasModel('second-native-model'));
await selectRun('');
await open('gate', 'library-native');
ok('library view displays current defaults and catalogue', q('select[data-f="model"]').options[0].text.includes('library-model') && hasModel('library-native-model'));
await selectRun('first-run'); await pickConfiguration('其他');
await open('gate', 'library-native');
ok('unbound configuration uses library defaults while a run is selected', q('select[data-f="model"]').options[0].text.includes('library-model') && hasModel('library-native-model'));
const out=document.createElement('pre');out.id='probeResult';out.textContent='RESULT\n'+results.join('\n')+'\nEND';document.body.appendChild(out);
})().catch(e=>{const out=document.createElement('pre');out.id='probeResult';out.textContent='RESULT\nFAIL frozen '+e.message+' run='+runID+' selected='+sel+' inspector='+document.querySelector('#insp')?.textContent+'\nEND';document.body.appendChild(out);});
`

const executionDefaultsProbe = `
;(async () => {
const results = [], q = s => document.querySelector(s);
const ok = (name, value) => results.push((value ? "PASS " : "FAIL ") + name);
const wait = async fn => { for (let i=0;i<180;i++) { if(fn()) return true; await new Promise(r=>setTimeout(r,50)); } return false; };
const node = name => q('.node[data-resp="'+name+'"]');
const model = value => [...(q('select[data-f="model"]')?.options || [])].some(o => o.value === value);
await wait(()=>node('development'));
node('development').click();
await wait(()=>model('domdefaultsoverride-model'));
ok('default development uses its configured platform and model', q('select[data-f="provider"]').value === 'domdefaultsoverride' && model('domdefaultsoverride-model'));
await pickConfiguration('副本');
await wait(()=>node('gate'));
node('gate').click();
await wait(()=>model('domdefaultshost-model'));
ok('other configuration inherits the actual host platform and model', q('select[data-f="provider"]').value === '' && q('select[data-f="provider"]').options[0].text.includes('domdefaultshost') && model('domdefaultshost-model'));
node('development').click();
await wait(()=>model('domdefaultshost-model'));
ok('another unconfigured node shares the host catalogue', q('select[data-f="provider"]').value === '' && model('domdefaultshost-model'));
const out=document.createElement('pre');out.id='probeResult';out.textContent='RESULT\n'+results.join('\n')+'\nEND';document.body.appendChild(out);
})().catch(e=>{const out=document.createElement('pre');out.id='probeResult';out.textContent='RESULT\nFAIL defaults '+e.stack+'\nEND';document.body.appendChild(out);});
`
