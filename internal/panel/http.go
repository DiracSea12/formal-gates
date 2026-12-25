package panel

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"formal-gates/internal/installation"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/harness"
	"formal-gates/internal/settings"
)

//go:embed ui/index.html ui/app.js ui/style.css
var ui embed.FS

// configurationRequest is the typed body for POST /api/configurations.
type configurationRequest struct {
	Root      string                  `json:"root"`
	Operation string                  `json:"operation"`
	Scope     string                  `json:"scope"`
	Name      string                  `json:"name"`
	NewName   string                  `json:"newName"`
	Source    string                  `json:"source"`
	Overwrite bool                    `json:"overwrite"`
	Candidate *settings.Configuration `json:"candidate"`
	Expected  map[string]string       `json:"expected"`
	Node      string                  `json:"node"`
	Enabled   *bool                   `json:"enabled"`
}

// settingRequest is the typed body for POST /api/settings.
type settingRequest struct {
	programSelection
	Root     string            `json:"root"`
	Name     string            `json:"name"`
	Value    string            `json:"value"`
	Expected map[string]string `json:"expected"`
}

// gateRequest carries the opened source and revision for each gate mutation.
type gateRequest struct {
	Root      string            `json:"root"`
	Operation string            `json:"operation"`
	ID        string            `json:"id"`
	Layer     string            `json:"layer"`
	Path      string            `json:"path"`
	Layers    []string          `json:"layers"`
	Content   string            `json:"content"`
	Revision  string            `json:"revision"`
	Expected  map[string]string `json:"expected"`
}

type handler struct {
	host   string
	token  string
	server *Server
}

// NewHandler serves the panel API. Every request must carry the loopback Host
// this listener bound; writes additionally require the page Origin and the
// per-launch token so another site cannot drive the endpoints.

// projectBackend resolves one project's backend projection; the panel
// service itself is machine-wide.
func projectBackend(home, root string, dependencies app.Dependencies) (Backend, error) {
	if strings.TrimSpace(root) == "" {
		return Backend{}, fmt.Errorf("project root is required")
	}
	canonical, err := CanonicalRoot(root)
	if err != nil {
		return Backend{}, err
	}
	info, err := os.Stat(canonical)
	if err != nil {
		return Backend{}, err
	}
	if !info.IsDir() {
		return Backend{}, fmt.Errorf("project root is not a directory")
	}
	return Backend{Root: canonical, Home: home, Application: dependencies}, nil
}

// backendFor resolves the backend a request addresses. A window request binds
// its root and installed package to the original session; independent
// requests retain automatic admission.
func (h *handler) backendFor(root string, r *http.Request) (Backend, error) {
	backend, err := projectBackend(h.server.home, root, h.server.application)
	id := r.Header.Get("X-Formal-Gates-Window")
	if err != nil || id == "" {
		return backend, err
	}
	h.server.mu.Lock()
	defer h.server.mu.Unlock()
	window, known := h.server.windows[id]
	if !known || !window.open || window.root != backend.Root {
		return Backend{}, fmt.Errorf("unknown window or project root does not match window")
	}
	backend.PackageRoot = window.packageRoot
	return backend, nil
}

func (h *handler) registerRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/state", h.state)
	mux.HandleFunc("GET /api/gates", h.gates)
	mux.HandleFunc("POST /api/gates", h.gateEdit)
	mux.HandleFunc("GET /api/reviews", h.reviews)
	mux.HandleFunc("GET /api/execution-options", h.executionOptions)
	mux.HandleFunc("POST /api/configurations", h.configurations)
	mux.HandleFunc("POST /api/settings", h.settingsEdit)
}

func (h *handler) guardRead(w http.ResponseWriter, r *http.Request) bool {
	if r.Host != h.host {
		writeError(w, http.StatusForbidden, "request rejected")
		return false
	}
	return true
}

func (h *handler) guardWrite(w http.ResponseWriter, r *http.Request) bool {
	if !h.guardRead(w, r) {
		return false
	}
	if r.Header.Get("Origin") != "http://"+h.host || r.Header.Get("X-Formal-Gates-Token") != h.token {
		writeError(w, http.StatusForbidden, "request rejected")
		return false
	}
	return true
}

func decode(w http.ResponseWriter, r *http.Request, value any) bool {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return false
	}
	if err := harness.StrictDecode(body, value); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}

func writeError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
}

