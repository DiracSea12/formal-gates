// The panel service uses a user-level kernel lock for ownership and a record
// that describes the live owner to delegates.
package panel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"formal-gates/internal/app"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"formal-gates/internal/coordination"
)

// Instance describes one live panel service to lifecycle clients. The lock,
// not this file, is ownership truth; a stale record is rewritten by the next
// owner while it holds the lock.
type Instance struct {
	PID   int    `json:"pid"`
	Addr  string `json:"addr"`
	Token string `json:"token"`
}

// WindowDescriptor is what /api/windows/open and PrepareService callers need
// to reach or reuse one panel window.
type WindowDescriptor struct {
	Window string `json:"window"`
	URL    string `json:"url"`
	Reused bool   `json:"reused"`
}

// CanonicalRoot normalizes a project root for singleton identity: absolute
// path plus symlink resolution where the platform supports it.
func CanonicalRoot(root string) (string, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		abs = resolved
	}
	if runtime.GOOS == "windows" {
		abs = strings.ToLower(abs)
	}
	return abs, nil
}

// instancePaths returns the machine-wide panel service lock and record. One
// panel serves every project for this OS user, so the identity never includes
// a project root.
func instancePaths() (lock, record string, err error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", "", err
	}
	dir := filepath.Join(cache, "formal-gates", "panel")
	return filepath.Join(dir, "panel-instance.lock"), filepath.Join(dir, "panel-instance.json"), nil
}

// ServiceHandle is one caller's view of the shared service: either the
// owner (Server non-nil) or a delegate that only holds the descriptor.
type ServiceHandle struct {
	Instance     Instance
	Server       *Server
	instancePath string
	unlock       func()
}

// Owned reports whether this process runs the service.
func (h *ServiceHandle) Owned() bool {
	return h.Server != nil
}

// Release is idempotent cleanup for an owner after its Serve loop returns:
// the record is removed only while this service still holds the lock.
func (h *ServiceHandle) Release() {
	if h.unlock == nil {
		return
	}
	if h.instancePath != "" {
		_ = os.Remove(h.instancePath)
	}
	h.unlock()
	h.unlock = nil
}

// PrepareService makes this process the machine-wide panel service owner, or
// waits for the descriptor of the live owner and returns a delegate handle.
// Lock contention is decided by the kernel: a held lock means a live owner is
// starting or serving, so delegates only wait for its record to become usable;
// if that owner dies before publishing one, the waiter takes the same lock and
// becomes the owner itself.
func PrepareService(ctx context.Context, home string, dependencies app.Dependencies) (*ServiceHandle, error) {
	lockPath, recordPath, err := instancePaths()
	if err != nil {
		return nil, err
	}
	unlock, err := coordination.AcquirePath(lockPath, "panel service")
	if err != nil {
		var held *coordination.LockHeldError
		if !errors.As(err, &held) {
			return nil, err
		}
		var instance Instance
		instance, unlock, err = waitOrAcquire(ctx)
		if err != nil {
			return nil, err
		}
		if unlock == nil {
			return &ServiceHandle{Instance: instance}, nil
		}
	}
	return ownService(home, unlock, recordPath, dependencies)
}

// ownService starts the in-process service under an already-held lock and
// publishes its descriptor record.
func ownService(home string, unlock func(), recordPath string, dependencies app.Dependencies) (*ServiceHandle, error) {
	server, err := NewServer(home, dependencies)
	if err != nil {
		unlock()
		return nil, err
	}
	handle := &ServiceHandle{
		Instance:     Instance{PID: os.Getpid(), Addr: server.Addr(), Token: server.token},
		Server:       server,
		instancePath: recordPath,
		unlock:       unlock,
	}
	// The lock is held, so any earlier record belongs to a dead owner of this
	// same service path; replace it, never another live owner's.
	body, err := json.Marshal(handle.Instance)
	if err != nil {
		server.listener.Close()
		unlock()
		return nil, err
	}
	if err := os.WriteFile(recordPath, body, 0o600); err != nil {
		server.listener.Close()
		unlock()
		return nil, err
	}
	return handle, nil
}

