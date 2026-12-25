package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"formal-gates/internal/engine/testkit"
	installregistry "formal-gates/internal/installation/registry"
)

func TestOwnerPeersAcrossValidInstallations(t *testing.T) {
	for _, concurrent := range []bool{false, true} {
		name := "successive"
		if concurrent {
			name = "concurrent"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			verifiedStartFixture(t, root)
			transcript := filepath.Join(t.TempDir(), "owner.jsonl")
			writeTranscript(t, transcript, []string{intervalBaseLine})
			admissions := []*Admission{
				testAdmission(t, root, "first-installation", "sha256:package", fixtureProvider),
				testAdmission(t, root, "second-installation", "sha256:package", fixtureProvider),
			}
			var registry struct {
				SchemaVersion int                              `json:"schemaVersion"`
				Epoch         uint64                           `json:"epoch"`
				Records       []installregistry.RegistryRecord `json:"records"`
			}
			for i, admission := range admissions {
				body, err := os.ReadFile(admission.RegistryPath)
				if err != nil {
					t.Fatal(err)
				}
				var installed struct {
					SchemaVersion int                              `json:"schemaVersion"`
					Epoch         uint64                           `json:"epoch"`
					Records       []installregistry.RegistryRecord `json:"records"`
				}
				if err := json.Unmarshal(body, &installed); err != nil {
					t.Fatal(err)
				}
				if len(installed.Records) != 1 || installed.Records[0].Scope != "project" || installed.Records[0].ProjectRoot != root {
					t.Fatalf("project installation fixture: %+v", installed)
				}
				if i == 0 {
					installed.Records[0].Scope = "global"
				}
				registry.SchemaVersion, registry.Epoch = installed.SchemaVersion, installed.Epoch
				registry.Records = append(registry.Records, installed.Records...)
			}
			if err := writeJSONAtomic(admissions[0].RegistryPath, registry); err != nil {
				t.Fatal(err)
			}
			admissions[1].RegistryPath = admissions[0].RegistryPath
			var options [2]StartOptions
			for i, admission := range admissions {
				if err := verifyAdmissionSnapshot(*admission); err != nil {
					t.Fatal(err)
				}
				preview, err := prepareIdentifiedIntake(t, root, "requirements.md", "", nil, true)
				if err != nil {
					t.Fatal(err)
				}
				id := "first-owner"
				if i == 1 {
					id = "second-owner"
				}
				options[i] = StartOptions{Root: testkit.WithVCSRunner(root, testkit.NewFrozenGitRepo()), Owner: OwnerBinding{Transcript: transcript, Provider: meteredProvider}, Request: StartRequest{RunID: id, BaseSnapshot: testkit.FrozenSnapshot, IntakeConfirmationReceipt: preview.IntakeCandidate}, Admission: admission}
				selectOriginalIntake(t, options[i])
			}
			var facades [2]*Application
			var errs [2]error
			start := func(i int) { facades[i], _, errs[i] = testDependencies().Start(options[i]) }
			if concurrent {
				var workers sync.WaitGroup
				for i := range options {
					workers.Add(1)
					go func(i int) { defer workers.Done(); start(i) }(i)
				}
				workers.Wait()
			} else {
				start(0)
				start(1)
			}
			for i, err := range errs {
				if err != nil {
					t.Fatalf("start %s: %v", options[i].Request.RunID, err)
				}
			}
			for i, f := range facades {
				reopened, err := testDependencies().Open(root, f.runID)
				if err != nil {
					t.Fatal(err)
				}
				if reopened.admission != *admissions[i] {
					t.Fatalf("reopened peer changed installation: %+v", reopened.admission)
				}
				for observation := 0; observation < 2; observation++ {
					release, err := lockOwnerCost(root)
					if err != nil {
						t.Fatal(err)
					}
					interval, entry, err := reopened.observeOwnerCost()
					release()
					if err != nil {
						t.Fatal(err)
					}
					if interval.transcript != transcript || entry == nil || entry.Source != "unavailable" || entry.Reason != "owner usage interval overlaps another run" || entry.TotalInputTokens != 0 {
						t.Fatalf("overlap after reopen = %+v, %+v", interval, entry)
					}
				}
				snapshot, err := reopened.engine.Load()
				if err != nil {
					t.Fatal(err)
				}
				if !snapshot.State.OwnerOverlapped {
					t.Fatal("owner overlap was not persisted")
				}
			}
		})
	}
}
