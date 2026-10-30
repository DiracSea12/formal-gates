package panel

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"formal-gates/internal/harness"
)

// Result is the resolved answer for one window's caller, stored in memory and
// readable by every waiter; the window itself may stay open afterwards.
type Result struct {
	Status        string   `json:"status"` // selected | cancelled | closed | superseded
	Configuration string   `json:"configuration,omitempty"`
	Disabled      []string `json:"disabled,omitempty"`
	Reason        string   `json:"reason,omitempty"`
}

// Reasons recorded when a window ends without a selection. The CLI notice and
// the MCP configure result both carry them verbatim.
const (
	ReasonHeartbeatLost  = "网页心跳丢失（窗口被关闭、浏览器崩溃或网页不再响应），窗口已自动结束"
	ReasonWindowClosed   = "窗口已被关闭"
	ReasonServiceStopped = "面板服务已停止"
	ReasonBrowserFailed  = "未能打开面板浏览器窗口"
)

// Notice explains a result that carries no selection, with the next step; a
// selection needs none and yields "".
func (r Result) Notice() string {
	if r.Status == "selected" {
		return ""
	}
	reason := r.Reason
	if reason == "" {
		reason = "未提供原因"
	}
	next := "请回到对话选择本次配置，或重新运行预检再打开面板；当前尚未批准配置选择或启动流程。"
	if r.Status == "superseded" {
		next = "绑定材料已变化或已被更新的预检取代，本次候选已失效；请重新运行预检生成新候选，或回到对话选择本次配置；当前尚未批准配置选择或启动流程。"
	}
	return fmt.Sprintf("配置选择面板结束但没有产生选择：状态 %s，原因：%s。%s", r.Status, reason, next)
}

// Window describes one browser session. Done closes when the caller's result
// resolves; Result reports it for any number of waiters.
type Window struct {
	ID      string
	URL     string
	Done    <-chan struct{}
	session *windowSession
}

// Result returns the resolved answer, or a zero Result while the window is
// still pending.
func (w Window) Result() Result {
	return w.session.outcome()
}

const (
	heartbeatInterval = 2 * time.Second
	heartbeatExpiry   = 15 * time.Second
	heartbeatGrace    = 30 * time.Second
)

type windowSession struct {
	server      *Server
	id          string
	root        string
	packageRoot string
	runID       string
	intakePath  string
	mode        string // intake | run | library
	created     time.Time
	seen        time.Time
	open        bool
	result      *Result
	done        chan struct{}
	closer      func() error
}

func (w *windowSession) outcome() Result {
	w.server.mu.Lock()
	defer w.server.mu.Unlock()
	if w.result == nil {
		return Result{}
	}
	return *w.result
}

// Server owns the loopback panel service and its browser windows. Window
// results and liveness live only in memory; the service carries no workflow
// authority of its own. One server serves every project, so the project is a
// per-window property rather than a service identity.
type Server struct {
	listener net.Listener
	token    string
	handler  http.Handler
	mu       sync.Mutex
	windows  map[string]*windowSession
	now      func() time.Time
	started  time.Time
	// emptyTimeout bounds a service with no windows so a spawned serve-only
	// owner cannot orphan when its caller disappears before opening one.
	emptyTimeout time.Duration
	// home locates the user's configuration for the projects windows serve.
	home string
}

// NewServer binds a loopback listener on an ephemeral port and mints a
// per-start secret token that guards writes.
func NewServer(home string) (*Server, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	token := make([]byte, 16)
	if _, err := rand.Read(token); err != nil {
		listener.Close()
		return nil, err
	}
	s := &Server{
		listener: listener,
		token:    hex.EncodeToString(token),
		windows:  map[string]*windowSession{},
		now:      time.Now,
		started:  time.Now(),
		home:     home,
	}
	h := &handler{home: home, host: listener.Addr().String(), token: s.token, server: s}
	mux := http.NewServeMux()
	h.registerRoutes(mux)
	h.registerWindowRoutes(mux)
	h.registerAssetRoutes(mux)
	s.handler = mux
	return s, nil
}

// Addr is the loopback host:port the service bound.
func (s *Server) Addr() string {
	return s.listener.Addr().String()
}

// SetEmptyTimeout makes a windowless service exit once no window was ever
// registered for the duration; zero keeps serving until ctx ends.
func (s *Server) SetEmptyTimeout(d time.Duration) {
	s.mu.Lock()
	s.emptyTimeout = d
	s.mu.Unlock()
}

