package app

import (
	"formal-gates/internal/engine/definition"
	"os"
	"path/filepath"
	"testing"
)

func TestInstallationRunsUsesCurrentCredentialsAndPendingWrites(t *testing.T) {
	root := t.TempDir()
	admission := Admission{RegistryPath: filepath.Join(root, "registry.json"), Target: filepath.Join(root, "installation"), Root: root, Provider: "claude", PackageDigest: "package", InstalledTargetIdentity: "installation", Generation: 2, Lease: "lease", Token: "token"}
	req := StartRequest{RunID: "owner", AdmissionRegistryPath: admission.RegistryPath, AdmissionTarget: admission.Target, AdmissionRoot: root, InstalledTargetIdentity: admission.InstalledTargetIdentity, PackageDigest: admission.PackageDigest, AdmissionGeneration: admission.Generation, AdmissionLease: admission.Lease, AdmissionToken: admission.Token}
	dir := filepath.Join(root, EngineNamespace, req.RunID)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONAtomic(filepath.Join(dir, "request.json"), req); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(root, ".gates", "tmp", req.RunID, "lifecycle", "active")
	if err := writeJSONAtomic(marker, map[string]string{"runId": req.RunID}); err != nil {
		t.Fatal(err)
	}
	if runs, err := InstallationRuns(root, []Admission{admission}); err != nil || len(runs) != 0 {
		t.Errorf("resource marker conferred installation authority: %v, %v", runs, err)
	}
	paths := []string{filepath.Join(dir, "state.json"), terminalIntentPath(dir), startIntentPath(root, req.RunID)}
	for _, path := range paths {
		t.Run(filepath.Base(path), func(t *testing.T) {
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			if err := writeJSONAtomic(path, startIntent{RunID: req.RunID, Admission: admission, DefinitionSource: DefaultDefinitionSource, DefinitionDigest: definition.WorkflowDefinitionDigest, DefinitionVersion: definition.WorkflowDefinitionVersion}); err != nil {
				t.Fatal(err)
			}
			runs, err := InstallationRuns(root, []Admission{admission})
			if err != nil || len(runs) != 1 {
				t.Fatalf("pending write = %v, %v", runs, err)
			}
			if runs[0].Root != root || runs[0].RunID != req.RunID || runs[0].Path != path {
				t.Fatalf("pending write lost its original identity: %+v", runs[0])
			}
			stale := admission
			stale.Token += "-changed"
			if runs, err := InstallationRuns(root, []Admission{stale}); err != nil || len(runs) != 0 {
				t.Fatalf("stale write = %v, %v", runs, err)
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		})
	}
	start := startIntentPath(root, req.RunID)
	intent := startIntent{RunID: req.RunID, Admission: admission, DefinitionSource: DefaultDefinitionSource, DefinitionDigest: definition.WorkflowDefinitionDigest, DefinitionVersion: definition.WorkflowDefinitionVersion}
	if err := writeJSONAtomic(start, intent); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONAtomic(filepath.Join(dir, "state.json"), map[string]string{"runId": req.RunID}); err != nil {
		t.Fatal(err)
	}
	if runs, err := InstallationRuns(root, []Admission{admission}); err != nil || len(runs) != 1 || runs[0].Path != filepath.Join(dir, "state.json") {
		t.Errorf("published start did not resolve to its active state: %v, %v", runs, err)
	}
	if err := os.Remove(filepath.Join(dir, "state.json")); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONAtomic(filepath.Join(dir, "terminal-summary.json"), map[string]string{"status": "COMPLETE"}); err != nil {
		t.Fatal(err)
	}
	if runs, err := InstallationRuns(root, []Admission{admission}); err != nil || len(runs) != 0 {
		t.Fatalf("retired write = %v, %v", runs, err)
	}
}