// waitOrAcquire waits for the live owner's descriptor. If the starting owner
// dies before its record becomes usable, the waiter acquires the same kernel
// lock itself and returns it — the caller then takes over through the normal
// owner path instead of waiting on a dead record forever.
func waitOrAcquire(ctx context.Context) (Instance, func(), error) {
	lockPath, recordPath, err := instancePaths()
	if err != nil {
		return Instance{}, nil, err
	}
	for {
		instance, err := readInstance(recordPath)
		if err == nil && instance.Addr != "" && instance.Token != "" && instanceReady(ctx, instance) {
			return instance, nil, nil
		}

		// A free lock means the starting owner is gone; the kernel decides.
		unlock, err := coordination.AcquirePath(lockPath, "panel service")
		if err == nil {
			return Instance{}, unlock, nil
		}
		var held *coordination.LockHeldError
		if !errors.As(err, &held) {
			return Instance{}, nil, err
		}
		select {
		case <-ctx.Done():
			return Instance{}, nil, fmt.Errorf("panel service instance was not ready: %w", ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// OpenWindowOn opens or reuses a window on an instance this process does not
// own, using the descriptor's loopback address and token.
func OpenWindowOn(ctx context.Context, instance Instance, root, intakePath, runID, packageRoot string) (WindowDescriptor, error) {
	return (&ServiceHandle{Instance: instance}).OpenWindow(ctx, root, intakePath, runID, packageRoot)
}

// instanceReady confirms the recorded process actually serves on its own
// address: the token-authenticated identity endpoint answers regardless of
// whether the project's configuration happens to parse right now, so a bad
// config file cannot masquerade as a dead service.
func instanceReady(ctx context.Context, instance Instance) bool {
	response, err := requestInstance(ctx, instance, "GET", "/api/instance", nil)
	if err != nil {
		return false
	}
	defer response.Body.Close()
	var identity struct {
		PID int `json:"pid"`
	}
	if response.StatusCode != http.StatusOK || json.NewDecoder(response.Body).Decode(&identity) != nil {
		return false
	}
	return identity.PID == instance.PID
}

// Serve runs the owned service until ctx ends, every window closes, or the
// empty-service grace expires; on return the record and lock are released.
func (h *ServiceHandle) Serve(ctx context.Context) error {
	defer h.Release()
	return h.Server.Serve(ctx)
}

// OpenWindow opens or reuses one window through the guarded lifecycle
// endpoint. The window is bound to its project root: the same run (or intake
// candidate) returns its existing window with Reused set, while library
// windows without either stay one-per-open.
func (h *ServiceHandle) OpenWindow(ctx context.Context, root, intakePath, runID, packageRoot string) (WindowDescriptor, error) {
	selected := packageRoot
	if selected != "" {
		var err error
		selected, err = CanonicalRoot(selected)
		if err != nil {
			return WindowDescriptor{}, err
		}
	}
	body, err := json.Marshal(map[string]string{"root": root, "intake": intakePath, "runId": runID, "packageRoot": selected})
	if err != nil {
		return WindowDescriptor{}, err
	}
	response, err := requestInstance(ctx, h.Instance, "POST", "/api/windows/open", body)
	if err != nil {
		return WindowDescriptor{}, err
	}
	defer response.Body.Close()
	var reply struct {
		WindowDescriptor
		Error string `json:"error"`
	}
	if err := json.NewDecoder(response.Body).Decode(&reply); err != nil {
		return WindowDescriptor{}, err
	}
	if response.StatusCode != http.StatusOK {
		return WindowDescriptor{}, fmt.Errorf("open window: %s", reply.Error)
	}
	return reply.WindowDescriptor, nil
}

var errUnknownWindow = errors.New("window status: unknown window")

// WaitWindowOn waits on the original session result without periodic polling.
func WaitWindowOn(ctx context.Context, instance Instance, id string) (bool, *Result, error) {
	return (&ServiceHandle{Instance: instance}).windowStatus(ctx, url.Values{"window": {id}, "wait": {"true"}})
}

func (h *ServiceHandle) windowStatus(ctx context.Context, query url.Values) (bool, *Result, error) {
	response, err := requestInstance(ctx, h.Instance, "GET", "/api/window?"+query.Encode(), nil)
	if err != nil {
		return false, nil, err
	}
	defer response.Body.Close()
	var view struct {
		Open   bool    `json:"open"`
		Result *Result `json:"result"`
		Error  string  `json:"error"`
	}
	if err := json.NewDecoder(response.Body).Decode(&view); err != nil {
		return false, nil, err
	}
	if response.StatusCode == http.StatusNotFound {
		return false, nil, errUnknownWindow
	}
	if response.StatusCode != http.StatusOK {
		return false, nil, fmt.Errorf("window status: %s", view.Error)
	}
	return view.Open, view.Result, nil
}

// openIntake identifies an intake on the live panel service. It neither starts
// a service nor opens a window; live is false when no panel is active.
func openIntake(ctx context.Context, root, intakePath string) (identity windowSelectRequest, instance Instance, live bool, err error) {
	identity.Root, err = CanonicalRoot(root)
	if err != nil {
		return identity, instance, false, err
	}
	if !filepath.IsAbs(intakePath) {
		intakePath = filepath.Join(identity.Root, intakePath)
	}
	identity.Intake, err = CanonicalRoot(intakePath)
	if err != nil {
		return identity, instance, false, err
	}
	_, recordPath, err := instancePaths()
	if err != nil {
		return identity, instance, false, err
	}
	instance, err = readInstance(recordPath)
	if errors.Is(err, os.ErrNotExist) {
		return identity, instance, false, nil
	}
	if err != nil {
		return identity, instance, false, err
	}
	return identity, instance, instanceReady(ctx, instance), nil
}

// WaitOpenIntake waits on an intake's open window, calling waiting before it
// does. The result is nil when the intake has no open window.
func WaitOpenIntake(ctx context.Context, root, intakePath string, waiting func()) (*Result, error) {
	identity, instance, live, err := openIntake(ctx, root, intakePath)
	if err != nil || !live {
		return nil, err
	}
	service := &ServiceHandle{Instance: instance}
	window := url.Values{"root": {identity.Root}, "intake": {identity.Intake}}
	_, result, err := service.windowStatus(ctx, window)
	if err == nil && result == nil {
		waiting()
		window.Set("wait", "true")
		_, result, err = service.windowStatus(ctx, window)
	}
	if errors.Is(err, errUnknownWindow) {
		return nil, nil
	}
	return result, err
}

// SelectOpenIntake closes an existing window for an already recorded choice.
func SelectOpenIntake(ctx context.Context, root, intakePath, configuration string) error {
	request, instance, live, err := openIntake(ctx, root, intakePath)
	if err != nil || !live {
		return err
	}
	request.Configuration = configuration
	body, err := json.Marshal(request)
	if err != nil {
		return err
	}
	response, err := requestInstance(ctx, instance, "POST", "/api/window/select", body)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		var reply struct {
			Error string `json:"error"`
		}
		if err := json.NewDecoder(response.Body).Decode(&reply); err != nil {
			return err
		}
		return fmt.Errorf("select open intake: %s", reply.Error)
	}
	return nil
}

func readInstance(path string) (Instance, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Instance{}, err
	}
	var instance Instance
	err = json.Unmarshal(data, &instance)
	return instance, err
}
func requestInstance(ctx context.Context, instance Instance, method, path string, body []byte) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, method, "http://"+instance.Addr+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	request.Host = instance.Addr
	request.Header.Set("X-Formal-Gates-Token", instance.Token)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Origin", "http://"+instance.Addr)
	}
	return http.DefaultClient.Do(request)
}
