package panel

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/processowner"
)

// TestManagedBrowserWindowsAreIndependent launches two real managed browser
// windows on separate profiles, kills the first, and proves the second is
// untouched — the per-window profile and per-window owned process contract.
func TestManagedBrowserWindowsAreIndependent(t *testing.T) {
	if testkit.RunLimitedNativePackageTest(t, browserSlots) {
		return
	}
	visualPanelAvailable(t)
	browser, err := FindBrowser()
	if err != nil {
		t.Skipf("no managed browser on this host: %v", err)
	}
	launch := func(name string) *processowner.OwnedProcess {
		profile := filepath.Join(t.TempDir(), name)
		cmd, err := browser.LaunchBrowser("about:blank", profile)
		if err != nil {
			t.Fatalf("launch command %s: %v", name, err)
		}
		proc, err := processowner.StartOwnedProcess(cmd)
		if err != nil {
			t.Fatalf("start browser %s: %v", name, err)
		}
		return proc
	}
	first, second := launch("one"), launch("two")
	defer first.Stop()
	defer second.Stop()

	waitAlive := func(pid int) bool {
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			if processAlive(pid) {
				return true
			}
			time.Sleep(200 * time.Millisecond)
		}
		return false
	}
	if !waitAlive(first.Cmd.Process.Pid) || !waitAlive(second.Cmd.Process.Pid) {
		t.Fatalf("browsers did not start: first alive=%v second alive=%v",
			processAlive(first.Cmd.Process.Pid), processAlive(second.Cmd.Process.Pid))
	}
	// Stop reports the killed browser's nonzero exit; death itself is the
	// invariant asserted below.
	_ = first.Stop()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && processAlive(first.Cmd.Process.Pid) {
		time.Sleep(100 * time.Millisecond)
	}
	if processAlive(first.Cmd.Process.Pid) {
		t.Fatal("first window browser survived its own stop")
	}
	if !processAlive(second.Cmd.Process.Pid) {
		t.Fatal("second window browser died when the first window closed")
	}
}

// processAlive answers whether pid names a live process without killing or
// attaching to it.
func processAlive(pid int) bool {
	if runtime.GOOS == "windows" {
		out, err := exec.Command("tasklist", "/FI", fmt.Sprintf("PID eq %d", pid), "/NH").Output()
		return err == nil && strings.Contains(string(out), strconv.Itoa(pid))
	}
	proc, err := os.FindProcess(pid)
	return err == nil && proc.Signal(syscall.Signal(0)) == nil
}

// TestManagedBrowserHeartbeatKeepsWindowOpen exercises the served page's
// actual heartbeats and owned browser cleanup after an explicit close.
func TestManagedBrowserHeartbeatKeepsWindowOpen(t *testing.T) {
	if testkit.RunLimitedNativePackageTest(t, browserSlots) {
		return
	}
	visualPanelAvailable(t)
	if _, err := FindBrowser(); err != nil {
		t.Skipf("no managed browser on this host: %v", err)
	}
	root, home := t.TempDir(), panelHome(t)
	server, err := NewServer(home, testDependencies())
	if err != nil {
		t.Fatal(err)
	}
	clock := &fakeClock{t: time.Now()}
	server.now = clock.now
	// Serve HTTP without the wall-clock sweep ticker so advancing the clock
	// cannot expire a window before the real browser sends its next heartbeat.
	httpServer := &http.Server{Handler: server.handler}
	done := make(chan error, 1)
	go func() {
		done <- httpServer.Serve(server.listener)
	}()
	t.Cleanup(func() {
		server.closeAll()
		httpServer.Close()
		if err := <-done; err != http.ErrServerClosed {
			t.Errorf("HTTP server: %v", err)
		}
	})
	requestBody, err := json.Marshal(map[string]string{"root": root, "intake": ""})
	if err != nil {
		t.Fatal(err)
	}
	response := serverPost(t, server, "/api/windows/open", string(requestBody))
	if response.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(response.Body)
		response.Body.Close()
		t.Fatalf("open window: %d %s", response.StatusCode, body)
	}
	var opened struct {
		Window string `json:"window"`
		URL    string `json:"url"`
	}
	if err := json.NewDecoder(response.Body).Decode(&opened); err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	server.mu.Lock()
	session := server.windows[opened.Window]
	server.mu.Unlock()
	if session == nil {
		t.Fatal("window did not register its session")
	}
	canonical, err := CanonicalRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	profile, err := browserProfileDir(canonical, opened.Window)
	if err != nil {
		t.Fatal(err)
	}
	waitHeartbeat := func(previous time.Time) {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			server.mu.Lock()
			seen, open := session.seen, session.open
			server.mu.Unlock()
			if !open {
				t.Fatal("live browser window closed")
			}
			if seen.After(previous) {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatal("served browser page did not heartbeat")
	}
	waitHeartbeat(time.Time{})
	previous := clock.now()
	clock.advance(10 * time.Minute)
	waitHeartbeat(previous)
	server.sweep()
	server.mu.Lock()
	open, result := session.open, session.result
	server.mu.Unlock()
	if !open || result != nil {
		t.Fatalf("healthy browser resolved: open=%v result=%+v", open, result)
	}
	if _, err := os.Stat(profile); err != nil {
		t.Fatalf("live browser profile missing: %v", err)
	}
	response = serverPost(t, server, "/api/window/close", fmt.Sprintf(`{"window":%q}`, opened.Window))
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("close = %d", response.StatusCode)
	}
	if result := session.outcome(); result.Status != "closed" || result.Configuration != "" {
		t.Fatalf("explicit close = %+v", result)
	}
	// The closer joins the owned browser before removing its profile.
	if _, err := os.Stat(profile); !os.IsNotExist(err) {
		t.Fatalf("browser profile survived explicit close: %v", err)
	}
}
