package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

func TestPreparedIntakeBindsSelectedMaterialAndStartsThroughOriginalAdmission(t *testing.T) {
	t.Parallel()
	for _, changed := range []string{"", "requirements.md", "design.md", "reference.md"} {
		t.Run("changed="+changed, func(t *testing.T) {
			root := t.TempDir()
			contents := map[string]string{"requirements.md": strings.ReplaceAll(validationDocument, "\n", "\r\n"), "design.md": "# Plan\r\n\r\nUse the approved entry.\r\n", "reference.md": "# Reference\n\nExact selected evidence.\n"}
			for path, content := range contents {
				if err := os.WriteFile(filepath.Join(root, path), []byte(content), 0600); err != nil {
					t.Fatal(err)
				}
			}
			preview, err := prepareIdentifiedIntake(t, root, filepath.Join(root, "requirements.md"), "./design.md", []string{"reference.md", "./reference.md"}, true)
			if err != nil {
				t.Fatal(err)
			}
			receipt := preview.IntakeCandidate
			if receipt.Source != DefaultIntakeSource || receipt.Authority != DefaultIntakeAuthority || receipt.Transport != DefaultIntakeTransport || receipt.RequirementSource != "requirements.md" || len(preview.Materials) != 3 || len(receipt.Artifacts) != 3 {
				t.Fatalf("prepared identity and selection: %+v", preview)
			}
			for i, material := range preview.Materials {
				normalized := strings.ReplaceAll(contents[material.Path], "\r\n", "\n")
				sum := sha256.Sum256([]byte(normalized))
				expected := hex.EncodeToString(sum[:])
				if material.Content != normalized || material.Revision != expected || receipt.Artifacts[i] != (IntakeArtifact{Path: material.Path, Revision: expected}) {
					t.Fatalf("material bytes or binding differ: %+v", material)
				}
			}
			if preview.RequirementDocument == nil || preview.Content != preview.RequirementDocument.Content || preview.Revision != preview.RequirementDocument.ContentDigest || receipt.RequirementRevision != preview.Revision {
				t.Fatal("precheck and candidate do not share the full confirmed requirement")
			}
			if receipt.SolutionRevision != preview.Materials[0].Revision || receipt.SolutionDigest != "sha256:"+preview.Materials[0].Revision {
				t.Fatal("solution selection was not bound to design.md")
			}
			digest, err := IntakeDigest(receipt)
			if err != nil || digest != receipt.Digest {
				t.Fatal("candidate digest differs from the existing canonical owner", err)
			}
			if _, err := os.Stat(filepath.Join(root, ".gates")); !os.IsNotExist(err) {
				t.Fatal("unconfirmed preview created run or receipt state")
			}
			// This fixture supplies the displayed material's explicit user confirmation.
			verifiedStartFixture(t, root)
			selectOriginalIntake(t, StartOptions{Root: root, Request: StartRequest{IntakeConfirmationReceipt: receipt}})
			if changed != "" {
				if err := os.WriteFile(filepath.Join(root, changed), []byte(contents[changed]+"changed\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			_, run, err := testDependencies().Start(StartOptions{Root: testkit.WithVCSRunner(root, testkit.NewFrozenGitRepo()), ArtifactRoot: root, Request: StartRequest{RunID: "prepared-intake", BaseSnapshot: testkit.FrozenSnapshot, DefinitionSource: DefaultDefinitionSource, DefinitionDigest: definition.WorkflowDefinitionDigest, IntakeConfirmationReceipt: receipt}, Admission: testAdmission(t, root, "intake-runtime", "sha256:package", fixtureProvider)})
			if changed != "" {
				if err == nil || !strings.Contains(err.Error(), InvalidIntakeConfirmation) || !strings.Contains(err.Error(), "artifact "+changed+" revision mismatch") {
					t.Fatalf("original file verification did not reject changed material: %v", err)
				}
				if _, err := os.Stat(filepath.Join(root, EngineNamespace)); !os.IsNotExist(err) {
					t.Fatal("changed material reached bootstrap")
				}
				return
			}
			if err != nil || run.Status != "ACTIVE" || !reflect.DeepEqual(run.IntakeConfirmationReceipt, &receipt) {
				t.Fatalf("prepared receipt did not enter original Start: %+v %v", run, err)
			}
			var request StartRequest
			body, err := os.ReadFile(filepath.Join(root, EngineNamespace, "prepared-intake", "request.json"))
			if err != nil || json.Unmarshal(body, &request) != nil || !reflect.DeepEqual(request.IntakeConfirmationReceipt, receipt) {
				t.Fatal("persisted request changed selected material bindings", err)
			}
		})
	}
}

func TestIntakePreviewAndGuaranteeUseTheVerifiedMaterial(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	source := filepath.Join(root, "requirements.md")
	if err := os.WriteFile(source, []byte(validationDocument+"\n[reference](reference.md)\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "reference.md"), []byte("original reference\n"), 0600); err != nil {
		t.Fatal(err)
	}
	original, err := PrepareIntake(root, "requirements.md", "", nil, true)
	if err != nil || original.RequirementDocument == nil || len(original.Materials) != 2 {
		t.Fatal("prepare the original requirement and reference", err)
	}
	receipt := original.IntakeCandidate
	files := intakeFiles{}
	if err := files.validateBindings(root, receipt); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(source, []byte("# Changed requirement\n"), 0600); err != nil {
		t.Fatal(err)
	}
	preview, err := files.checkCandidate(root, receipt, true)
	if err != nil || !reflect.DeepEqual(preview, original) {
		t.Fatal("the same intake check lost its original material sample", err)
	}
	activation, err := files.initialGuarantee(root, receipt)
	if expected := workflow.NewGuaranteeActivation(receipt.RequirementRevision, receipt.SolutionRevision, *original.RequirementDocument); err != nil || !reflect.DeepEqual(activation, expected) {
		t.Fatal("the initial guarantee did not use the same requirement projection", err)
	}
	if _, err := CheckIntakeCandidate(root, receipt, true); err == nil || !strings.Contains(err.Error(), "artifact requirements.md revision mismatch") {
		t.Fatalf("a new check did not reject the changed requirement: %v", err)
	}
}

func TestIntakeReferencesNormalizePathSeparators(t *testing.T) {
	for _, reference := range []string{"docs\\README", "`docs\\README`", "[说明](docs\\README)", "docs\\README docs/README"} {
		for _, source := range []string{"requirements.md", "spec/requirements.md"} {
			t.Run(source+"/"+reference, func(t *testing.T) {
				root := t.TempDir()
				material := filepath.ToSlash(filepath.Join(filepath.Dir(source), "docs", "README"))
				for path, content := range map[string]string{
					source:   validationDocument + "\n## 参考材料\n" + reference + "\n",
					material: "Original extensionless reference.\n",
				} {
					full := filepath.Join(root, filepath.FromSlash(path))
					if err := os.MkdirAll(filepath.Dir(full), 0700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(full, []byte(content), 0600); err != nil {
						t.Fatal(err)
					}
				}
				preview, err := PrepareIntake(root, source, "", nil, true)
				if err != nil {
					t.Fatal(err)
				}
				if len(preview.Materials) != 2 {
					t.Fatalf("expected requirement and its deduplicated reference: %+v", preview.Materials)
				}
				found := false
				for i, entry := range preview.Materials {
					if entry.Path == material {
						found = true
						if entry.Content != "Original extensionless reference.\n" || preview.IntakeCandidate.Artifacts[i] != (IntakeArtifact{Path: material, Revision: entry.Revision, Referenced: true}) {
							t.Fatalf("reference lost original content or receipt binding: %+v", preview)
						}
					}
				}
				if !found {
					t.Fatalf("reference %s was omitted: %+v", material, preview.Materials)
				}
			})
		}
	}
}

// Program-owned settings and runtime files named by a requirement are not
// frozen as material, so saving a configuration keeps the candidate current.
func TestIntakeReferencesExcludeProgramOwnedFiles(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{
		"requirements.md":      validationDocument + "\n## 参考材料\n`.gates/config.json`、`.gates/tmp/note.json`、`docs/guide.md`\n",
		".gates/config.json":   "{}\n",
		".gates/tmp/note.json": "{}\n",
		"docs/guide.md":        "Guide.\n",
	}
	for path, content := range files {
		full := filepath.Join(root, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(full), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	preview, err := PrepareIntake(root, "requirements.md", "", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, material := range preview.Materials {
		paths = append(paths, material.Path)
	}
	if !reflect.DeepEqual(paths, []string{"docs/guide.md", "requirements.md"}) {
		t.Fatalf("program-owned files were frozen as material: %v", paths)
	}
	if err := os.WriteFile(filepath.Join(root, ".gates", "config.json"), []byte(`{"active":"saved"}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := CheckIntakeCandidate(root, preview.IntakeCandidate, true); err != nil {
		t.Fatalf("saving the configuration invalidated the candidate: %v", err)
	}
}

func TestIntakeExplicitMaterialsRejectProgramOwnedFiles(t *testing.T) {
	for _, path := range []string{".gates/config.json", ".gates/config.json.lock", ".gates/tmp/note.json", ".gates/engine/run/state.json"} {
		for _, selection := range []string{"requirement", "solution", "artifact"} {
			t.Run(path+"/"+selection, func(t *testing.T) {
				root := t.TempDir()
				for _, name := range []string{"requirements.md", path} {
					full := filepath.Join(root, filepath.FromSlash(name))
					if err := os.MkdirAll(filepath.Dir(full), 0700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(full, []byte(validationDocument), 0600); err != nil {
						t.Fatal(err)
					}
				}
				requirement, solution := "requirements.md", ""
				var artifacts []string
				switch selection {
				case "requirement":
					requirement = path
				case "solution":
					solution = path
				case "artifact":
					artifacts = []string{filepath.Join(root, filepath.FromSlash(path))}
				}
				if _, err := PrepareIntake(root, requirement, solution, artifacts, true); err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "program-owned") {
					t.Fatalf("explicit program-owned material must be rejected with its path: %v", err)
				}
			})
		}
	}
}

func TestIntakeAutomaticReferencesSkipUnreadableCandidates(t *testing.T) {
	root := t.TempDir()
	for _, candidate := range []string{"file.txt/child.md", strings.Repeat("x", 300) + ".md"} {
		if err := os.WriteFile(filepath.Join(root, "file.txt"), []byte("regular file"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "requirements.md"), []byte(validationDocument+"\n## 参考材料\n`"+candidate+"`\n"), 0600); err != nil {
			t.Fatal(err)
		}
		preview, err := PrepareIntake(root, "requirements.md", "", nil, true)
		if err != nil || len(preview.Materials) != 1 {
			t.Fatalf("automatic candidate %q blocked intake: %+v %v", candidate, preview.Materials, err)
		}
		if _, err := PrepareIntake(root, "requirements.md", "", []string{candidate}, true); err == nil {
			t.Fatalf("explicit material %q was silently skipped", candidate)
		}
	}
}

func TestPreparedIntakeKeepsSingleFileDefaultAndUnstructuredMaterial(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "requirements.md")
	if err := os.WriteFile(path, []byte("# Confirmed request and solution\n"), 0600); err != nil {
		t.Fatal(err)
	}
	preview, err := prepareIdentifiedIntake(t, root, "requirements.md", "", nil, false)
	if err != nil || len(preview.Materials) != 1 || preview.RequirementDocument != nil || preview.IntakeCandidate.SolutionRevision != preview.Revision || preview.IntakeCandidate.SolutionDigest != "sha256:"+preview.Revision {
		t.Fatalf("single-file unstructured preview: %+v %v", preview, err)
	}
	if _, err := prepareIdentifiedIntake(t, root, "requirements.md", "", nil, true); err == nil {
		t.Fatal("precheck skipped REQ/AC structure")
	}
	if _, err := prepareIdentifiedIntake(t, root, "../requirements.md", "", nil, false); err == nil {
		t.Fatal("selection escaped the project")
	}
}

func TestStartRejectsUnstructuredConfirmedIntakeBeforeBootstrap(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	root := t.TempDir()
	base := snapshotRepoCommits(t, root)[0]
	path := filepath.Join(root, "requirements.md")
	content := []byte("# Confirmed small task and solution\n")
	if err := os.WriteFile(path, content, 0600); err != nil {
		t.Fatal(err)
	}
	preview, err := prepareIdentifiedIntake(t, root, "requirements.md", "", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	_, precheckErr := prepareIdentifiedIntake(t, root, "requirements.md", "", nil, true)
	if precheckErr == nil {
		t.Fatal("structured precheck accepted unstructured material")
	}
	options := StartOptions{Root: root, ArtifactRoot: root, Request: StartRequest{RunID: "confirmed-intake", VCS: "git", BaseSnapshot: base, IntakeConfirmationReceipt: preview.IntakeCandidate}, Admission: testAdmission(t, root, "intake-runtime", "sha256:package", fixtureProvider)}
	for attempt := 0; attempt < 2; attempt++ {
		f, run, err := testDependencies().Start(options)
		if err == nil || err.Error() != precheckErr.Error() || f != nil || run.RunID != "" {
			t.Fatalf("Start must return the original precheck error before bootstrap: app=%v run=%+v err=%v", f != nil, run, err)
		}
		for _, name := range []string{EngineNamespace, filepath.Join(".gates", "tmp", options.Request.RunID)} {
			if _, err := os.Stat(filepath.Join(root, name)); !os.IsNotExist(err) {
				t.Fatalf("rejected intake created bootstrap material at %s: %v", name, err)
			}
		}
		after, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(after, content) {
			t.Fatal("rejected intake changed the confirmed source", err)
		}
	}
}

func TestPreparedIntakeStartBindsPrecheckedDocument(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	root := t.TempDir()
	base := snapshotRepoCommits(t, root)[0]
	preview, err := prepareIdentifiedIntake(t, root, "requirements.md", "", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	f, run, err := startWithSelectedIntake(t, StartOptions{Root: root, ArtifactRoot: root, Request: StartRequest{RunID: "prepared-start", VCS: "git", BaseSnapshot: base, DefinitionSource: DefaultDefinitionSource, DefinitionDigest: definition.WorkflowDefinitionDigest, IntakeConfirmationReceipt: preview.IntakeCandidate}, Admission: testAdmission(t, root, "intake-runtime", "sha256:package", fixtureProvider)})
	if err != nil || run.Status != "ACTIVE" || !reflect.DeepEqual(run.IntakeConfirmationReceipt, &preview.IntakeCandidate) {
		t.Fatalf("Start did not accept its prechecked candidate: %+v %v", run, err)
	}
	expected := workflow.NewGuaranteeActivation(preview.Revision, preview.IntakeCandidate.SolutionRevision, *preview.RequirementDocument)
	snapshot, err := f.engine.Load()
	if err != nil || !reflect.DeepEqual(snapshot.State.RequirementGuarantee, expected) {
		t.Fatal("Start did not freeze the complete confirmed guarantee", err)
	}
	f, err = testDependencies().Open(root, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err = f.engine.Load()
	if err != nil || !reflect.DeepEqual(snapshot.State.RequirementGuarantee, expected) {
		t.Fatal("reopen changed the frozen guarantee", err)
	}
}

func TestPreparedIntakeStartReusesGeneratedSourceIdentities(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	root := t.TempDir()
	snapshotRepoCommits(t, root)
	content := strings.ReplaceAll(strings.ReplaceAll(validationDocument, "REQ-001：", ""), "AC-001：", "")
	path := filepath.Join(root, "requirements.md")
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	provider := vcs.New(root, nil)
	if err := provider.Track([]string{"requirements.md"}); err != nil {
		t.Fatal(err)
	}
	if err := provider.Commit("Semantic requirement source", "HEAD"); err != nil {
		t.Fatal(err)
	}
	base, err := provider.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	preview, err := prepareIdentifiedIntake(t, root, "requirements.md", "", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	document := preview.RequirementDocument
	if document == nil || document.Requirements[0].ID != "REQ-001" || document.Requirements[0].AcceptanceConditions[0].ID != "AC-001" || document.Content != content {
		t.Fatalf("precheck source projection: %+v", document)
	}
	// The fixture confirms this exact displayed material before Start.
	f, run, err := startWithSelectedIntake(t, StartOptions{Root: root, ArtifactRoot: root, Request: StartRequest{RunID: "semantic-intake", VCS: "git", BaseSnapshot: base, DefinitionSource: DefaultDefinitionSource, DefinitionDigest: definition.WorkflowDefinitionDigest, IntakeConfirmationReceipt: preview.IntakeCandidate}, Admission: testAdmission(t, root, "semantic-intake-runtime", "sha256:package", fixtureProvider)})
	if err != nil || run.Status != "ACTIVE" || !reflect.DeepEqual(run.IntakeConfirmationReceipt, &preview.IntakeCandidate) {
		t.Fatalf("confirmed semantic material failed original Start: %+v %v", run, err)
	}
	snapshot, err := f.engine.Load()
	if err != nil || !reflect.DeepEqual(snapshot.State.RequirementGuarantee, workflow.NewGuaranteeActivation(preview.Revision, preview.IntakeCandidate.SolutionRevision, *document)) {
		t.Fatal("Start reparsing changed the confirmed identities or content", err)
	}
	if _, err = f.Drive(); err != nil {
		t.Fatal(err)
	}
	snapshot, err = f.engine.Load()
	if err != nil || snapshot.State.Validation == nil || !reflect.DeepEqual(snapshot.State.Validation.Document, *document) {
		t.Fatal("first drive did not preserve the prechecked source projection", err)
	}
	after, err := os.ReadFile(path)
	if err != nil || string(after) != content {
		t.Fatal("Start rewrote the confirmed material", err)
	}
}

type intakePathAdapter struct {
	*host.Descriptor
	calls int
	fail  bool
}

func (a *intakePathAdapter) ResolveNativePaths(native, sources map[string]string) error {
	a.calls++
	if a.fail {
		return fmt.Errorf("selected path unavailable")
	}
	native["intakeNativeRoot"] = os.Getenv("INTAKE_NATIVE_ROOT")
	sources["intakeNativeRoot"] = "INTAKE_NATIVE_ROOT"
	return nil
}

func TestStartFreezesSelectedPathsAndChildrenInheritWithoutDiscovery(t *testing.T) {
	requireEndToEnd(t)
	if testkit.RunNativePackageTest(t) {
		return
	}
	usage, err := host.Lookup("claude")
	if err != nil {
		t.Fatal(err)
	}
	selected := &intakePathAdapter{Descriptor: &host.Descriptor{ID: "intake-native", InstallName: "intake-native", Installable: true, Children: &host.ChildWorkers{}, ReadUsage: usage.ReadUsage, Configuration: []host.ConfigField{host.StringConfig("intakeNativeRoot", "")}}}
	unselected := &intakePathAdapter{Descriptor: &host.Descriptor{ID: "intake-unselected", InstallName: "intake-unselected", Installable: true, Configuration: []host.ConfigField{host.StringConfig("intakeUnselectedRoot", "")}}, fail: true}
	for _, adapter := range []*intakePathAdapter{selected, unselected} {
		if err := host.Register(adapter); err != nil {
			t.Fatal(err)
		}
	}
	for _, explicit := range []bool{false, true} {
		t.Run(fmt.Sprintf("explicit-settings=%v", explicit), func(t *testing.T) {
			selected.calls = 0
			root := testkit.ShortRoot(t)
			base := snapshotRepoCommits(t, root)[0]
			preview, err := prepareIdentifiedIntake(t, root, "requirements.md", "", nil, true)
			if err != nil {
				t.Fatal(err)
			}
			config := filepath.Join(root, ".gates", "config.json")
			if err := os.MkdirAll(filepath.Dir(config), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(config, []byte(`{"capacity":3,"qaCapacity":2,"model":"chosen-model","reasoningEffort":"high","tokenCap":77}`), 0600); err != nil {
				t.Fatal(err)
			}
			home := t.TempDir()
			loaded, err := settings.Load(root, home)
			if err != nil {
				t.Fatal(err)
			}
			options := StartOptions{Root: root, ArtifactRoot: root, Request: StartRequest{RunID: "native-parent", Provider: selected.ID, VCS: "git", BaseSnapshot: base, IntakeConfirmationReceipt: preview.IntakeCandidate}, Admission: testAdmission(t, root, "intake-path-runtime", "sha256:package", selected.ID)}
			if explicit {
				options.Settings = &loaded
				if err := os.WriteFile(config, []byte(`{"capacity":9,"qaCapacity":5,"model":"later-model","reasoningEffort":"low","tokenCap":5}`), 0600); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("INTAKE_NATIVE_ROOT", "native-A")
			f, run, err := startWithSelectedIntake(t, options)
			if err != nil || selected.calls != 1 || unselected.calls != 0 {
				t.Fatalf("selected top-level discovery: %v selected=%d unselected=%d", err, selected.calls, unselected.calls)
			}
			if loaded.Values.Native["intakeNativeRoot"] != "" {
				t.Fatal("Start changed caller settings")
			}
			snapshot, err := f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			want := loaded
			want.Values.Native = maps.Clone(loaded.Values.Native)
			want.Sources = maps.Clone(loaded.Sources)
			want.Values.Native["intakeNativeRoot"], want.Sources["intakeNativeRoot"] = "native-A", "INTAKE_NATIVE_ROOT"
			want.Values.TokenCap = nil
			want.Configuration, want.ConfigurationSource = settings.Configuration{}, ""
			want.Revisions = nil
			if !reflect.DeepEqual(snapshot.State.Settings, &want) || snapshot.State.TokenCapMaxTokens == nil || *snapshot.State.TokenCapMaxTokens != 77 || run.Settings.Values.TokenCap == nil || *run.Settings.Values.TokenCap != 77 {
				t.Fatalf("persistent settings/common/sources/cap differ: %+v", snapshot.State.Settings)
			}
			before, err := os.ReadFile(filepath.Join(f.stateDir, "state.json"))
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("INTAKE_NATIVE_ROOT", "native-B")
			if err := os.WriteFile(config, []byte(`{"capacity":9,"qaCapacity":5,"model":"later-model","reasoningEffort":"low","tokenCap":5}`), 0600); err != nil {
				t.Fatal(err)
			}
			f, err = testDependencies().Open(root, run.RunID)
			if err != nil || selected.calls != 1 {
				t.Fatalf("Open rediscovered paths: %v calls=%d", err, selected.calls)
			}
			after, err := os.ReadFile(filepath.Join(f.stateDir, "state.json"))
			if err != nil || !bytes.Equal(before, after) {
				t.Fatal("Open changed persistent settings, cap, cost or grants", err)
			}
			d := &validationDriver{t: t, f: f, run: run, revision: preview.Revision, provider: selected.ID, git: f.vcs}
			d.drive()
			passPreDevelopmentReviews(t, d, splitCommandPlan())
			adoptPlanBeforeChildren(t, d)
			prepareChildFrontier(t, d)
			d.drive()
			parent := driverState(t, d)
			if len(parent.SliceChildren) != 2 || selected.calls != 1 || unselected.calls != 0 {
				t.Fatalf("children rediscovered paths or did not start: %+v calls=%d", parent.SliceChildren, selected.calls)
			}
			for _, id := range parent.SliceChildren {
				child, err := testDependencies().Open(root, id)
				if err != nil {
					t.Fatal(err)
				}
				state, err := child.engine.Load()
				if err != nil || state.State.Settings == nil || !reflect.DeepEqual(state.State.Settings, parent.Settings) || state.State.TokenCapMaxTokens == nil || *state.State.TokenCapMaxTokens != 77 || state.State.Settings.Values.Capacity != 3 {
					t.Fatalf("child lost inherited settings/cap: %v %+v", err, state.State.Settings)
				}
			}
			fresh := options
			fresh.Request.RunID = "native-fresh"
			fresh.Settings = &loaded
			freshIntake, err := prepareIdentifiedIntake(t, root, "requirements.md", "", nil, true)
			if err != nil {
				t.Fatal(err)
			}
			fresh.Request.IntakeConfirmationReceipt = freshIntake.IntakeCandidate
			_, next, err := startWithSelectedIntake(t, fresh)
			if err != nil || selected.calls != 2 || next.Settings.Values.Native["intakeNativeRoot"] != "native-B" {
				t.Fatalf("new run did not discover B: %v %+v calls=%d", err, next.Settings, selected.calls)
			}
		})
	}
}

func TestStartNeedsNoProgramFromAControllerThatExecutesNoDuties(t *testing.T) {
	requireEndToEnd(t)
	if testkit.RunNativePackageTest(t) {
		return
	}
	usage, err := host.Lookup("claude")
	if err != nil {
		t.Fatal(err)
	}
	controller := &intakePathAdapter{Descriptor: &host.Descriptor{ID: "intake-controller", InstallName: "intake-controller", Installable: true, ReadUsage: usage.ReadUsage, Configuration: []host.ConfigField{host.StringConfig("intakeNativeRoot", "")}}, fail: true}
	if err := host.Register(controller); err != nil {
		t.Fatal(err)
	}
	root := testkit.ShortRoot(t)
	ensureEditableConfiguration(t, root)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	effective, err := StartConfiguration(root, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := settings.EditConfiguration(root, home, "project", effective.ConfigurationName, nil, func(config *settings.Configuration) error {
		config.Execution = map[string]settings.ExecutionChoice{}
		for _, node := range definition.ExecutionNodes() {
			config.Execution[node.ID] = settings.ExecutionChoice{Provider: host.Codex}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	base := snapshotRepoCommits(t, root)[0]
	preview, err := prepareIdentifiedIntake(t, root, "requirements.md", "", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	options := StartOptions{Root: root, ArtifactRoot: root, Request: StartRequest{RunID: "controller-only", Provider: controller.ID, VCS: "git", BaseSnapshot: base, IntakeConfirmationReceipt: preview.IntakeCandidate}, Admission: testAdmission(t, root, "intake-controller-runtime", "sha256:package", controller.ID)}
	f, run, err := startWithSelectedIntake(t, options)
	if err != nil || run.Status != "ACTIVE" {
		t.Fatalf("a controller without a usable program could not start the run: %q %v", run.Status, err)
	}
	state, err := f.engine.Load()
	if err != nil || controller.calls != 0 || state.State.Settings.Values.Native["intakeNativeRoot"] != "" {
		t.Fatalf("the controller's program was resolved: %d calls, %v", controller.calls, err)
	}
}

func TestStartRejectsInvalidIntakeAndResolverFailureBeforeIntent(t *testing.T) {
	requireEndToEnd(t)
	if testkit.RunNativePackageTest(t) {
		return
	}
	adapter := &intakePathAdapter{Descriptor: &host.Descriptor{ID: "intake-refusal", InstallName: "intake-refusal", Installable: true, Children: &host.ChildWorkers{}, Configuration: []host.ConfigField{host.StringConfig("intakeRefusalRoot", "")}}, fail: true}
	if err := host.Register(adapter); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []string{"admission", "confirmation", "definition", "guarantee", "resolver"} {
		t.Run(invalid, func(t *testing.T) {
			root := t.TempDir()
			base := snapshotRepoCommits(t, root)[0]
			preview, err := prepareIdentifiedIntake(t, root, "requirements.md", "", nil, true)
			if err != nil {
				t.Fatal(err)
			}
			options := StartOptions{Root: root, Request: StartRequest{RunID: "intake-refusal", VCS: "git", BaseSnapshot: base, IntakeConfirmationReceipt: preview.IntakeCandidate}, Admission: testAdmission(t, root, "intake-refusal-runtime", "sha256:package", adapter.ID)}
			selectOriginalIntake(t, options)
			switch invalid {
			case "admission":
				options.Admission = nil
			case "confirmation":
				options.Request.IntakeConfirmationReceipt.RequirementRevision = ""
			case "definition":
				options.Request.DefinitionDigest = "sha256:other"
			case "guarantee":
				if err := os.WriteFile(filepath.Join(root, "requirements.md"), []byte("# Unstructured confirmed material\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			adapter.calls = 0
			if _, _, err := testDependencies().Start(options); err == nil {
				t.Fatal("rejected start succeeded")
			}
			wantCalls := 0
			if invalid == "resolver" {
				wantCalls = 1
			}
			if adapter.calls != wantCalls {
				t.Fatalf("discovery before admission/intake/definition/guarantee: %d", adapter.calls)
			}
			for _, path := range []string{filepath.Join(root, EngineNamespace), startIntentPath(root, options.Request.RunID), filepath.Join(root, ".gates", "tmp", options.Request.RunID)} {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatalf("rejected start wrote bootstrap at %s: %v", path, err)
				}
			}
		})
	}
}

func TestNativeStartKeepsFrozenPathsAcrossExecutionReplacement(t *testing.T) {
	requireEndToEnd(t)
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	base := snapshotRepoCommits(t, root)[0]
	preview, err := prepareIdentifiedIntake(t, root, "requirements.md", "", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	admission := testAdmission(t, root, "native-path-runtime", "sha256:package", "codex")
	homeA, homeB, nativeA, nativeB, binA, binB := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	canonical := func(path string) string {
		t.Helper()
		value, err := filepath.EvalSymlinks(path)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	homeA, homeB, nativeA, nativeB, binA, binB = canonical(homeA), canonical(homeB), canonical(nativeA), canonical(nativeB), canonical(binA), canonical(binB)
	peer := []byte("native program fixture")
	peerName := "codex"
	if runtime.GOOS == "windows" {
		peerName += ".exe"
	}
	for _, bin := range []string{binA, binB} {
		if err := os.WriteFile(filepath.Join(bin, peerName), peer, 0700); err != nil {
			t.Fatal(err)
		}
	}
	config := filepath.Join(root, ".gates", "config.json")
	if err := os.MkdirAll(filepath.Dir(config), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, []byte(`{"capacity":2,"qaCapacity":1,"model":"selected-model","reasoningEffort":"high","tokenCap":77,"claudeExecutable":"missing-unselected-claude","workbuddyExecutable":"missing-unselected-workbuddy","cursorExecutable":"missing-unselected-cursor","zcodeExecutable":"missing-unselected-zcode","dshExecutable":"missing-unselected-dsh"}`), 0600); err != nil {
		t.Fatal(err)
	}
	originalPath := os.Getenv("PATH")
	t.Setenv("HOME", homeA)
	t.Setenv("USERPROFILE", homeA)
	t.Setenv("PATH", binA+string(os.PathListSeparator)+originalPath)
	t.Setenv("CODEX_HOME", nativeA)
	loaded, err := settings.Load(root, homeA)
	if err != nil {
		t.Fatal(err)
	}
	const controllerThread = "01900000-0000-7000-8000-000000000001"
	testkit.WriteCodexControllerRollout(t, nativeA, controllerThread)
	transcripts, err := filepath.Glob(filepath.Join(nativeA, "sessions", "*", "*", "*", "*.jsonl"))
	if err != nil || len(transcripts) != 1 {
		t.Fatal(transcripts, err)
	}
	options := StartOptions{Root: root, ArtifactRoot: root, Request: StartRequest{RunID: "native-paths", VCS: "git", BaseSnapshot: base, IntakeConfirmationReceipt: preview.IntakeCandidate}, Admission: admission, Owner: OwnerBinding{Session: controllerThread, Transcript: transcripts[0], Provider: host.Codex}}
	f, run, err := startWithSelectedIntake(t, options)
	if err != nil {
		t.Fatal(err)
	}
	want := loaded
	want.Values.Native = maps.Clone(loaded.Values.Native)
	want.Sources = maps.Clone(loaded.Sources)
	for key, value := range map[string]string{"codexExecutable": filepath.Join(binA, peerName), "codexHome": homeA, "codexConfigRoot": nativeA} {
		want.Values.Native[key] = value
	}
	homeSource := "HOME"
	if runtime.GOOS == "windows" {
		homeSource = "USERPROFILE"
	}
	for key, source := range map[string]string{"codexExecutable": "PATH", "codexHome": homeSource, "codexConfigRoot": "CODEX_HOME"} {
		want.Sources[key] = source
	}
	want.Values.TokenCap = nil
	want.Configuration, want.ConfigurationSource = settings.Configuration{}, ""
	want.Revisions = nil
	state, err := f.engine.Load()
	if err != nil || !reflect.DeepEqual(state.State.Settings, &want) {
		t.Fatalf("Start did not persist complete native/common/sources/files: %v %+v", err, state.State.Settings)
	}
	stored, err := f.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	var persisted workflow.State
	if err := json.Unmarshal(stored.Content, &persisted); err != nil || !reflect.DeepEqual(persisted.Settings, &want) || persisted.Settings.Values.TokenCap != nil || persisted.TokenCapMaxTokens == nil || *persisted.TokenCapMaxTokens != 77 {
		t.Fatal("state JSON lost settings or duplicated the cap", err)
	}
	run, err = f.Drive()
	if err != nil || len(run.WorkerMaterials) != 1 {
		t.Fatal("Start did not issue the original worker", err)
	}
	var material workflow.WorkerMaterial
	for _, value := range run.WorkerMaterials {
		material = value
	}
	t.Setenv("HOME", homeB)
	t.Setenv("USERPROFILE", homeB)
	t.Setenv("PATH", binB+string(os.PathListSeparator)+originalPath)
	t.Setenv("CODEX_HOME", nativeB)
	if err := os.WriteFile(config, []byte(`{"capacity":9,"qaCapacity":5,"model":"later-model","reasoningEffort":"low","tokenCap":5,"codexExecutable":"missing-later-codex"}`), 0600); err != nil {
		t.Fatal(err)
	}
	f, err = testDependencies().Open(root, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	before, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	var operation workflow.ExecutionOperation
	bind := func() map[string]any {
		t.Helper()
		invocationRequestOriginal, err := fixtureExecution(t, f, material.ActionID)
		if err != nil {
			t.Fatal(err)
		}
		operation = invocationRequestOriginal
		request, original := fixtureNativeRequest(t, invocationRequestOriginal), invocationRequestOriginal.Material
		if original.ActionID != material.ActionID || request["model"] != "selected-model" || request["reasoning_effort"] != "high" || request["provider"] != "codex" {
			t.Fatalf("original worker identity/common selection changed: %v", request)
		}
		shown, err := f.Show()
		if err != nil {
			t.Fatal(err)
		}
		binding, err := harness.NativeBinding(request["provider"].(string), shown.Settings.Values)
		if err != nil {
			t.Fatal(err)
		}
		launch := binding["launch"].(map[string]any)
		environment := binding["environment"].(map[string]any)
		if launch["executable"] != want.Values.Native["codexExecutable"] || environment["HOME"] != homeA || environment["CODEX_HOME"] != nativeA {
			t.Fatalf("cold invocation rediscovered B: %v", binding)
		}
		return binding
	}
	first := bind()
	originalOperation := operation
	cold, err := f.engine.Load()
	if err != nil || !reflect.DeepEqual(cold.State.Settings, before.State.Settings) || !reflect.DeepEqual(cold.State.Guard, before.State.Guard) {
		t.Fatal("cold request changed settings, cost or grants", err)
	}
	if _, _, err := f.Submit(fixtureExecutionFact(t, f, operation, workflow.ExecutionStarted, "", "native-start")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(want.Values.Native["codexExecutable"], []byte("updated native program fixture"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.Submit(fixtureExecutionFact(t, f, operation, workflow.ExecutionEnded, workflow.ExecutionInterrupted, "native-interrupted")); err != nil {
		t.Fatal(err)
	}
	current, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	f, err = testDependencies().Open(root, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	second := bind()
	if operation.Ref.ExecutionID == originalOperation.Ref.ExecutionID || operation.Ref.AttemptID != originalOperation.Ref.AttemptID || operation.Material != originalOperation.Material {
		t.Fatal("physical replacement changed the original duty or frozen material")
	}
	if reflect.DeepEqual(first["files"], second["files"]) {
		t.Fatal("replacement cached executable proof instead of proving current content")
	}
	after, err := f.engine.Load()
	if err != nil || !reflect.DeepEqual(after.State.Settings, before.State.Settings) || !reflect.DeepEqual(after.State.TokenCapMaxTokens, before.State.TokenCapMaxTokens) || !reflect.DeepEqual(after.State.Guard, current.State.Guard) || !reflect.DeepEqual(after.State.RecoveryRecords, current.State.RecoveryRecords) || !reflect.DeepEqual(after.State.PendingHostActions, current.State.PendingHostActions) {
		t.Fatal("replacement changed settings, cap, grants or original control evidence", err)
	}
	options.Request.RunID = "native-paths-fresh"
	options.Settings = &loaded
	freshIntake, err := prepareIdentifiedIntake(t, root, "requirements.md", "", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	options.Request.IntakeConfirmationReceipt = freshIntake.IntakeCandidate
	_, fresh, err := startWithSelectedIntake(t, options)
	if err != nil || fresh.Settings.Values.Native["codexHome"] != homeB || fresh.Settings.Values.Native["codexConfigRoot"] != nativeB || fresh.Settings.Values.Native["codexExecutable"] != filepath.Join(binB, peerName) {
		t.Fatalf("new run did not resolve B: %+v %v", fresh.Settings, err)
	}
}