// fail maps owner errors to readable responses. Revision conflicts report 409
// after zero writes; an absent registered runtime reports 503 on the options
// endpoints instead of failing the library state.
func fail(w http.ResponseWriter, err error) {
	status := http.StatusBadRequest
	switch {
	case errors.Is(err, settings.ErrRevisionChanged), errors.Is(err, errGateChanged):
		status = http.StatusConflict
	case errors.Is(err, installation.ErrUnregisteredInstall):
		status = http.StatusServiceUnavailable
	}
	writeError(w, status, err.Error())
}

func revisionsPresent(expected map[string]string) bool {
	_, user := expected["user"]
	_, project := expected["project"]
	return user && project
}

func (h *handler) state(w http.ResponseWriter, r *http.Request) {
	if !h.guardRead(w, r) {
		return
	}
	backend, err := h.backendFor(r.URL.Query().Get("root"), r)
	if err != nil {
		fail(w, err)
		return
	}
	state, err := backend.State()
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, state)
}

func (h *handler) gates(w http.ResponseWriter, r *http.Request) {
	if !h.guardRead(w, r) {
		return
	}
	backend, err := h.backendFor(r.URL.Query().Get("root"), r)
	if err != nil {
		fail(w, err)
		return
	}
	gates, err := backend.Gates()
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, gates)
}

func (h *handler) gateEdit(w http.ResponseWriter, r *http.Request) {
	if !h.guardWrite(w, r) {
		return
	}
	var request gateRequest
	if !decode(w, r, &request) {
		return
	}
	backend, err := h.backendFor(request.Root, r)
	if err != nil {
		fail(w, err)
		return
	}
	var deletion GateDeletion
	path := request.Path
	switch request.Operation {
	case "create":
		path, err = backend.CreateGate(request.ID, request.Layers, request.Content)
	case "save":
		err = backend.SaveGate(request.ID, request.Layer, request.Path, request.Content, request.Revision)
	case "delete":
		if !revisionsPresent(request.Expected) {
			writeError(w, http.StatusBadRequest, "expected must carry both user and project revisions")
			return
		}
		deletion, err = backend.DeleteGate(request.ID, request.Layer, request.Path, request.Revision, request.Layers, request.Expected)
	default:
		writeError(w, http.StatusBadRequest, "unknown operation "+request.Operation)
		return
	}
	if err != nil {
		fail(w, err)
		return
	}
	if request.Operation == "delete" {
		writeJSON(w, map[string]any{"ok": true, "deletion": deletion})
		return
	}
	writeJSON(w, map[string]any{"ok": true, "revision": gateRevision([]byte(request.Content)), "path": path})
}

func (h *handler) executionOptions(w http.ResponseWriter, r *http.Request) {
	if !h.guardRead(w, r) {
		return
	}
	query := r.URL.Query()
	backend, err := h.backendFor(query.Get("root"), r)
	if err != nil {
		fail(w, err)
		return
	}
	options, err := backend.ExecutionDefaults(r.Context(), query.Get("runId"), app.ExecutionSelectionInput{
		Node:     query.Get("node"),
		Platform: query.Get("platform"),
		Model:    query.Get("model"),
		Effort:   query.Get("effort"),
		Refresh:  query.Get("refresh") == "1",
	})
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, struct {
		app.ExecutionOptions
		Inherited settings.ExecutionChoice `json:"inherited"`
	}{options, (settings.ExecutionChoice{Provider: options.Platform}).WithDefaults(options.Effective)})
}