// NewWindow reuses a live window for the same project and run or intake
// candidate, preserving its installed context. An empty pair opens a fresh
// library window.
func (s *Server) NewWindow(root, intakePath, runID, packageRoot string) (Window, error) {
	w, _, err := s.openWindow(root, intakePath, runID, packageRoot)
	return w, err
}

// openWindow registers or reuses a window and reports whether an existing
// live window answered the request.
func (s *Server) openWindow(root, intakePath, runID, packageRoot string) (Window, bool, error) {
	if strings.TrimSpace(root) == "" {
		return Window{}, false, fmt.Errorf("panel window requires a project root")
	}
	canonical, err := CanonicalRoot(root)
	if err != nil {
		return Window{}, false, err
	}
	root = canonical
	selected := ""
	if packageRoot != "" {
		selected, err = CanonicalRoot(packageRoot)
		if err != nil {
			return Window{}, false, err
		}
	}
	if _, err := projectBackend(s.home, root); err != nil {
		return Window{}, false, err
	}
	if intakePath != "" {
		if !filepath.IsAbs(intakePath) {
			intakePath = filepath.Join(root, intakePath)
		}
		intakePath, err = CanonicalRoot(intakePath)
		if err != nil {
			return Window{}, false, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if w := s.matchingWindowLocked(root, intakePath, runID); w != nil {
		return Window{ID: w.id, URL: s.windowURL(w.id), Done: w.done, session: w}, true, nil
	}
	id := make([]byte, 8)
	if _, err := rand.Read(id); err != nil {
		return Window{}, false, err
	}
	mode := "library"
	if runID != "" {
		mode = "run"
	} else if intakePath != "" {
		mode = "intake"
	}
	now := s.now()
	w := &windowSession{
		server:      s,
		id:          hex.EncodeToString(id),
		root:        root,
		packageRoot: selected,
		runID:       runID,
		intakePath:  intakePath,
		mode:        mode,
		created:     now,
		open:        true,
		done:        make(chan struct{}),
	}
	s.windows[w.id] = w
	return Window{ID: w.id, URL: s.windowURL(w.id), Done: w.done, session: w}, false, nil
}

// backend resolves the backend of the project and installed package the
// window serves.
func (w *windowSession) backend(home string) (Backend, error) {
	backend, err := projectBackend(home, w.root)
	backend.PackageRoot = w.packageRoot
	return backend, err
}

// matchingWindowLocked finds the live window for one business identity; the
// caller holds s.mu. Library windows have no shared business identity, and a
// reused window keeps the installed package it was opened with.
func (s *Server) matchingWindowLocked(root, intakePath, runID string) *windowSession {
	for _, w := range s.windows {
		if !w.open || w.root != root {
			continue
		}
		if runID != "" && w.runID == runID || runID == "" && w.runID == "" && intakePath != "" && w.intakePath == intakePath {
			return w
		}
	}
	return nil
}

func (s *Server) windowURL(id string) string {
	return "http://" + s.listener.Addr().String() + "/?window=" + id
}

// launchBrowser starts the service-owned managed browser for a freshly
// opened window and attaches its closer, so every window end — close,
// selection, heartbeat loss, or service shutdown — stops exactly
// that window's browser and removes its per-window profile directory.
// A reused window already has its browser; callers must not call this twice
// for one window.
func (s *Server) launchBrowser(w Window) error {
	browser, err := FindBrowser()
	if err != nil {
		return err
	}
	profile, err := BrowserProfileDir(w.session.root, w.ID)
	if err != nil {
		return err
	}
	cmd, err := browser.LaunchBrowser(w.URL, profile)
	if err != nil {
		return err
	}
	proc, err := harness.StartOwnedProcess(cmd)
	if err != nil {
		return err
	}
	if err := s.AttachWindowCloser(w.ID, func() error {
		return errors.Join(proc.Stop(), os.RemoveAll(profile))
	}); err != nil {
		return errors.Join(err, proc.Stop(), os.RemoveAll(profile))
	}
	return nil
}

// AttachWindowCloser associates a browser-process closer with one window.
// When the window is already closed the closer runs immediately.
func (s *Server) AttachWindowCloser(id string, close func() error) error {
	s.mu.Lock()
	w, known := s.windows[id]
	open := known && w.open
	if open {
		w.closer = close
	}
	s.mu.Unlock()
	if !known {
		return fmt.Errorf("unknown window %q", id)
	}
	if !open {
		return close()
	}
	return nil
}

// Serve runs the HTTP service and the window sweep until the context ends or
// every registered window has closed; shutdown closes owned windows and the
// listener.
func (s *Server) Serve(ctx context.Context) error {
	srv := &http.Server{Handler: s.handler}
	failed := make(chan error, 1)
	go func() {
		if err := srv.Serve(s.listener); err != http.ErrServerClosed {
			failed <- err
			return
		}
		failed <- nil
	}()
	ticker := time.NewTicker(heartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			s.closeAll()
			srv.Shutdown(context.Background())
			<-failed
			return ctx.Err()
		case err := <-failed:
			s.closeAll()
			srv.Close()
			return err
		case <-ticker.C:
			s.sweep()
			if s.allClosed() || s.emptyTimedOut() {
				srv.Shutdown(context.Background())
				<-failed
				return nil
			}
		}
	}
}

// allClosed reports whether at least one window was registered and every one
// has closed. A service with no windows keeps serving until its context ends.
func (s *Server) allClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.windows) == 0 {
		return false
	}
	for _, w := range s.windows {
		if w.open {
			return false
		}
	}
	return true
}

