package panel

import (
	"errors"
	"formal-gates/internal/installation"
	"formal-gates/internal/settings"

	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"testing"
)

func TestSelectedResultReportsDisabledQANodes(t *testing.T) {
	result := selectedResult("默认", settings.Configuration{})
	if !slices.Contains(result.Disabled, "qa-blackbox") || !slices.Contains(result.Disabled, "qa-whitebox") {
		t.Fatalf("disabled QA nodes missing: %v", result.Disabled)
	}
}

func TestPanelAdmissionFailureHasTypedStatus(t *testing.T) {
	_, err := installation.ResolveEngineAdmission(t.TempDir(), filepath.Join(t.TempDir(), "missing-package"))
	if !errors.Is(err, installation.ErrUnregisteredInstall) {
		t.Fatalf("admission lost error identity: %v", err)
	}
	recorder := httptest.NewRecorder()
	fail(recorder, err)
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("admission status = %d: %s", recorder.Code, recorder.Body.String())
	}
}