func (h *handler) configurations(w http.ResponseWriter, r *http.Request) {
	if !h.guardWrite(w, r) {
		return
	}
	var request configurationRequest
	if !decode(w, r, &request) {
		return
	}
	if request.Operation == "" {
		writeError(w, http.StatusBadRequest, "operation is required")
		return
	}
	if request.Operation == "draft-node" {
		if _, err := h.backendFor(request.Root, r); err != nil {
			fail(w, err)
			return
		}
		if request.Candidate == nil || request.Enabled == nil {
			writeError(w, http.StatusBadRequest, "draft and enabled are required")
			return
		}
		candidate := request.Candidate
		if request.Node != "qa" && !slices.ContainsFunc(definition.ExecutionNodes(), func(node definition.FlowNode) bool { return node.ID == request.Node }) {
			writeError(w, http.StatusBadRequest, "unknown configuration node "+request.Node)
			return
		}
		candidate.SetFlowNodeEnabled(request.Node, *request.Enabled)
		writeJSON(w, map[string]any{"configuration": candidate, "enabledNodes": configurationEnabledNodes(*candidate)})
		return
	}
	if !revisionsPresent(request.Expected) {
		writeError(w, http.StatusBadRequest, "expected must carry both user and project revisions")
		return
	}
	backend, err := h.backendFor(request.Root, r)
	if err != nil {
		fail(w, err)
		return
	}
	created := ""
	switch request.Operation {
	case "save":
		if request.Candidate == nil {
			writeError(w, http.StatusBadRequest, "candidate is required for save")
			return
		}
		_, err = backend.Save(request.Scope, request.Name, *request.Candidate, request.Overwrite, request.Expected)
	case "copy":
		created, err = backend.Copy(request.Scope, request.Source, request.Expected)
	case "rename":
		_, err = backend.Rename(request.Scope, request.Name, request.NewName, request.Expected)
	case "delete":
		_, err = backend.Delete(request.Scope, request.Name, request.Expected)
	case "use":
		_, err = backend.Use(request.Name, request.Expected)
	default:
		writeError(w, http.StatusBadRequest, "unknown operation "+request.Operation)
		return
	}
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "name": created})
}

func (h *handler) settingsEdit(w http.ResponseWriter, r *http.Request) {
	if !h.guardWrite(w, r) {
		return
	}
	var request settingRequest
	if !decode(w, r, &request) {
		return
	}
	if request.Name == "" {
		writeError(w, http.StatusBadRequest, "name is required")
		return
	}
	if !revisionsPresent(request.Expected) {
		writeError(w, http.StatusBadRequest, "expected must carry both user and project revisions")
		return
	}
	backend, err := h.backendFor(request.Root, r)
	if err != nil {
		fail(w, err)
		return
	}
	effective, err := backend.EditPanelSetting(r.Context(), request.Name, request.Value, request.programSelection, request.Expected)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "revisions": effective.Revisions})
}

// Window request types carry the bodies and query
// for the window session endpoints.
type windowSelectRequest struct {
	Expected      map[string]string `json:"expected,omitempty"`
	Root          string            `json:"root,omitempty"`
	Intake        string            `json:"intake,omitempty"`
	Window        string            `json:"window"`
	Configuration string            `json:"configuration"`
}

type windowHeartbeatRequest struct {
	Window string `json:"window"`
}

type windowCloseRequest struct {
	Window string `json:"window"`
}

// registerWindowRoutes serves the embedded page, its assets, and the window
// session endpoints. The window id and service token reach the page through
// the escaped JSON bootstrap only; these endpoints expose no workflow control.
func (h *handler) registerWindowRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/instance", h.instanceIdentity)
	mux.HandleFunc("GET /api/window", h.windowGet)
	mux.HandleFunc("GET /api/requirement", h.requirement)
	mux.HandleFunc("POST /api/windows/open", h.windowOpen)
	mux.HandleFunc("POST /api/window/heartbeat", h.windowHeartbeat)
	mux.HandleFunc("POST /api/window/run", h.windowRun)
	mux.HandleFunc("POST /api/window/program-path", h.programPath)
	mux.HandleFunc("POST /api/window/select", h.windowSelect)
	mux.HandleFunc("POST /api/window/close", h.windowClose)
}

func (h *handler) requirement(w http.ResponseWriter, r *http.Request) {
	if !h.guardRead(w, r) {
		return
	}
	h.server.mu.Lock()
	session, known := h.server.windows[r.URL.Query().Get("window")]
	intake := ""
	if known {
		intake = session.intakePath
	}
	h.server.mu.Unlock()
	if !known {
		writeError(w, http.StatusNotFound, "unknown window")
		return
	}
	backend, err := session.backend(h.server.home)
	if err != nil {
		fail(w, err)
		return
	}
	document, err := backend.Requirement(intake, r.URL.Query().Get("runId"))
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, document)
}

// windowOpenRequest opens or reuses an editor window for a lifecycle client.
// It manages windows only; nothing here starts, resets, or drives a run.
type windowOpenRequest struct {
	PackageRoot string `json:"packageRoot,omitempty"`
	Root        string `json:"root"`
	Intake      string `json:"intake"`
	RunID       string `json:"runId"`
}

