package panel

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/settings"
)

// fakeClock drives Server.sweep deterministically; Serve's own ticker reads
// the same s.now concurrently, so the field is mutex-guarded.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}
func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func startPanelServer(t *testing.T, b Backend) (*Server, *fakeClock, context.CancelFunc) {
	t.Helper()
	server, err := NewServer(b.Home)
	if err != nil {
		t.Fatal(err)
	}
	clock := &fakeClock{t: time.Now()}
	server.now = clock.now
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- server.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("server did not stop")
		}
	})
	return server, clock, cancel
}

func panelGet(t *testing.T, server *Server, path string) *http.Response {
	t.Helper()
	response, err := http.Get("http://" + server.Addr() + path)
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func serverPost(t *testing.T, server *Server, path, body string) *http.Response {
	t.Helper()
	request, err := http.NewRequest("POST", "http://"+server.Addr()+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Origin", "http://"+server.Addr())
	request.Header.Set("X-Formal-Gates-Token", server.token)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func bodyJSON(t *testing.T, r *http.Response) map[string]any {
	t.Helper()
	defer r.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(r.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

func intakeFixture(t *testing.T, root string) string {
	t.Helper()
	putJSON(t, filepath.Join(root, "requirements.md"), panelRequirement)
	candidate := filepath.Join(root, "intake-candidate.json")
	receipt := panelReceipt(root, "requirements.md")
	if err := facade.IdentifyIntake(&receipt); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(receipt)
	putJSON(t, candidate, string(data))
	return candidate
}

func selectionConfig(t *testing.T, root, home, name string) {
	t.Helper()
	cfg := settings.Configuration{FlowSelection: &settings.FlowSelection{Disabled: []string{"repair"}}}
	if _, err := settings.WriteConfiguration(root, home, "project", name, cfg, false, nil); err != nil {
		t.Fatal(err)
	}
}

func TestServerServesPageAssetsAndBootstrapUnderHostGuard(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	b := Backend{Root: t.TempDir(), Home: panelHome(t)}
	server, _, _ := startPanelServer(t, b)
	window, err := server.NewWindow(b.Root, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	request, _ := http.NewRequest("GET", window.URL, nil)
	request.Host = "elsewhere.test"
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusForbidden {
		t.Fatalf("foreign host page = %d", response.StatusCode)
	}
	response, err = http.Get(window.URL)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != http.StatusOK || !strings.Contains(string(body), window.ID) || !strings.Contains(string(body), server.token) {
		t.Fatalf("page missing escaped bootstrap: %d", response.StatusCode)
	}
	for _, asset := range []string{"/app.js", "/style.css"} {
		response, err = http.Get("http://" + server.Addr() + asset)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != http.StatusOK {
			t.Fatalf("%s = %d", asset, response.StatusCode)
		}
	}
	response = panelGet(t, server, "/?window=nosuchwindow")
	response.Body.Close()
	if response.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown window page = %d", response.StatusCode)
	}
}

func TestServerWindowWritesNeedOriginAndToken(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	b := Backend{Root: t.TempDir(), Home: panelHome(t)}
	server, _, _ := startPanelServer(t, b)
	window, err := server.NewWindow(b.Root, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"window":%q}`, window.ID)
	for _, path := range []string{"/api/window/heartbeat", "/api/window/close", "/api/window/select"} {
		request, _ := http.NewRequest("POST", "http://"+server.Addr()+path, strings.NewReader(body))
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != http.StatusForbidden {
			t.Fatalf("%s without origin/token = %d", path, response.StatusCode)
		}
	}
	response := serverPost(t, server, "/api/window/heartbeat", body)
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("valid heartbeat = %d", response.StatusCode)
	}
}

func TestServerIntakeSelectResolvesCallerAndClosesWindow(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home := panelHome(t)
	root := t.TempDir()
	candidate := intakeFixture(t, root)
	selectionConfig(t, root, home, "面板")
	server, _, _ := startPanelServer(t, Backend{Root: root, Home: home})
	window, err := server.NewWindow(root, candidate, "", "")
	if err != nil {
		t.Fatal(err)
	}
	shown := bodyJSON(t, panelGet(t, server, "/api/state?root="+root))
	expected, _ := json.Marshal(shown["revisions"])
	response := serverPost(t, server, "/api/window/select", fmt.Sprintf(`{"window":%q,"configuration":"面板","expected":%s}`, window.ID, expected))
	out := bodyJSON(t, response)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("select = %d %v", response.StatusCode, out)
	}
	select {
	case <-window.Done:
	default:
		t.Fatal("select did not resolve the waiter")
	}
	result := window.Result()
	if result.Status != "selected" || result.Configuration != "面板" || len(result.Disabled) == 0 {
		t.Fatalf("result = %+v", result)
	}
	closed := false
	if err := server.AttachWindowCloser(window.ID, func() error { closed = true; return nil }); err != nil || !closed {
		t.Fatalf("attach after close = %v closed=%v", err, closed)
	}
	response = serverPost(t, server, "/api/window/select", fmt.Sprintf(`{"window":%q,"configuration":"面板"}`, window.ID))
	response.Body.Close()
	if response.StatusCode == http.StatusOK {
		t.Fatal("select on a closed window was accepted")
	}
}

func TestServerSupersededIntakeResolvesButKeepsWindowOpen(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home := panelHome(t)
	root := t.TempDir()
	candidate := intakeFixture(t, root)
	selectionConfig(t, root, home, "面板")
	server, _, _ := startPanelServer(t, Backend{Root: root, Home: home})
	window, err := server.NewWindow(root, candidate, "", "")
	if err != nil {
		t.Fatal(err)
	}
	serverPost(t, server, "/api/window/heartbeat", fmt.Sprintf(`{"window":%q}`, window.ID)).Body.Close()
	if err := os.WriteFile(filepath.Join(root, "requirements.md"), []byte("# changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	server.sweep()
	<-window.Done
	result := window.Result()
	if result.Status != "superseded" {
		t.Fatalf("result = %+v", result)
	}
	response := panelGet(t, server, "/api/window?window="+window.ID)
	out := bodyJSON(t, response)
	if out["open"] != true || out["mode"] != "library" {
		t.Fatalf("superseded window = %v", out)
	}
}

func TestServerWindowReuseAndDistinctPaths(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	b := Backend{Root: t.TempDir(), Home: panelHome(t)}
	server, _, _ := startPanelServer(t, b)
	first, _ := server.NewWindow(b.Root, "/abs/intake-a.json", "", "")
	again, _ := server.NewWindow(b.Root, "/abs/intake-a.json", "", "")
	if again.ID != first.ID {
		t.Fatal("same intake path did not reuse the live window")
	}
	other, _ := server.NewWindow(b.Root, "/abs/intake-b.json", "", "")
	if other.ID == first.ID {
		t.Fatal("different intake path reused the window")
	}
	free, _ := server.NewWindow(b.Root, "", "", "")
	free2, _ := server.NewWindow(b.Root, "", "", "")
	if free.ID == first.ID || free.ID == other.ID || free2.ID == free.ID {
		t.Fatal("empty intake path did not create distinct library windows")
	}
}

func TestRunWindowIdentityAcrossProjectsAndSelection(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	otherRoot := t.TempDir()
	server, _, _ := startPanelServer(t, Backend{Root: root, Home: panelHome(t)})
	first, err := server.NewWindow(root, "", "same-run", "")
	if err != nil {
		t.Fatal(err)
	}
	again, err := server.NewWindow(root, "", "same-run", "")
	if err != nil || first.ID != again.ID {
		t.Fatalf("same run not reused: %v", err)
	}
	other, err := server.NewWindow(otherRoot, "", "same-run", "")
	if err != nil || first.ID == other.ID {
		t.Fatalf("projects shared a window: %v", err)
	}
	library, err := server.NewWindow(root, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	switchRun := func(window, run string) int {
		response := serverPost(t, server, "/api/window/run", fmt.Sprintf(`{"window":%q,"runId":%q}`, window, run))
		defer response.Body.Close()
		return response.StatusCode
	}
	if got := switchRun(library.ID, "same-run"); got != http.StatusConflict {
		t.Fatalf("duplicate selection: %d", got)
	}
	if got := switchRun(first.ID, ""); got != http.StatusOK {
		t.Fatalf("release run: %d", got)
	}
	if got := switchRun(library.ID, "same-run"); got != http.StatusOK {
		t.Fatalf("select run: %d", got)
	}
	again, err = server.NewWindow(root, "", "same-run", "")
	if err != nil || again.ID != library.ID {
		t.Fatalf("selected run not reused: %v", err)
	}
	if got := switchRun(other.ID, "same-run"); got != http.StatusOK {
		t.Fatalf("other project conflict: %d", got)
	}
}

func TestWindowBusinessIdentityKeepsOriginalPackage(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, mode := range []string{"run", "intake"} {
		t.Run(mode, func(t *testing.T) {
			root, firstPackage, secondPackage := t.TempDir(), t.TempDir(), t.TempDir()
			server, _, _ := startPanelServer(t, Backend{Root: root, Home: panelHome(t)})
			intake, run := "", "same-run"
			if mode == "intake" {
				intake, run = filepath.Join(root, "candidate.json"), ""
			}
			first, err := server.NewWindow(root, intake, run, firstPackage)
			if err != nil {
				t.Fatal(err)
			}
			var callers sync.WaitGroup
			for _, target := range []string{firstPackage, secondPackage, ""} {
				callers.Add(1)
				go func() {
					defer callers.Done()
					window, err := server.NewWindow(root, intake, run, target)
					if err != nil || window.ID != first.ID {
						t.Errorf("same business identity opened another window: %s %v", window.ID, err)
					}
				}()
			}
			callers.Wait()
			canonical, err := CanonicalRoot(firstPackage)
			if err != nil || first.session.packageRoot != canonical {
				t.Fatal("reuse changed original installed context", first.session.packageRoot, err)
			}
			if mode == "run" {
				response := serverPost(t, server, "/api/window/run", fmt.Sprintf(`{"window":%q,"runId":%q}`, first.ID, run))
				response.Body.Close()
				if response.StatusCode != http.StatusOK {
					t.Fatal("reselecting the current run was rejected", response.StatusCode)
				}
			}
			other, err := server.NewWindow(t.TempDir(), intake, run, secondPackage)
			if err != nil || other.ID == first.ID {
				t.Fatal("different projects shared a window", err)
			}
			library, err := server.NewWindow(root, "", "", firstPackage)
			if err != nil {
				t.Fatal(err)
			}
			anotherLibrary, err := server.NewWindow(root, "", "", secondPackage)
			if err != nil || library.ID == anotherLibrary.ID || first.ID == library.ID || first.ID == anotherLibrary.ID {
				t.Fatal("independent library windows were reused", err)
			}
			server.closeWindow(first.session, Result{Status: "closed"})
			reopened, err := server.NewWindow(root, intake, run, secondPackage)
			secondCanonical, canonicalErr := CanonicalRoot(secondPackage)
			if err != nil || canonicalErr != nil || reopened.ID == first.ID || reopened.session.packageRoot != secondCanonical {
				t.Fatal("reopening did not bind the new window context", err, canonicalErr)
			}
		})
	}
}

func TestServerHeartbeatKeepsUnselectedIntakeOpen(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home := panelHome(t)
	root := t.TempDir()
	candidate := intakeFixture(t, root)
	selectionConfig(t, root, home, "面板")
	if _, err := settings.UseConfiguration(root, home, "project", "面板", nil); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(candidate)
	if err != nil {
		t.Fatal(err)
	}
	server, clock, _ := startPanelServer(t, Backend{Root: root, Home: home})
	window, err := server.NewWindow(root, candidate, "", "")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 720; i++ {
		clock.advance(10 * time.Second)
		response := serverPost(t, server, "/api/window/heartbeat", fmt.Sprintf(`{"window":%q}`, window.ID))
		response.Body.Close()
		if response.StatusCode != http.StatusOK {
			t.Fatalf("heartbeat %d = %d", i, response.StatusCode)
		}
		server.sweep()
	}
	select {
	case <-window.Done:
		t.Fatalf("healthy unselected window ended: %+v", window.Result())
	default:
	}
	if result := window.Result(); result.Status != "" || result.Configuration != "" {
		t.Fatalf("unsolicited selection: %+v", result)
	}
	after, err := os.ReadFile(candidate)
	if err != nil || string(after) != string(before) {
		t.Fatalf("unselected receipt changed: %v", err)
	}
	response := panelGet(t, server, "/api/window?window="+window.ID)
	if out := bodyJSON(t, response); out["open"] != true {
		t.Fatalf("healthy window = %v", out)
	}
	clock.advance(heartbeatExpiry + time.Second)
	server.sweep()
	<-window.Done
	if result := window.Result(); result.Status != "cancelled" || result.Configuration != "" {
		t.Fatalf("lost intake = %+v", result)
	}
}

func TestServerLibraryHeartbeatLossClosesWindow(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	server, clock, _ := startPanelServer(t, Backend{Root: root, Home: panelHome(t)})
	window, err := server.NewWindow(root, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 36; i++ {
		clock.advance(10 * time.Second)
		serverPost(t, server, "/api/window/heartbeat", fmt.Sprintf(`{"window":%q}`, window.ID)).Body.Close()
		server.sweep()
	}
	response := panelGet(t, server, "/api/window?window="+window.ID)
	if out := bodyJSON(t, response); out["open"] != true {
		t.Fatalf("healthy library = %v", out)
	}
	clock.advance(heartbeatExpiry + time.Second)
	server.sweep()
	<-window.Done
	if result := window.Result(); result.Status != "closed" {
		t.Fatalf("lost library = %+v", result)
	}
}

func TestServerCloseEndpointCancelsIntakeWaiter(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home := panelHome(t)
	root := t.TempDir()
	candidate := intakeFixture(t, root)
	server, _, _ := startPanelServer(t, Backend{Root: root, Home: home})
	window, _ := server.NewWindow(root, candidate, "", "")
	serverPost(t, server, "/api/window/close", fmt.Sprintf(`{"window":%q}`, window.ID)).Body.Close()
	<-window.Done
	if r := window.Result(); r.Status != "cancelled" {
		t.Fatalf("close result = %+v", r)
	}
}

func TestServerContextShutdownClosesWindowsAndListener(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	b := Backend{Root: t.TempDir(), Home: panelHome(t)}
	server, err := NewServer(b.Home)
	if err != nil {
		t.Fatal(err)
	}
	clock := &fakeClock{t: time.Now()}
	server.now = clock.now
	window, _ := server.NewWindow(b.Root, "", "", "")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- server.Serve(ctx) }()
	cancel()
	if err := <-done; err == nil {
		t.Fatal("serve returned nil on context cancel")
	}
	<-window.Done
	if r := window.Result(); r.Status != "closed" {
		t.Fatalf("shutdown result = %+v", r)
	}
	response, err := http.Get(window.URL)
	if err == nil {
		response.Body.Close()
		t.Fatal("listener survived shutdown")
	}
}

// TestPanelPreviewServer is a manual launcher for local browser rendering
// checks: PANEL_PREVIEW=1 go test ./internal/panel -run TestPanelPreviewServer
// prints window URLs and blocks until the test is killed.
func TestPanelPreviewServer(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	if os.Getenv("PANEL_PREVIEW") == "" {
		t.Skip("preview launcher")
	}
	home := t.TempDir()
	root := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	candidate := intakeFixture(t, root)
	selectionConfig(t, root, home, "面板")
	server, err := NewServer(home)
	if err != nil {
		t.Fatal(err)
	}
	library, err := server.NewWindow(root, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	intake, err := server.NewWindow(root, candidate, "", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("library %s", library.URL)
	t.Logf("intake %s", intake.URL)
	t.Logf("snapshot dir %s", root)
	fmt.Println("PREVIEW_LIBRARY=" + library.URL)
	fmt.Println("PREVIEW_INTAKE=" + intake.URL)
	if err := server.Serve(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestServerClientAbortLeavesWindowOpen(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	b := Backend{Root: t.TempDir(), Home: panelHome(t)}
	server, _, _ := startPanelServer(t, b)
	window, _ := server.NewWindow(b.Root, "", "", "")
	ctx, cancel := context.WithCancel(context.Background())
	request, _ := http.NewRequestWithContext(ctx, "GET", window.URL, nil)
	cancel()
	if _, err := http.DefaultClient.Do(request); err == nil {
		t.Fatal("cancelled request succeeded")
	}
	response := panelGet(t, server, "/api/window?window="+window.ID)
	out := bodyJSON(t, response)
	if out["open"] != true {
		t.Fatal("a dropped client connection closed the window")
	}
}

func TestResultNoticeNamesStatusReasonAndNextStep(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	if got := (Result{Status: "selected", Configuration: "x"}).Notice(); got != "" {
		t.Fatalf("selected notice = %q", got)
	}
	superseded := Result{Status: "superseded", Reason: "bound file changed"}.Notice()
	for _, want := range []string{"状态 superseded", "原因：bound file changed", "绑定材料已变化", "重新运行预检", "回到对话选择本次配置"} {
		if !strings.Contains(superseded, want) {
			t.Fatalf("superseded notice lacks %q: %q", want, superseded)
		}
	}
	cancelled := Result{Status: "cancelled", Reason: ReasonHeartbeatLost}.Notice()
	for _, want := range []string{"状态 cancelled", "原因：" + ReasonHeartbeatLost, "回到对话选择本次配置", "重新运行预检"} {
		if !strings.Contains(cancelled, want) {
			t.Fatalf("cancelled notice lacks %q: %q", want, cancelled)
		}
	}
	if strings.Contains(cancelled, "取代") {
		t.Fatalf("cancelled notice claims supersession: %q", cancelled)
	}
	if !strings.Contains(Result{Status: "closed"}.Notice(), "未提供原因") {
		t.Fatal("empty reason is not stated")
	}
}

func TestServerWindowEndsWithoutSelectionRecordReasons(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home := panelHome(t)
	root := t.TempDir()
	candidate := intakeFixture(t, root)
	server, clock, _ := startPanelServer(t, Backend{Root: root, Home: home})
	window, _ := server.NewWindow(root, candidate, "", "")
	serverPost(t, server, "/api/window/heartbeat", fmt.Sprintf(`{"window":%q}`, window.ID)).Body.Close()
	clock.advance(heartbeatExpiry + time.Second)
	server.sweep()
	<-window.Done
	if r := window.Result(); r.Status != "cancelled" || r.Reason != ReasonHeartbeatLost {
		t.Fatalf("heartbeat loss = %+v", r)
	}
	library, _ := server.NewWindow(root, "", "", "")
	serverPost(t, server, "/api/window/close", fmt.Sprintf(`{"window":%q}`, library.ID)).Body.Close()
	<-library.Done
	if r := library.Result(); r.Status != "closed" || r.Reason != ReasonWindowClosed {
		t.Fatalf("library close = %+v", r)
	}
}
