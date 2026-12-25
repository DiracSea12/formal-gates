package panel

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"testing"
)

func (w Window) Result() Result {
	return w.session.outcome()
}

func (w *windowSession) outcome() Result {
	w.server.mu.Lock()
	defer w.server.mu.Unlock()
	if w.result == nil {
		return Result{}
	}
	return *w.result
}

func (s *Server) NewWindow(root, intakePath, runID, packageRoot string) (Window, error) {
	w, _, err := s.openWindow(root, intakePath, runID, packageRoot)
	return w, err
}

func panelTestHandler(t *testing.T, home, host, token string) http.Handler {
	t.Helper()
	server, err := NewServer(home, testDependencies())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		server.listener.Close()
		server.closeAll()
	})
	h := &handler{host: host, token: token, server: server}
	mux := http.NewServeMux()
	h.registerRoutes(mux)
	return mux
}

func (h *ServiceHandle) CloseWindow(ctx context.Context, id string) error {
	body, err := json.Marshal(map[string]string{"window": id})
	if err != nil {
		return err
	}
	response, err := requestInstance(ctx, h.Instance, "POST", "/api/window/close", body)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("close window: status %d", response.StatusCode)
	}
	return nil
}

func (h *ServiceHandle) WindowStatus(ctx context.Context, id string) (bool, *Result, error) {
	response, err := requestInstance(ctx, h.Instance, "GET", "/api/window?"+url.Values{"window": {id}}.Encode(), nil)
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
	if response.StatusCode != http.StatusOK {
		return false, nil, fmt.Errorf("window status: %s", view.Error)
	}
	return view.Open, view.Result, nil
}