func (h *handler) windowOpen(w http.ResponseWriter, r *http.Request) {
	if !h.guardWrite(w, r) {
		return
	}
	var request windowOpenRequest
	if !decode(w, r, &request) {
		return
	}
	window, reused, err := h.server.openWindow(request.Root, request.Intake, request.RunID, request.PackageRoot)
	if err != nil {
		fail(w, err)
		return
	}
	// The service owns the managed browser: a fresh window launches one on
	// its own profile and attaches it to every window end; a reused window
	// keeps the browser it already has.
	if !reused {
		if err := h.server.launchBrowser(window); err != nil {
			h.server.closeWindow(window.session, Result{Status: "closed", Reason: ReasonBrowserFailed})
			writeError(w, http.StatusServiceUnavailable, openWindowErrorText(err))
			return
		}
	}
	writeJSON(w, map[string]any{"window": window.ID, "url": window.URL, "reused": reused})
}

// openWindowErrorText appends the non-panel settings path when the launch
// failed because no managed browser exists; any other failure keeps its own
// message.
func openWindowErrorText(err error) string {
	var unavailable *ErrBrowserUnavailable
	if !errors.As(err, &unavailable) {
		return err.Error()
	}
	return err.Error() + "; without the panel, per-node platform/model/effort can be set via: formal-gates settings set --execution-node <node> --platform <platform> --model <model> --effort <effort> (model and effort apply only when the platform reports them)"
}

// instance reports the serving process identity to a lifecycle client that
// already holds the record token; it answers regardless of configuration
// validity so a broken project config does not look like a dead service.
func (h *handler) instanceIdentity(w http.ResponseWriter, r *http.Request) {
	if !h.guardRead(w, r) {
		return
	}
	if r.Header.Get("X-Formal-Gates-Token") != h.token {
		writeError(w, http.StatusForbidden, "request rejected")
		return
	}
	writeJSON(w, map[string]any{"pid": os.Getpid()})
}

func (h *handler) windowGet(w http.ResponseWriter, r *http.Request) {
	if !h.guardRead(w, r) {
		return
	}
	query := r.URL.Query()
	h.server.mu.Lock()
	session := h.server.windows[query.Get("window")]
	if intake := query.Get("intake"); intake != "" {
		session = h.server.matchingWindowLocked(query.Get("root"), intake, "")
	}
	known := session != nil
	if known && query.Get("wait") == "true" && session.result == nil {
		h.server.mu.Unlock()
		select {
		case <-session.done:
		case <-r.Context().Done():
			return
		}
		h.server.mu.Lock()
	}
	view := map[string]any{}
	if known {
		view = map[string]any{
			"window":     session.id,
			"mode":       session.mode,
			"intakePath": session.intakePath,
			"open":       session.open,
			"result":     session.result,
		}
	}
	h.server.mu.Unlock()
	if !known {
		writeError(w, http.StatusNotFound, "unknown window")
		return
	}
	if intake, _ := view["intakePath"].(string); intake != "" {
		backend, err := session.backend(h.server.home)
		if err != nil {
			fail(w, err)
			return
		}
		check, err := backend.CheckIntakeFreshness(intake)
		if err != nil {
			fail(w, err)
			return
		}
		if !check.Superseded && check.Preview != nil {
			view["flow"] = check.Preview.Flow
			view["intake"] = check.Preview.IntakeCandidate
			view["solutionSource"] = check.Preview.SolutionSource
			view["baseline"] = vcs.ShortRevision(check.Preview.IntakeCandidate.BaseSnapshot)
		}
	}
	writeJSON(w, view)
}

func (h *handler) windowHeartbeat(w http.ResponseWriter, r *http.Request) {
	if !h.guardWrite(w, r) {
		return
	}
	var request windowHeartbeatRequest
	if !decode(w, r, &request) {
		return
	}
	h.server.mu.Lock()
	defer h.server.mu.Unlock()
	session, ok := h.server.windows[request.Window]
	if !ok || !session.open {
		writeError(w, http.StatusNotFound, "unknown window")
		return
	}
	session.seen = h.server.now()
	writeJSON(w, map[string]any{"ok": true})
}

// windowRun changes the run associated with a window while holding the same
// lock used to open and reuse windows.
func (h *handler) windowRun(w http.ResponseWriter, r *http.Request) {
	if !h.guardWrite(w, r) {
		return
	}
	var request struct {
		Window string `json:"window"`
		RunID  string `json:"runId"`
	}
	if !decode(w, r, &request) {
		return
	}
	h.server.mu.Lock()
	defer h.server.mu.Unlock()
	session, ok := h.server.windows[request.Window]
	if !ok || !session.open {
		writeError(w, http.StatusNotFound, "unknown window")
		return
	}
	if session.mode == "intake" {
		writeError(w, http.StatusConflict, "intake window cannot select a run")
		return
	}
	if other := h.server.matchingWindowLocked(session.root, "", request.RunID); other != nil && other != session {
		writeError(w, http.StatusConflict, "该 run 已在其他面板窗口打开")
		return
	}
	session.runID = request.RunID
	if request.RunID == "" {
		session.mode = "library"
	} else {
		session.mode = "run"
	}
	writeJSON(w, map[string]any{"ok": true})
}

