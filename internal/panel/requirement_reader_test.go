package panel

import (
	"bytes"
	"encoding/json"
	"fmt"
	"formal-gates/internal/host"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
)

func requirementCandidate(t *testing.T, root, document string) string {
	t.Helper()
	putJSON(t, filepath.Join(root, "requirements.md"), document)
	preview, err := app.PrepareIntake(root, "requirements.md", "", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(preview.IntakeCandidate)
	if err != nil {
		t.Fatal(err)
	}
	candidate := filepath.Join(root, "intake.json")
	putJSON(t, candidate, string(data))
	return candidate
}

func readRequirementHTTP(t *testing.T, server *Server, window, runID string) (RequirementDocument, int) {
	t.Helper()
	response, err := http.Get("http://" + server.Addr() + "/api/requirement?window=" + window + "&runId=" + runID)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var document RequirementDocument
	if err := json.NewDecoder(response.Body).Decode(&document); err != nil {
		t.Fatal(err)
	}
	return document, response.StatusCode
}

func TestPanelRequirementReadsLiveIntakeWithoutChangingConfirmation(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home, root := panelHome(t), t.TempDir()
	candidate := requirementCandidate(t, root, panelRequirement)
	original, _ := os.ReadFile(candidate)
	server, _ := startDomServer(t, Backend{Application: testDependencies(), Root: root, Home: home}, nil)
	window, err := server.NewWindow(root, candidate, "", "")
	if err != nil {
		t.Fatal(err)
	}
	first, status := readRequirementHTTP(t, server, window.ID, "")
	if status != 200 || first.Content != panelRequirement || first.Revision != first.BoundRevision || !first.Intake {
		t.Fatalf("original document = %d %+v", status, first)
	}
	crlf := strings.ReplaceAll(panelRequirement, "\n", "\r\n")
	putJSON(t, filepath.Join(root, "requirements.md"), crlf)
	normalized, status := readRequirementHTTP(t, server, window.ID, "")
	if status != 200 || normalized.Content != crlf || normalized.Revision != first.Revision {
		t.Fatalf("CRLF content/revision differs from intake semantics: %+v", normalized)
	}
	changed := panelRequirement + "\n## 技术方案\n\n" + strings.Repeat("完整技术方案与JSON行 ", 2000) + "\n```json\n{\"mode\": \"read-only\"}\n```\n"
	putJSON(t, filepath.Join(root, "requirements.md"), changed)
	latest, status := readRequirementHTTP(t, server, window.ID, "")
	if status != 200 || latest.Content != changed || latest.Revision == first.Revision || latest.BoundRevision != first.BoundRevision {
		t.Fatalf("live document truncated, stale, or silently confirmed: %d %+v", status, latest)
	}
	if err := os.Remove(filepath.Join(root, "requirements.md")); err != nil {
		t.Fatal(err)
	}
	if _, status := readRequirementHTTP(t, server, window.ID, ""); status == 200 {
		t.Fatal("missing requirement file reported success")
	}
	putJSON(t, filepath.Join(root, "requirements.md"), changed)
	if restored, status := readRequirementHTTP(t, server, window.ID, ""); status != 200 || restored.Content != changed {
		t.Fatal("reading did not recover after file restoration")
	}
	after, _ := os.ReadFile(candidate)
	if !bytes.Equal(original, after) {
		t.Fatal("reading updated original confirmation candidate")
	}
	if _, err := os.Stat(filepath.Join(root, app.EngineNamespace)); !os.IsNotExist(err) {
		t.Fatalf("reading intake created a run: %v", err)
	}
	if _, status := readRequirementHTTP(t, server, "unknown-window", ""); status != 404 {
		t.Fatalf("unknown window = %d", status)
	}
	library, err := server.NewWindow(root, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if empty, status := readRequirementHTTP(t, server, library.ID, ""); status != 200 || empty.Source != "" || empty.Content != "" {
		t.Fatal("library picked an unrelated requirement file")
	}
}

func TestPanelRequirementFollowsCurrentRunBinding(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home := panelHome(t)
	root, f, run := panelRun(t, home)
	run, err := f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	server, _ := startDomServer(t, Backend{Application: testDependencies(), Root: root, Home: home}, nil)
	window, err := server.NewWindow(root, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	first, status := readRequirementHTTP(t, server, window.ID, run.RunID)
	if status != 200 || first.Content != panelRequirement || first.Intake {
		t.Fatalf("run requirement = %d %+v", status, first)
	}
	request, err := f.PrepareCurrentControl(app.ControlInput{Request: workflow.ControlRequestRequirementChange})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.SubmitConversationControl(host.Call{}, request); err != nil {
		t.Fatal(err)
	}
	frozen, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	document := panelRequirement + "\n## 技术方案\n\n当前绑定的方案。\n"
	putJSON(t, filepath.Join(root, "requirements.md"), document)
	work := make([]app.WorkChoice, len(frozen.RequirementWork))
	for i := range work {
		work[i] = app.WorkChoice{Disposition: workflow.RequirementWorkCarry, Reason: "unchanged command behavior"}
	}
	pkg, err := f.PrepareCurrentControl(app.ControlInput{Request: workflow.ControlRequestRequirementChange, Ask: 1, Requirement: &app.RequirementChangeInput{
		Classification: workflow.RequirementClassificationPreserved,
		Work:           work,
		Impact:         workflow.RequirementImpact{ChangedItems: []string{"The technical approach is documented."}, CarryReasons: []string{"Existing work remains applicable."}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	// The edited document is shown against the still confirmed binding
	// until the user's decision adopts it.
	if before, status := readRequirementHTTP(t, server, window.ID, run.RunID); status != 200 || before.Source != first.Source || before.Content != document || before.BoundRevision != first.BoundRevision || before.Revision == before.BoundRevision {
		t.Fatalf("unconfirmed candidate replaced the active binding: %d %+v", status, before)
	}
	// One conversation submission binds and adopts the complete revision.
	if _, _, err := f.SubmitConversationControl(host.Call{}, pkg); err != nil {
		t.Fatal(err)
	}
	updated, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	if updated.IntakeConfirmationReceipt.RequirementRevision == run.IntakeConfirmationReceipt.RequirementRevision || len(updated.PendingAsks) != 0 {
		t.Fatal("fixture did not accept the new material binding")
	}
	current, status := readRequirementHTTP(t, server, window.ID, run.RunID)
	if status != 200 || current.Source != "requirements.md" || current.Content != document || current.Revision != current.BoundRevision || current.BoundRevision == first.BoundRevision {
		t.Fatalf("reader did not follow current confirmed binding: %d %+v", status, current)
	}
	putJSON(t, filepath.Join(root, "requirements.md"), document+"\nLatest external edit.\n")
	external, status := readRequirementHTTP(t, server, window.ID, run.RunID)
	if status != 200 || external.Content != document+"\nLatest external edit.\n" || external.BoundRevision != current.BoundRevision || external.Revision == current.Revision {
		t.Fatal("same-run external edit was missed or silently confirmed")
	}
}

func TestPanelDOMRequirementReader(t *testing.T) {
	if testkit.RunLimitedNativePackageTest(t, browserSlots) {
		return
	}
	browser := panelBrowser(t)
	// A run window reads its bound requirement while the file changes; an
	// intake window ends its selection once its own material changes.
	home := panelHome(t)
	root, f, run := panelRun(t, home)
	document := panelRequirement + "\n## 技术方案\n\n" + strings.Repeat("方案细节与完整内容。\n", 160) + "\n```json\n{\"long\":\"" + strings.Repeat("value", 150) + "\"}\n```\n<div>原始HTML只作为文本</div>\n"
	changes := func(next http.Handler) http.Handler {
		mux := http.NewServeMux()
		mux.HandleFunc("POST /__document", func(w http.ResponseWriter, r *http.Request) {
			data, _ := io.ReadAll(r.Body)
			if string(data) == "missing" {
				_ = os.Remove(filepath.Join(root, "requirements.md"))
			} else {
				_ = os.WriteFile(filepath.Join(root, "requirements.md"), []byte(document+string(data)), 0600)
			}
			w.WriteHeader(http.StatusNoContent)
		})
		mux.Handle("/", next)
		return mux
	}
	server, _ := startDomServer(t, Backend{Application: testDependencies(), Root: root, Home: home}, nil, domProbeMiddleware(t, requirementReaderProbe), changes)
	for _, width := range []int{1440, 390} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			putJSON(t, filepath.Join(root, "requirements.md"), document)
			window, err := server.NewWindow(root, "", run.RunID, "")
			if err != nil {
				t.Fatal(err)
			}
			keepDomWindowAlive(t, server, window.ID)
			dump := cdpDOM(t, browser, window.URL, width, 900)
			t.Log(dump)
			domResults(t, dump)
		})
	}
	if after, err := f.Show(); err != nil || !reflect.DeepEqual(after.IntakeConfirmationReceipt, run.IntakeConfirmationReceipt) {
		t.Fatal("reader changed the confirmed requirement binding", err)
	}
}

func TestPanelDOMRequirementRunSelection(t *testing.T) {
	if testkit.RunLimitedNativePackageTest(t, browserSlots) {
		return
	}
	browser := panelBrowser(t)
	home := panelHome(t)
	root, _, _ := panelRun(t, home)
	putJSON(t, filepath.Join(root, "alternate-requirements.md"), panelRequirement+"\n## 技术方案\n\n另一份独立绑定的方案。\n")
	panelGit(t, root, "add", "alternate-requirements.md")
	panelGit(t, root, "-c", "user.name=Panel Test", "-c", "user.email=panel@example.test", "commit", "-m", "Record alternate requirement")
	admission, _ := panelAdmission(t, root, "alternate-target", host.Claude)
	_, _, err := startPanelRun(t, app.StartOptions{Root: root, Configuration: "工作",
		Request: app.StartRequest{RunID: "alternate-run", Provider: host.Claude, VCS: "git", BaseSnapshot: panelGit(t, root, "rev-parse", "HEAD"), DefinitionSource: app.DefaultDefinitionSource,
			DefinitionDigest: definition.WorkflowDefinitionDigest, IntakeConfirmationReceipt: panelReceipt(root, "alternate-requirements.md")}, Admission: admission, Capacity: 2})
	if err != nil {
		t.Fatal(err)
	}
	server, _ := startDomServer(t, Backend{Application: testDependencies(), Root: root, Home: home}, nil, domProbeMiddleware(t, requirementRunSelectionProbe))
	window, err := server.NewWindow(root, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	keepDomWindowAlive(t, server, window.ID)
	dump := cdpDOM(t, browser, window.URL, 1440, 900)
	t.Log(dump)
	domResults(t, dump)
}

const requirementRunSelectionProbe = `
(async () => {
const results = [], q = selector => document.querySelector(selector);
const ok = (name, condition) => results.push((condition ? "PASS " : "FAIL ") + name);
const wait = async condition => { for (let i = 0; i < 180; i++) { if (condition()) return true; await new Promise(r => setTimeout(r, 50)); } return false; };
const choose = id => { q("#runSel").value = id; q("#runSel").dispatchEvent(new Event("change", {bubbles:true})); };
await wait(() => state && state.runs.length === 2 && work);
q("#requirementBtn").click();
choose("panel-run");
await wait(() => q("#requirementSource").textContent === "requirements.md");
const first = await (await fetch("/api/requirement?window=" + BOOT.window + "&runId=panel-run")).json();
ok("selected flow reads its exact backend binding", q("#requirementContent").textContent === first.content);
choose("alternate-run");
await wait(() => q("#requirementContent").textContent.includes("另一份独立绑定"));
ok("switching flows replaces the full document and source", q("#requirementSource").textContent === "alternate-requirements.md" && q("#requirementContent").textContent.includes("另一份独立绑定"));
let release;
const get = api.get;
api.get = async path => { const value = await get(path); return path.includes("runId=panel-run") ? new Promise(resolve => { release = () => resolve(value); }) : value; };
choose("panel-run"); await wait(() => !!release);
choose("alternate-run"); await wait(() => q("#requirementContent").textContent.includes("另一份独立绑定"));
release(); await new Promise(r => setTimeout(r, 50));
ok("slow previous flow cannot replace the selected flow", q("#requirementSource").textContent === "alternate-requirements.md" && q("#requirementContent").textContent.includes("另一份独立绑定"));
api.get = get;
choose(""); await wait(() => q("#requirementStatus").textContent.includes("配置库视图"));
ok("library does not inherit the last flow document", !q("#requirementContent").textContent);
choose("alternate-run"); await wait(() => q("#requirementContent").textContent.includes("另一份独立绑定"));
api.get = async path => { const value = await get(path); return path.startsWith("/api/requirement") ? new Promise(resolve => { release = () => resolve(value); }) : value; };
release = null; const delayed = loadRequirement(); await wait(() => !!release);
gone = true; showClosed("窗口会话已结束。"); release(); await delayed;
ok("reply after closing safely preserves the ended window", !q("#requirementPanel") && document.body.textContent === "窗口会话已结束。");
const output = document.createElement("pre"); output.id = "domresult"; output.textContent = "RESULT\n" + results.join("\n") + "\nEND"; document.body.appendChild(output);
})().catch(error => { const output = document.createElement("pre"); output.id = "domresult"; output.textContent = "RESULT\nFAIL requirement selection: " + error.stack + "\nEND"; document.body.appendChild(output); });
`

const requirementReaderProbe = `
(async () => {
const results = [], q = selector => document.querySelector(selector);
const ok = (name, condition) => results.push((condition ? "PASS " : "FAIL ") + name);
const wait = async condition => { for (let i = 0; i < 180; i++) { if (condition()) return true; await new Promise(r => setTimeout(r, 50)); } return false; };
await wait(() => state && work);
const draft = JSON.stringify(work), revisions = JSON.stringify(baselineRev);
q("#requirementBtn").click();
await wait(() => q("#requirementContent").textContent.includes("原始HTML"));
const content = q("#requirementContent"), panel = q("#requirementPanel");
const actual = await (await fetch("/api/requirement?window=" + BOOT.window + "&runId=" + runID)).json();
ok("real backend HTTP document arrives in UI without truncation", content.textContent === actual.content && actual.content.length > 2000);
ok("HTML is inert text", !content.querySelector("div") && content.textContent.includes("<div>"));
ok("unconfirmed file version is identified", q("#requirementStatus").textContent.includes("此版本尚未确认"));
ok("reader has named controls and selectable body", q("#requirementBtn").getAttribute("aria-expanded") === "true" && document.activeElement === q("#requirementClose") && getComputedStyle(content).userSelect === "text");
const rect = panel.getBoundingClientRect(), close = q("#requirementClose").getBoundingClientRect();
ok("reader and close fit viewport including narrow screens", rect.left >= 0 && rect.right <= innerWidth + 1 && close.right <= innerWidth && close.top >= 0 && close.bottom <= innerHeight && document.documentElement.scrollWidth <= innerWidth);
ok("long JSON wraps inside reader", content.scrollWidth <= content.clientWidth + 1 && content.scrollHeight > content.clientHeight);
content.scrollTop = 350;
const position = content.scrollTop, node = content.firstChild;
await poll();
ok("unchanged polls retain DOM and reading position", content.firstChild === node && content.scrollTop === position);
document.dispatchEvent(new KeyboardEvent("keydown", { key:"Escape", bubbles:true }));
ok("Escape closes and restores focus", panel.hidden && document.activeElement === q("#requirementBtn") && q("#requirementBtn").getAttribute("aria-expanded") === "false");
q("#requirementBtn").click();
await loadRequirement();
ok("reopening retains reading position", content.scrollTop === position && content.firstChild === node);
await fetch("/__document", {method:"POST", body:"\n外部新增方案。\n"});
await wait(() => content.textContent.includes("外部新增方案"));
ok("existing two-second polling updates file bytes", content.textContent.includes("外部新增方案") && q("#requirementStatus").textContent.includes("此版本尚未确认"));
ok("changed content retains scroll and leaves draft untouched", content.scrollTop === position && JSON.stringify(work) === draft && JSON.stringify(baselineRev) === revisions);
await fetch("/__document", {method:"POST", body:"missing"});
await loadRequirement();
ok("missing file is local readable error", q("#requirementStatus").textContent.includes("读取失败") && !content.textContent && !!q("#cfgTitle"));
await fetch("/__document", {method:"POST", body:"\n已恢复全文。\n"});
await loadRequirement();
ok("file restoration recovers in the same sidebar", content.textContent.includes("已恢复全文"));
// Delayed replies exercise the reader's context guard independently of server timing.
const get = api.get, oldRun = runID;
let release;
api.get = path => path.startsWith("/api/requirement") ? new Promise(resolve => { release = resolve; }) : get(path);
const delayed = loadRequirement();
runID = ""; syncRequirementContext();
release(actual); await delayed;
ok("late old-context response cannot populate library", !content.textContent && q("#requirementStatus").textContent.includes("配置库视图"));
api.get = get; runID = oldRun; syncRequirementContext();
await loadRequirement();
q("#requirementClose").click();
ok("close button is repeatable", panel.hidden);
q("#requirementBtn").click(); await loadRequirement();
const output = document.createElement("pre"); output.id = "domresult"; output.style.display = "none"; output.textContent = "RESULT\n" + results.join("\n") + "\nEND"; document.body.appendChild(output);
})().catch(error => { const output = document.createElement("pre"); output.id = "domresult"; output.textContent = "RESULT\nFAIL requirement reader: " + error.stack + "\nEND"; document.body.appendChild(output); });
`
