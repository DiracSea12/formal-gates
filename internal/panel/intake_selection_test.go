package panel

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/settings"
)

func TestPanelSelectionBindsDisplayedConfiguration(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home, root := panelHome(t), t.TempDir()
	candidate := intakeFixture(t, root)
	selectionConfig(t, root, home, "面板")
	server, _, _ := startPanelServer(t, Backend{Application: testDependencies(), Root: root, Home: home})
	window, err := server.NewWindow(root, candidate, "", "")
	if err != nil {
		t.Fatal(err)
	}
	// This is the state read by the real panel before a concurrent settings edit.
	stateResponse := panelGet(t, server, "/api/state?root="+root)
	state := bodyJSON(t, stateResponse)
	expectedJSON, _ := json.Marshal(state["revisions"])
	t.Logf("display status=%d state=%v", stateResponse.StatusCode, state["revisions"])
	_, before, err := settings.LoadConfigurations(root, home)
	if err != nil {
		t.Fatal(err)
	}
	shown, err := settings.SelectConfiguration(before, "面板")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("displayed limits=%v", shown.Configuration.RoundLimits)
	_, err = settings.EditConfiguration(root, home, "project", "面板", nil, func(c *settings.Configuration) error {
		c.RoundLimits = map[string]int{"product-review": 7}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	response := serverPost(t, server, "/api/window/select", fmt.Sprintf(`{"window":%q,"configuration":"面板","expected":%s}`, window.ID, expectedJSON))
	result := bodyJSON(t, response)
	selection, checkErr := app.CheckIntakeSelection(root, candidate, "面板", "")
	t.Logf("POST status=%d result=%v currentSelection=%+v check=%v", response.StatusCode, result, selection, checkErr)
	if checkErr == nil {
		t.Fatal("configuration changed after display but panel wrote a valid selection and closed its waiter")
	}
}

func TestPanelCancellationWhileSelectionWaitsPreservesOriginalChoice(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, selected := range []bool{false, true} {
		t.Run(fmt.Sprint(selected), func(t *testing.T) {
			panelCancellationWhileSelectionWaits(t, selected)
		})
	}
}

func panelCancellationWhileSelectionWaits(t *testing.T, selected bool) {
	t.Helper()
	home, root := panelHome(t), t.TempDir()
	candidate := intakeFixture(t, root)
	selectionConfig(t, root, home, "面板")
	var original app.IntakeSelection
	if selected {
		var err error
		original, err = app.SelectIntake(context.Background(), root, candidate, "面板", func(app.IntakeSelection, settings.Effective, app.IntakePreview) error { return nil }, nil, home)
		if err != nil {
			t.Fatal(err)
		}
	}
	server, _, _ := startPanelServer(t, Backend{Application: testDependencies(), Root: root, Home: home})
	window, err := server.NewWindow(root, candidate, "", "")
	if err != nil {
		t.Fatal(err)
	}
	shown := bodyJSON(t, panelGet(t, server, "/api/state?root="+root))
	expectedJSON, _ := json.Marshal(shown["revisions"])
	unlock, err := settings.LockConfigurations(root, home)
	if err != nil {
		t.Fatal(err)
	}
	released := false
	defer func() {
		if !released {
			unlock()
		}
	}()
	done := make(chan struct{})
	go func() {
		defer close(done)
		r := serverPost(t, server, "/api/window/select", fmt.Sprintf(`{"window":%q,"configuration":"面板","expected":%s}`, window.ID, expectedJSON))
		t.Logf("select response status=%d body=%v", r.StatusCode, bodyJSON(t, r))
	}()
	deadline := time.Now().Add(5 * time.Second)
	waiting := false
	for time.Now().Before(deadline) {
		buf := make([]byte, 1<<20)
		n := runtime.Stack(buf, true)
		for _, stack := range strings.Split(string(buf[:n]), "\n\n") {
			if strings.Contains(stack, "app.SelectIntake(") && strings.Contains(stack, "settings.LockConfigurations(") {
				waiting = true
				t.Logf("blocked at configuration lock: %s", stack)
				break
			}
		}
		if waiting {
			break
		}
		runtime.Gosched()
	}
	if !waiting {
		t.Fatal("selection did not reach configuration lock")
	}
	closed := serverPost(t, server, "/api/window/close", fmt.Sprintf(`{"window":%q}`, window.ID))
	t.Logf("close status=%d body=%v", closed.StatusCode, bodyJSON(t, closed))
	unlock()
	released = true
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("select did not finish")
	}
	body, err := os.ReadFile(candidate)
	if err != nil {
		t.Fatal(err)
	}
	var receipt app.IntakeConfirmationReceipt
	if err = json.Unmarshal(body, &receipt); err != nil {
		t.Fatal(err)
	}
	evidence, readErr := os.ReadFile(filepath.Join(root, ".gates", "tmp", "intake-selection", receipt.IntakeID))
	current, checkErr := app.CheckIntakeSelection(root, candidate, "面板", "")
	t.Logf("window=%+v saved=%s read=%v validation=%v", window.Result(), evidence, readErr, checkErr)
	if selected {
		var saved app.IntakeSelection
		if readErr != nil || json.Unmarshal(evidence, &saved) != nil || saved != original || current != original || checkErr != nil {
			t.Fatal("cancelled window changed the original selection", string(evidence), current, readErr, checkErr)
		}
	} else if readErr == nil {
		t.Fatal("cancelled window still persisted selection after acquiring the configuration lock")
	}
	if result := window.Result(); result.Status != "cancelled" {
		t.Fatal("selection replaced cancellation", result)
	}
}

func TestPanelSelectionReusesChoiceAndClosesWindow(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home, root := panelHome(t), t.TempDir()
	candidate := intakeFixture(t, root)
	selectionConfig(t, root, home, "面板")
	server, _, _ := startPanelServer(t, Backend{Application: testDependencies(), Root: root, Home: home})
	window, err := server.NewWindow(root, candidate, "", "")
	if err != nil {
		t.Fatal(err)
	}
	closed := 0
	if err := server.attachWindowCloser(window.ID, func() error {
		closed++
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	choice, err := app.SelectIntake(context.Background(), root, candidate, "面板", func(app.IntakeSelection, settings.Effective, app.IntakePreview) error { return nil }, nil, home)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, ".gates", "tmp", "intake-selection", choice.IntakeID)
	original, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	shown := bodyJSON(t, panelGet(t, server, "/api/state?root="+root))
	expected, _ := json.Marshal(shown["revisions"])
	response := serverPost(t, server, "/api/window/select", fmt.Sprintf(`{"window":%q,"configuration":"面板","expected":%s}`, window.ID, expected))
	body := bodyJSON(t, response)
	if response.StatusCode != http.StatusOK {
		t.Fatal("same selected configuration failed", response.StatusCode, body)
	}
	current, err := app.CheckIntakeSelection(root, candidate, "面板", home)
	if err != nil || current != choice {
		t.Fatal("panel changed the original selection", current, err)
	}
	reused, err := os.Stat(path)
	if err != nil || !os.SameFile(original, reused) || !original.ModTime().Equal(reused.ModTime()) {
		t.Fatal("panel rewrote the original selection", err)
	}
	if result := window.Result(); result.Status != "selected" || result.Configuration != "面板" || !reflect.DeepEqual(result.Disabled, []string{"qa-blackbox", "qa-whitebox", "repair"}) || closed != 1 {
		t.Fatal("panel reuse lost its result or window closure", result, closed)
	}
	select {
	case <-window.session.done:
	default:
		t.Fatal("panel reuse left its waiter open")
	}
}

func TestPanelSelectionRequiresDisplayedRevisions(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home, root := panelHome(t), t.TempDir()
	candidate := intakeFixture(t, root)
	selectionConfig(t, root, home, "面板")
	server, _, _ := startPanelServer(t, Backend{Application: testDependencies(), Root: root, Home: home})
	window, err := server.NewWindow(root, candidate, "", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{"null", `{"project":""}`} {
		response := serverPost(t, server, "/api/window/select", fmt.Sprintf(`{"window":%q,"configuration":"面板","expected":%s}`, window.ID, expected))
		body := bodyJSON(t, response)
		if response.StatusCode != http.StatusBadRequest || !strings.Contains(fmt.Sprint(body["error"]), "both user and project revisions") {
			t.Fatal("incomplete displayed version was accepted", response.StatusCode, body)
		}
		if _, err := app.CheckIntakeSelection(root, candidate, "面板", ""); err == nil {
			t.Fatal("unversioned panel input minted selection")
		}
		if result := window.Result(); result.Status != "" {
			t.Fatal("invalid input resolved window", result)
		}
	}
	shown := bodyJSON(t, panelGet(t, server, "/api/state?root="+root))
	expected, _ := json.Marshal(shown["revisions"])
	response := serverPost(t, server, "/api/window/select", fmt.Sprintf(`{"window":%q,"configuration":"面板","expected":%s}`, window.ID, expected))
	body := bodyJSON(t, response)
	if response.StatusCode != http.StatusOK {
		t.Fatal("current displayed choice failed", response.StatusCode, body)
	}
	committed, err := app.CheckIntakeSelection(root, candidate, "面板", "")
	if err != nil {
		t.Fatal(err)
	}
	closed := serverPost(t, server, "/api/window/close", fmt.Sprintf(`{"window":%q}`, window.ID))
	closed.Body.Close()
	if result := window.Result(); result.Status != "selected" || result.Configuration != "面板" {
		t.Fatal("later close rewrote committed result", result)
	}
	current, err := app.CheckIntakeSelection(root, candidate, "面板", "")
	if err != nil || current != committed {
		t.Fatal("later close changed committed evidence", current, err)
	}
}

func TestPanelSelectSubmitsTheDisplayedConfigurationRevisions(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is unavailable for the embedded panel selection probe")
	}
	source, err := ui.ReadFile("ui/app.js")
	if err != nil {
		t.Fatal(err)
	}
	start := strings.Index(string(source), "async function doSelect() {")
	if start < 0 {
		t.Fatal("panel selection function is missing")
	}
	end := strings.Index(string(source)[start:], "\n$(\"#apply\")")
	if end < 0 {
		t.Fatal("panel selection function is missing")
	}
	script := `const calls=[];
const BOOT={window:"current-window"};
let editing="shown-config",closing=false;
 let state={revisions:{user:"new-user",project:"new-project"}},baselineRev={user:"shown-user",project:"shown-project"};
 const api={post:async(path,body)=>{
	calls.push({ path, body });
	return { result: { status: "selected" } };
 }};
 function showClosed(){}
 function toast(message){
	throw new Error(message);
 }
 function banner(){}
 function render(){}
 ` + string(source[start:start+end]) + `
(async () => {
	await doSelect();
	baselineRev = null;
	await doSelect();
	process.stdout.write(JSON.stringify(calls));
})().catch(e => {
	process.stderr.write(String(e));
	process.exit(1);
});
`
	output, err := exec.Command(node, "-e", script).CombinedOutput()
	if err != nil {
		t.Fatal("actual panel selection function failed", err, string(output))
	}
	var calls []struct {
		Path string              `json:"path"`
		Body windowSelectRequest `json:"body"`
	}
	if err := json.Unmarshal(output, &calls); err != nil {
		t.Fatal(err, string(output))
	}
	if len(calls) != 2 {
		t.Fatal("selection request count", string(output))
	}
	for i, expected := range []map[string]string{{"user": "shown-user", "project": "shown-project"}, {"user": "new-user", "project": "new-project"}} {
		call := calls[i]
		if call.Path != "/api/window/select" || call.Body.Window != "current-window" || call.Body.Configuration != "shown-config" || !reflect.DeepEqual(call.Body.Expected, expected) {
			t.Fatal("selection lost its displayed input", string(output))
		}
	}
}

func TestIntakeSelectionDisplaysBoundVersionsAndStartupDecision(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal(err)
	}
	source, err := ui.ReadFile("ui/app.js")
	if err != nil {
		t.Fatal(err)
	}
	start := strings.Index(string(source), "function renderFooter() {")
	end := strings.Index(string(source)[start:], "async function doSelect() {")
	script := `
const fields = { "#msg": {}, "#apply": {}, "#save": { style: {} } };
const $ = id => fields[id];
const BOOT = { mode: "intake" };
let dirty = false, editing = "bound-config";
let state = { revisions: { project: "live-config-version" } }, baselineRev = { project: "shown-config-version" };
let winInfo = { solutionSource: "solution.md", intake: { requirementSource: "requirements.md", requirementRevision: "requirement-version", solutionSource: "solution.md", solutionRevision: "solution-version" } };
function selectedRun() {
	return null;
}
` + string(source[start:start+end]) + `
 renderFooter();process.stdout.write(JSON.stringify(fields));`
	out, err := exec.Command(node, "-e", script).CombinedOutput()
	if err != nil {
		t.Fatal(err, string(out))
	}
	var fields map[string]map[string]any
	if err := json.Unmarshal(out, &fields); err != nil {
		t.Fatal(err)
	}
	message, _ := fields["#msg"]["textContent"].(string)
	versions, _ := fields["#msg"]["title"].(string)
	for _, value := range []string{"bound-config", "requirements.md", "solution.md", "启动"} {
		if !strings.Contains(message, value) {
			t.Fatal("selection did not display its original materials and startup meaning", message)
		}
	}
	for _, value := range []string{"requirement-version", "solution-version", "shown-config-version"} {
		if !strings.Contains(versions, value) {
			t.Fatal("selection lost a displayed version", versions)
		}
	}
	if strings.Contains(versions, "live-config-version") || strings.Contains(message, "确认开始") {
		t.Fatal("selection changed the displayed configuration or requested another decision", fields)
	}
}