// windowSelect runs the saved configuration through the intake checks. A
// superseded candidate resolves the caller's waiter; its page then shows the
// reason and stops, so the window ends at heartbeat expiry.
func (h *handler) windowSelect(w http.ResponseWriter, r *http.Request) {
	if !h.guardWrite(w, r) {
		return
	}
	var request windowSelectRequest
	if !decode(w, r, &request) {
		return
	}
	session, resolved, err := h.intakeWindow(request)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if session == nil || resolved != nil {
		writeJSON(w, map[string]any{"ok": true, "result": resolved})
		return
	}
	if request.Configuration == "" {
		writeError(w, http.StatusBadRequest, "configuration is required")
		return
	}
	supersede := func(reason string) {
		result := Result{Status: "superseded", Reason: reason}
		h.server.mu.Lock()
		h.server.resolveLocked(session, result)
		result = *session.result
		h.server.mu.Unlock()
		writeJSON(w, map[string]any{"ok": true, "result": result})
	}
	var selection app.IntakeSelection
	backend, err := session.backend(h.server.home)
	if err != nil {
		fail(w, err)
		return
	}
	var result Result
	if request.Intake != "" {
		selection, err = app.CheckIntakeSelection(backend.Root, session.intakePath, request.Configuration, backend.Home)
	} else {
		if !revisionsPresent(request.Expected) {
			writeError(w, http.StatusBadRequest, "expected must carry both user and project revisions")
			return
		}
		selection, err = app.SelectIntake(r.Context(), backend.Root, session.intakePath, request.Configuration, func(app.IntakeSelection, settings.Effective, app.IntakePreview) error {
			return nil
		}, func(choice app.IntakeSelection, configured settings.Configuration, write func() error) error {
			// The owner holds configuration and selection locks; the window mutex
			// orders cancellation against this choice and its selected result.
			if err := settings.CheckRevisions(backend.Root, backend.Home, request.Expected); err != nil {
				return err
			}
			h.server.mu.Lock()
			defer h.server.mu.Unlock()
			if !session.open || session.mode != "intake" || session.result != nil {
				return fmt.Errorf("intake window selection is no longer current")
			}
			if err := write(); err != nil {
				return err
			}
			result = selectedResult(choice.Configuration, configured)
			h.server.resolveLocked(session, result)
			return nil
		}, backend.Home)
	}

	if err != nil {
		if strings.HasPrefix(err.Error(), app.InvalidIntakeConfirmation) || os.IsNotExist(err) {
			supersede(err.Error())
			return
		}
		fail(w, err)
		return
	}
	if request.Intake != "" {
		_, options, err := settings.LoadConfigurations(backend.Root, backend.Home)
		if err != nil {
			fail(w, err)
			return
		}
		configured, err := settings.SelectConfiguration(options, selection.Configuration)
		if err != nil {
			fail(w, err)
			return
		}
		result = selectedResult(selection.Configuration, configured.Configuration)
	}
	h.server.closeWindow(session, result)
	writeJSON(w, map[string]any{"ok": true, "result": result})
}

// selectedResult reports a selected configuration and the nodes it switches off.
func selectedResult(name string, configuration settings.Configuration) Result {
	disabled := []string{}
	for _, node := range definition.ExecutionNodes() {
		if !node.Switchless && !configuration.FlowNodeRuns(node.ID) {
			disabled = append(disabled, node.ID)
		}
	}
	return Result{Status: "selected", Configuration: name, Disabled: disabled}
}

func (h *handler) windowClose(w http.ResponseWriter, r *http.Request) {
	if !h.guardWrite(w, r) {
		return
	}
	var request windowCloseRequest
	if !decode(w, r, &request) {
		return
	}
	session, ok := h.server.session(request.Window)
	if !ok {
		writeError(w, http.StatusNotFound, "unknown window")
		return
	}
	h.server.closeWindow(session, h.server.endResult(session, ReasonWindowClosed))
	writeJSON(w, map[string]any{"ok": true})
}