// emptyTimedOut reports a serve-only owner that never received a window
// before its startup grace expired.
func (s *Server) emptyTimedOut() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.emptyTimeout > 0 && len(s.windows) == 0 && s.now().Sub(s.started) > s.emptyTimeout
}

// resolveLocked records the caller's result exactly once; caller holds s.mu.
func (s *Server) resolveLocked(w *windowSession, res Result) {
	if w.result != nil {
		return
	}
	w.result = &res
	close(w.done)
}

// closeWindow resolves the result, marks the window closed, and runs the
// attached closer once. The caller must not hold s.mu.
func (s *Server) closeWindow(w *windowSession, result Result) {
	s.mu.Lock()
	if !w.open {
		s.mu.Unlock()
		return
	}
	w.open = false
	closer := w.closer
	s.resolveLocked(w, result)
	s.mu.Unlock()
	if closer != nil {
		closer()
	}
}

// sweep applies heartbeat expiry and intake freshness to
// every open window at the injectable clock.
func (s *Server) sweep() {
	now := s.now()
	s.mu.Lock()
	var expired []*windowSession
	var supersedeCheck []*windowSession
	for _, w := range s.windows {
		if !w.open {
			continue
		}
		base, limit := w.seen, heartbeatExpiry
		if w.seen.IsZero() {
			base, limit = w.created, heartbeatGrace
		}
		if now.Sub(base) > limit {
			expired = append(expired, w)
			continue
		}
		if w.mode == "intake" && w.result == nil {
			supersedeCheck = append(supersedeCheck, w)
		}
	}
	s.mu.Unlock()
	for _, w := range expired {
		s.closeWindow(w, s.endResult(w, "cancelled", ReasonHeartbeatLost))
	}
	for _, w := range supersedeCheck {
		backend, backendErr := w.backend(s.home)
		if backendErr != nil {
			continue
		}
		check, err := backend.CheckIntakeFreshness(w.intakePath)
		if err == nil && check.Superseded {
			s.mu.Lock()
			if w.open && w.result == nil {
				s.resolveLocked(w, Result{Status: "superseded", Reason: check.Reason})
				w.mode = "library"
			}
			s.mu.Unlock()
		}
	}
}

// endResult names the result for a window closing without a selection:
// cancelled while a configure caller waits on intake, closed otherwise.
func (s *Server) endResult(w *windowSession, intake, reason string) Result {
	s.mu.Lock()
	defer s.mu.Unlock()
	if w.mode == "intake" && w.result == nil {
		return Result{Status: intake, Reason: reason}
	}
	return Result{Status: "closed", Reason: reason}
}

// closeAll shuts every open window with the end result for its mode.
func (s *Server) closeAll() {
	s.mu.Lock()
	windows := make([]*windowSession, 0, len(s.windows))
	for _, w := range s.windows {
		if w.open {
			windows = append(windows, w)
		}
	}
	s.mu.Unlock()
	for _, w := range windows {
		s.closeWindow(w, s.endResult(w, "cancelled", ReasonServiceStopped))
	}
}

// session looks up one open window by id.
func (s *Server) session(id string) (*windowSession, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w, ok := s.windows[id]
	return w, ok && w.open
}
