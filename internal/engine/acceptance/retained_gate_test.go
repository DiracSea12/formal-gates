package acceptance_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/persistence"
	"formal-gates/internal/settings"
	"formal-gates/internal/validate"
)

func waitForUninstallTransactionCleanup(t *testing.T, home string) {
	t.Helper()
	parent := filepath.Join(home, ".formal-gates")
	deadline := time.Now().Add(2 * time.Minute)
	for time.Now().Before(deadline) {
		matches, err := filepath.Glob(filepath.Join(parent, ".formal-gates-uninstall-*"))
		if err != nil {
			t.Fatal(err)
		}
		if len(matches) == 0 {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	matches, _ := filepath.Glob(filepath.Join(parent, ".formal-gates-uninstall-*"))
	t.Fatalf("timed out waiting for uninstall transaction cleanup; remaining: %v", matches)
}

func TestRetainedGateSelectionAfterRealUninstall(t *testing.T) {
	t.Parallel()
	d := newCandidateDriver(t, "none")
	d.reviews()
	user, _ := settings.GateDirs(d.p.project, d.p.home)
	if err := os.MkdirAll(user, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(user, "quality.md")
	if err := os.WriteFile(path, []byte("fixture quality gate\n"), 0600); err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(d.p.project, facade.EngineNamespace, d.runID, "state.json")
	before := readInstalledFile(t, statePath)
	var request facade.StartRequest
	if err := json.Unmarshal(readInstalledFile(t, filepath.Join(filepath.Dir(statePath), "request.json")), &request); err != nil {
		t.Fatal(err)
	}
	packageGate := filepath.Join(request.AdmissionTarget, "gates", "quality.md")
	for _, candidate := range []string{path, packageGate} {
		if err := facade.CheckRetainedGateDeletion(d.p.project, d.runID, "quality", candidate, d.p.home, nil); err != nil {
			t.Fatalf("installed and user layers did not provide fallback: %s: %v", candidate, err)
		}
	}
	registry := filepath.Join(d.p.home, ".formal-gates", "registry.json")
	d.p.call(t, nil, "uninstall", "--host", "codex", "--scope", "global")
	waitForUninstallTransactionCleanup(t, d.p.home)
	if document, err := validate.LoadRegistry(registry); err == nil && len(document.Records) != 0 {
		t.Fatalf("uninstall retained installation records: %+v", document.Records)
	} else if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if _, err := facade.Open(d.p.project, d.runID); err == nil || !strings.Contains(err.Error(), "UNREGISTERED_INSTALL") {
		t.Fatalf("uninstalled run retained writer admission: %v", err)
	}
	if _, err := os.Stat(filepath.Join(request.AdmissionTarget, "gates", "quality.md")); !os.IsNotExist(err) {
		t.Fatalf("uninstalled package gate still exists: %v", err)
	}
	if err := facade.CheckRetainedGateDeletion(d.p.project, d.runID, "unrelated", filepath.Join(user, "unrelated.md"), d.p.home, nil); err != nil {
		t.Fatalf("unselected gate was blocked: %v", err)
	}
	if err := facade.CheckRetainedGateDeletion(d.p.project, d.runID, "quality", path, d.p.home, nil); err == nil || !strings.Contains(err.Error(), d.runID) {
		t.Fatalf("selected last source was not protected: %v", err)
	}
	_, project := settings.GateDirs(d.p.project, d.p.home)
	if err := os.MkdirAll(project, 0700); err != nil {
		t.Fatal(err)
	}
	projectGate := filepath.Join(project, "quality.md")
	if err := os.WriteFile(projectGate, []byte("fixture project gate\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, candidate := range []string{path, projectGate} {
		if err := facade.CheckRetainedGateDeletion(d.p.project, d.runID, "quality", candidate, d.p.home, nil); err != nil {
			t.Fatalf("surviving gate source did not permit deletion: %s: %v", candidate, err)
		}
	}
	configuration := filepath.Join(d.p.project, ".gates", "config.json")
	if err := facade.CheckRetainedGateDeletion(d.p.project, d.runID, "quality", path, d.p.home, map[string][]string{configuration: {"验证"}}); err == nil || !strings.Contains(err.Error(), d.runID) {
		t.Fatalf("bound configuration lost its selected gate: %v", err)
	}
	if err := facade.CheckRetainedGateDeletion(d.p.project, d.runID, "quality", path, d.p.home, map[string][]string{configuration: {"unrelated"}}); err != nil {
		t.Fatalf("unrelated configuration was blocked: %v", err)
	}
	var document map[string]json.RawMessage
	if err := json.Unmarshal(before, &document); err != nil {
		t.Fatal(err)
	}
	document["contentDigest"] = json.RawMessage(`"sha256:corrupt"`)
	corrupt, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statePath, corrupt, 0600); err != nil {
		t.Fatal(err)
	}
	var integrity *persistence.IntegrityMismatchError
	if err := facade.CheckRetainedGateDeletion(d.p.project, d.runID, "unrelated", path, d.p.home, nil); !errors.As(err, &integrity) {
		t.Fatalf("corrupt retained state was accepted: %v", err)
	}
	if err := os.WriteFile(statePath, before, 0600); err != nil {
		t.Fatal(err)
	}
	if after := readInstalledFile(t, statePath); !bytes.Equal(before, after) {
		t.Fatal("read-only gate check changed retained state")
	}
}

func TestRetainedUnconfirmedAndTerminalRoutesAfterUninstall(t *testing.T) {
	t.Parallel()
	for _, terminal := range []bool{false, true} {
		name := "unconfirmed"
		if terminal {
			name = "terminal"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := newCandidateDriver(t, "none")
			if terminal {
				d.reviews()
				d.untilValidation()
				d.execute()
				if d.run.Status != "COMPLETE" {
					t.Fatalf("fixture did not complete: %s", d.run.Status)
				}
			} else if d.run.Review.RouteConfirmed {
				t.Fatal("fixture route was unexpectedly confirmed")
			}
			user, _ := settings.GateDirs(d.p.project, d.p.home)
			if err := os.MkdirAll(user, 0700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(user, "quality.md")
			if err := os.WriteFile(path, []byte("fixture quality gate\n"), 0600); err != nil {
				t.Fatal(err)
			}
			original := filepath.Join(d.p.project, facade.EngineNamespace, d.runID, "state.json")
			if terminal {
				original = d.run.SummaryPath
			}
			before := readInstalledFile(t, original)
			d.p.call(t, nil, "uninstall", "--host", "codex", "--scope", "global")
			waitForUninstallTransactionCleanup(t, d.p.home)
			if err := facade.CheckRetainedGateDeletion(d.p.project, d.runID, "quality", path, d.p.home, nil); err != nil {
				t.Fatalf("%s route blocked a gate deletion: %v", name, err)
			}
			if after := readInstalledFile(t, original); !bytes.Equal(before, after) {
				t.Fatalf("%s gate check changed retained evidence", name)
			}
			if terminal {
				if err := os.WriteFile(original, []byte("not a terminal summary"), 0600); err != nil {
					t.Fatal(err)
				}
				if err := facade.CheckRetainedGateDeletion(d.p.project, d.runID, "quality", path, d.p.home, nil); err == nil {
					t.Fatal("corrupt terminal evidence was accepted")
				}
				if err := os.WriteFile(original, before, 0600); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