// registerAssetRoutes serves the embedded page and its static assets behind
// the same Host guard as the API; the page's bootstrap JSON carries the
// per-window identity and service token for the page's own write calls.
func (h *handler) registerAssetRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /{$}", h.page)
	mux.HandleFunc("GET /app.js", h.asset("ui/app.js", "text/javascript; charset=utf-8"))
	mux.HandleFunc("GET /style.css", h.asset("ui/style.css", "text/css; charset=utf-8"))
}

func (h *handler) asset(path, contentType string) http.HandlerFunc {
	data, err := ui.ReadFile(path)
	return func(w http.ResponseWriter, r *http.Request) {
		if !h.guardRead(w, r) {
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		w.Header().Set("Content-Type", contentType)
		w.Write(data)
	}
}

// page injects the window identity and service token into the page as escaped
// JSON; encoding/json escapes <, >, & so the blob cannot break out of the
// script tag.
func (h *handler) page(w http.ResponseWriter, r *http.Request) {
	if !h.guardRead(w, r) {
		return
	}
	h.server.mu.Lock()
	session, known := h.server.windows[r.URL.Query().Get("window")]
	var bootstrap map[string]any
	if known {
		bootstrap = map[string]any{
			"window":     session.id,
			"mode":       session.mode,
			"root":       session.root,
			"runId":      session.runID,
			"intakePath": session.intakePath,
			"token":      h.token,
			"dutyNames":  definition.DutyNames(),
		}
	}
	h.server.mu.Unlock()
	if !known {
		writeError(w, http.StatusNotFound, "unknown window")
		return
	}
	bootJSON, err := json.Marshal(bootstrap)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	page, err := ui.ReadFile("ui/index.html")
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(bytes.Replace(page, []byte("__PANEL_BOOTSTRAP__"), bootJSON, 1))
}

func (h *handler) reviews(w http.ResponseWriter, r *http.Request) {
	if !h.guardRead(w, r) {
		return
	}
	if r.URL.Query().Get("runId") == "" {
		writeError(w, http.StatusBadRequest, "runId is required")
		return
	}
	backend, err := h.backendFor(r.URL.Query().Get("root"), r)
	if err != nil {
		fail(w, err)
		return
	}
	value, err := backend.Reviews(r.URL.Query().Get("runId"))
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, value)
}

func (h *handler) programPath(w http.ResponseWriter, r *http.Request) {
	if !h.guardWrite(w, r) {
		return
	}
	var request struct {
		Window   string `json:"window"`
		Platform string `json:"platform"`
	}
	if !decode(w, r, &request) {
		return
	}
	session, ok := h.server.session(request.Window)
	if !ok {
		writeError(w, http.StatusNotFound, "unknown window")
		return
	}
	var program *ExecutionProgram
	for _, candidate := range executionPrograms() {
		if candidate.Platform == request.Platform {
			program = &candidate
			break
		}
	}
	if program == nil {
		writeError(w, http.StatusBadRequest, "unknown execution platform")
		return
	}
	path, err := pickProgramPath(r.Context(), program.Platform+" · 选择执行程序")
	if err != nil {
		fail(w, err)
		return
	}
	if current, open := h.server.session(request.Window); !open || current != session {
		writeError(w, http.StatusConflict, "window is no longer open")
		return
	}
	if path == "" {
		writeJSON(w, map[string]bool{"cancelled": true})
		return
	}
	writeJSON(w, map[string]string{"path": path})
}

// intakeWindow resolves either the browser identity or the already selected intake.
func (h *handler) intakeWindow(request windowSelectRequest) (*windowSession, *Result, error) {
	var root string
	if request.Intake != "" {
		if strings.TrimSpace(request.Root) == "" {
			return nil, nil, fmt.Errorf("project root is required")
		}
		var err error
		root, err = CanonicalRoot(request.Root)
		if err != nil {
			return nil, nil, err
		}
	}
	h.server.mu.Lock()
	defer h.server.mu.Unlock()
	session := h.server.windows[request.Window]
	if request.Intake != "" {
		session = h.server.matchingWindowLocked(root, request.Intake, "")
		if session == nil {
			return nil, nil, nil
		}
	}
	if session != nil && session.open && session.result != nil {
		result := *session.result
		return session, &result, nil
	}
	if session == nil || !session.open || session.mode != "intake" {
		return nil, nil, fmt.Errorf("window is not an open intake window")
	}
	return session, nil, nil
}
