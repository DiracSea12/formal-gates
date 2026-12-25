package app

import (
	"encoding/json"
	"formal-gates/internal/app/runstate"
	"formal-gates/internal/engine/definition"
	"os"
	"path/filepath"
	"testing"
)

func TestInstallationUpgradePreservesParentAndChildContinuation(t *testing.T) {
	requireEndToEnd(t)
	for _, existing := range []bool{false, true} {
		name := "new-child"
		if existing {
			name = "existing-child"
		}
		t.Run(name, func(t *testing.T) {
			d := splitMaster(t)
			parent, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			digest, err := d.f.vcs.TreeDigest(parent.State.AcceptedNativeSnapshot())
			if err != nil {
				t.Fatal(err)
			}
			if err := d.f.engine.PrepareChildren(digest, runstate.Observation{}); err != nil {
				t.Fatal(err)
			}
			parent, err = d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			plan := parent.State.ChildCreation.Children[0]
			if existing {
				if _, err := d.f.prepareChild(parent.State, plan, OwnerBinding{}); err != nil {
					t.Fatal(err)
				}
			}
			old := d.f.admission
			runs, err := InstallationRuns(d.f.root, []Admission{old})
			if err != nil {
				t.Fatal(err)
			}
			next := old
			next.Generation++
			next.Lease = "upgrade-lease"
			next.Token = "upgrade-token"
			next.PackageDigest = "sha256:upgraded-package"
			// Installation fixtures publish both the registry and its bootstrap proof.
			for _, path := range []string{old.RegistryPath, old.RegistryPath + ".bootstrap.json"} {
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				var doc map[string]any
				if err := json.Unmarshal(data, &doc); err != nil {
					t.Fatal(err)
				}
				record := doc["records"].([]any)[0].(map[string]any)
				record["packageDigest"], record["installedDigest"] = next.PackageDigest, next.PackageDigest
				record["generation"], record["lease"], record["token"] = next.Generation, next.Lease, next.Token
				if _, ok := doc["packageDigest"]; ok {
					doc["packageDigest"] = next.PackageDigest
				}
				if err := writeJSONAtomic(path, doc); err != nil {
					t.Fatal(err)
				}
			}
			for _, run := range runs {
				if err := CheckInstallationUpgrade(run.Root, run.RunID); err != nil {
					t.Fatal(err)
				}
				files, binding, err := InstallationRebinding(run, []Admission{next})
				if err != nil {
					t.Fatal(err)
				}
				if binding != next {
					t.Fatal("prepared replacement did not retain the original record and new credentials", binding)
				}
				for path, data := range files {
					if err := os.WriteFile(path, data, 0600); err != nil {
						t.Fatal(err)
					}
				}
			}
			d.f, err = testDependencies().Open(d.f.root, d.f.runID)
			if err != nil {
				t.Fatal(err)
			}
			child, err := d.f.prepareChild(parent.State, plan, OwnerBinding{})
			if err != nil {
				t.Fatal(err)
			}
			if child.admission != next || child.envelope != d.f.envelope {
				t.Fatal("child lost parent version or new installation")
			}
			if _, err := child.Drive(); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(d.f.root, EngineNamespace, child.runID, "request.json")); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestInstallationUpgradeKeepsPendingStartRecoverable(t *testing.T) {
	root := t.TempDir()
	old := *testAdmission(t, root, "pending-installation", "sha256:original-package", fixtureProvider)
	next := old
	next.Generation++
	next.Token = "next-token"
	next.Lease = "next-lease"
	next.PackageDigest = "sha256:replacement-package"
	if err := writeJSONAtomic(startIntentPath(root, "pending-owner"), startIntent{RunID: "pending-owner", Admission: old, DefinitionSource: DefaultDefinitionSource, DefinitionDigest: definition.WorkflowDefinitionDigest, DefinitionVersion: definition.WorkflowDefinitionVersion}); err != nil {
		t.Fatal(err)
	}
	if err := CheckInstallationUpgrade(root, "pending-owner"); err != nil {
		t.Fatal(err)
	}
	runs, err := InstallationRuns(root, []Admission{old})
	if err != nil || len(runs) != 1 {
		t.Fatal(runs, err)
	}
	files, binding, err := InstallationRebinding(runs[0], []Admission{next})
	if err != nil {
		t.Fatal(err)
	}
	if binding != next {
		t.Fatal("prepared start did not bind the exact replacement", binding)
	}
	for path, data := range files {
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{old.RegistryPath, old.RegistryPath + ".bootstrap.json"} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		if err := json.Unmarshal(data, &doc); err != nil {
			t.Fatal(err)
		}
		record := doc["records"].([]any)[0].(map[string]any)
		record["packageDigest"], record["installedDigest"] = next.PackageDigest, next.PackageDigest
		record["generation"], record["lease"], record["token"] = next.Generation, next.Lease, next.Token
		if _, ok := doc["packageDigest"]; ok {
			doc["packageDigest"] = next.PackageDigest
		}
		if err := writeJSONAtomic(path, doc); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := testDependencies().recoverStartIntent(root, "pending-owner", IntakeConfirmationReceipt{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(startIntentPath(root, "pending-owner")); !os.IsNotExist(err) {
		t.Fatal("pending recovery did not retire original intent", err)
	}
}
