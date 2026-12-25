package app

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/settings"
)

func useProjectConfiguration(t *testing.T, root string) string {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := settings.SaveConfiguration(root, home, "project", "验证", "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := settings.UseConfiguration(root, home, "project", "验证", nil); err != nil {
		t.Fatal(err)
	}
	return home
}

func trackedProjectConfiguration(t *testing.T, native *vcs.Provider, body []byte, runner vcs.Runner) (string, string) {
	t.Helper()
	const path = ".gates/config.json"
	if body != nil {
		if err := writeFileAtomic(filepath.Join(native.Root(), path), body, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := native.Track([]string{path}); err != nil {
		t.Fatal(err)
	}
	if runner == nil {
		runner = vcs.ExecRunner{}
	}
	command := native.Name()
	args := []string{"commit", "-m", "tracked project configuration"}
	if command == "svn" {
		args = append(args, native.Root())
	}
	if command == "p4" {
		args = []string{"submit", "-d", "tracked project configuration"}
	}
	if _, err := runner.Run(native.Root(), command, args...); err != nil {
		t.Fatal(err)
	}
	if command == "svn" {
		if _, err := runner.Run(native.Root(), command, "update", native.Root()); err != nil {
			t.Fatal(err)
		}
	}
	head, err := native.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	entry, err := native.Entry(head, path)
	if err != nil || entry == "" {
		t.Fatalf("project configuration is not tracked: %q %v", entry, err)
	}
	return head, entry
}

func TestConfirmedRequirementPromotionPreservesProjectConfiguration(t *testing.T) {
	requireEndToEnd(t)
	if isolatedSnapshotHome(t) {
		return
	}
	for _, test := range []struct {
		name, mode  string
		earlierBase bool
	}{
		{name: "unstaged", mode: "unstaged"},
		{name: "staged", mode: "staged"},
		{name: "resume-staged", mode: "resume-staged"},
		{name: "earlier-base/staged", mode: "staged", earlierBase: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			mode := test.mode
			root := t.TempDir()
			home := useProjectConfiguration(t, root)
			earlierBase := snapshotRepoCommits(t, root)[0]
			native := vcs.New(root, nil)
			const configuration = ".gates/config.json"
			base, entry := trackedProjectConfiguration(t, native, nil, nil)
			if test.earlierBase {
				base = earlierBase
			}
			d := completePromotionPipeline(t, nil, root, base)
			requalifyPromotionSource(t, d, "confirmed requirement", 2)
			if mode == "resume-staged" {
				params := promotionInputForTest(t, d, d.run.Validation.Candidate.Identity, "confirmed delivery")
				var err error
				params.TargetStart.Changes, err = d.f.vcs.Changes(params.TargetStart.Head, "")
				if err != nil {
					t.Fatal(err)
				}
				if err := d.f.engine.OpenPromotion(params, runstate.Observation{}); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := settings.SaveConfiguration(root, home, "project", "附加", "验证", nil); err != nil {
				t.Fatal(err)
			}
			configurationPath := filepath.Join(root, configuration)
			saved, err := os.ReadFile(configurationPath)
			if err != nil {
				t.Fatal(err)
			}
			if mode != "unstaged" {
				if err := native.Track([]string{"requirements.md", configuration}); err != nil {
					t.Fatal(err)
				}
			}
			promoted, promotionErr := d.f.PrepareCandidate("")
			if promotionErr != nil || promoted == "" {
				t.Fatalf("saved configuration blocked confirmed requirement delivery: %q %v", promoted, promotionErr)
			}
			if got, err := native.Entry(promoted, configuration); err != nil || got != entry {
				t.Fatalf("configuration entered delivered snapshot: %q %v", got, err)
			}
			if again, err := d.f.PrepareCandidate(""); err != nil || again != promoted {
				t.Fatalf("repeated confirmed requirement promotion changed identity: %q %v", again, err)
			}
			if run, err := d.f.Drive(); err != nil || run.Status != "COMPLETE" || run.PromotedSnapshot != promoted {
				t.Fatalf("delivery did not complete: %+v %v", run, err)
			}
			if after, err := os.ReadFile(configurationPath); err != nil || !bytes.Equal(after, saved) {
				t.Fatalf("promotion changed saved configuration bytes: %v", err)
			}
		})
	}
}

func TestPromotionResumesVerifiedRuntimeIndexAtEarlierBase(t *testing.T) {
	requireEndToEnd(t)
	if isolatedSnapshotHome(t) {
		return
	}
	for _, changed := range []bool{false, true} {
		name := "verified-values"
		if changed {
			name = "different-values"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			base := snapshotRepoCommits(t, root)[0]
			home := useProjectConfiguration(t, root)
			native := vcs.New(root, nil)
			const configuration = ".gates/config.json"
			_, baselineEntry := trackedProjectConfiguration(t, native, nil, nil)
			d := completePromotionPipeline(t, nil, root, base)
			prepareApprovedPromotionPrefix(t, d, "approved delivery")
			if _, err := (vcs.ExecRunner{}).Run(root, "git", "reset", "--soft", base); err != nil {
				t.Fatal(err)
			}
			if changed {
				if _, err := settings.SaveConfiguration(root, home, "project", "附加", "验证", nil); err != nil {
					t.Fatal(err)
				}
				if err := native.Track([]string{configuration}); err != nil {
					t.Fatal(err)
				}
			}
			configurationPath := filepath.Join(root, configuration)
			settingsBytes, err := os.ReadFile(configurationPath)
			if err != nil {
				t.Fatal(err)
			}
			promoted, promotionErr := d.f.PrepareCandidate("")
			if promotionErr != nil || promoted == "" {
				t.Fatalf("verified native prefix did not resume: %q %v", promoted, promotionErr)
			}
			if entry, err := native.Entry(promoted, configuration); err != nil || entry != baselineEntry {
				t.Fatalf("configuration entered restored delivery: %q %v", entry, err)
			}
			if again, err := d.f.PrepareCandidate(""); err != nil || again != promoted {
				t.Fatalf("verified native prefix changed identity on reentry: %q %v", again, err)
			}

			if after, err := os.ReadFile(configurationPath); err != nil || !bytes.Equal(after, settingsBytes) {
				t.Fatalf("continuation changed configuration bytes: %v", err)
			}
		})
	}
}

func TestNativePromotionPreservesTrackedRuntimeChanges(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, test := range []struct {
		name, provider string
		opened, lost   bool
	}{
		{name: "svn", provider: "svn", opened: true},
		{name: "svn-response-loss", provider: "svn", opened: true, lost: true},
		{name: "p4", provider: "p4", opened: true},
		{name: "p4-unopened", provider: "p4"},
		{name: "p4-unopened-response-loss", provider: "p4", lost: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			name := test.provider
			root, _, runner := nativeProviderFixture(t, name)
			dependencies := Dependencies{NativeVCSRunner: func(string) vcs.Runner { return runner }}
			newNative := func() *vcs.Provider {
				return dependencies.projectVCSProvider(root, root, StartRequest{VCS: name}, vcs.RuntimeFiles{})
			}
			native := newNative()
			if name == "p4" && !test.opened {
				spec, err := runner.Run(root, "p4", "client", "-o")
				if err != nil {
					t.Fatal(err)
				}
				spec = strings.Replace(spec, "noallwrite", "allwrite", 1)
				if _, err := runner.RunRaw(root, "p4", []byte(spec), "client", "-i"); err != nil {
					t.Fatal(err)
				}
			}
			const leaf = ".gates/config.json"
			path := filepath.Join(root, filepath.FromSlash(leaf))
			base, baselineEntry := trackedProjectConfiguration(t, native, []byte("original configuration\n"), runner)
			handle := vcs.PlanWorkspace(name, base, "configuration", "candidate")
			workspace := filepath.Join(nativeFixtureDirectory(t), "candidate")
			if err := native.CreateWorkspace(workspace, base, "candidate input", handle); err != nil {
				t.Fatal(err)
			}
			candidate := native.At(workspace, handle)
			if err := os.WriteFile(filepath.Join(workspace, "app.go"), []byte("package command\nfunc Valid(s string) bool { return len(s) > 1 }\n"), 0644); err != nil {
				t.Fatal(err)
			}
			if err := candidate.Track([]string{"app.go"}); err != nil {
				t.Fatal(err)
			}
			if err := candidate.Commit("verified candidate", "HEAD"); err != nil {
				t.Fatal(err)
			}
			source, err := candidate.Resolve()
			if err != nil {
				t.Fatal(err)
			}
			digest, err := candidate.TreeDigest(source)
			if err != nil {
				t.Fatal(err)
			}
			if name == "p4" && test.opened {
				if _, err := runner.Run(root, "p4", "edit", leaf); err != nil {
					t.Fatal(err)
				}
			}
			body := []byte("saved project configuration\n")
			if err := writeFileAtomic(path, body, 0600); err != nil {
				t.Fatal(err)
			}
			f := &Application{root: root, vcs: native, admission: *testAdmission(t, root, "configuration", "sha256:configuration", fixtureProvider)}
			params := workflow.CandidateParameters{Stage: "PROMOTION", Promotion: &workflow.PromotionParameters{Source: source, SourceDigest: digest, TargetRoot: root, TargetBase: base, TargetStart: workflow.PromotionObservation{Head: base}, Message: "独立于运行目录的候选\n\n" + deliveryMark + "runtime"}}
			pending, err := native.Pending(base, source)
			if err != nil || !pending.Clean {
				t.Fatalf("saved configuration blocked readiness: %+v %v", pending, err)
			}

			originalCode, err := os.ReadFile(filepath.Join(root, "app.go"))
			if err != nil {
				t.Fatal(err)
			}
			if name == "p4" {
				if _, err := runner.Run(root, "p4", "edit", "app.go"); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(root, "app.go"), []byte("package command // pending user code\n"), 0644); err != nil {
				t.Fatal(err)
			}
			if pending, err := native.Pending(base, base); err != nil || pending.Clean {
				t.Fatalf("user code did not block pending readiness: %+v %v", pending, err)
			}
			invoked := false
			if _, complete, err := f.promoteCandidate(&workflow.State{}, workflow.HostActionIntent{}, params, true, &invoked); err == nil || complete || invoked {
				t.Fatalf("user code promotion completed=%t invoked=%t error=%v", complete, invoked, err)
			}
			if name == "p4" {
				if _, err := runner.Run(root, "p4", "revert", "app.go"); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(filepath.Join(root, "app.go"), originalCode, 0644); err != nil {
				t.Fatal(err)
			}
			if test.lost {
				runner.interruptDelivery = true
				if _, complete, err := f.promoteCandidate(&workflow.State{}, workflow.HostActionIntent{}, params, true, new(bool)); err == nil || complete || !runner.lost {
					t.Fatalf("completed submission response was not lost: complete=%t error=%v", complete, err)
				}
				f = &Application{root: root, vcs: newNative(), admission: f.admission}
			}
			final := ""
			for range 2 {
				result, complete, err := f.promoteCandidate(&workflow.State{}, workflow.HostActionIntent{}, params, true, new(bool))
				if err != nil || !complete || result.Candidate == nil || result.Candidate.Identity == base || final != "" && result.Candidate.Identity != final {
					t.Fatalf("runtime-only promotion = %+v complete=%t error=%v", result, complete, err)
				}
				final = result.Candidate.Identity
				if after, err := os.ReadFile(path); err != nil || !bytes.Equal(after, body) {
					t.Fatalf("promotion changed saved configuration: %q %v", after, err)
				}
				if entry, err := native.Entry(final, leaf); err != nil || entry != baselineEntry {
					t.Fatalf("promotion committed saved configuration: %q %v", entry, err)
				}
				f = &Application{root: root, vcs: newNative(), admission: f.admission}
			}
		})
	}
}

func TestConfirmedRequirementTargetIgnoresTrackedRuntimeChanges(t *testing.T) {
	requireEndToEnd(t)
	root := t.TempDir()
	base := snapshotRepoCommits(t, root)[0]
	native := (Dependencies{}).projectVCSProvider(root, root, StartRequest{VCS: "git"}, vcs.RuntimeFiles{})
	const configuration = ".gates/config.json"
	path := filepath.Join(root, filepath.FromSlash(configuration))
	trackedProjectConfiguration(t, native, []byte("original settings\n"), nil)
	body := []byte(validationDocument + "\n")
	if err := os.WriteFile(filepath.Join(root, "requirements.md"), body, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("saved settings\n"), 0600); err != nil {
		t.Fatal(err)
	}
	receipt := testReceipt()
	state := &workflow.State{IntakeConfirmationReceipt: &receipt, Validation: &workflow.Validation{RequirementRevision: RequirementContentRevision(body), Candidate: &qa.ValidationCandidate{Identity: base}, Waves: []workflow.ValidationWave{{}}}}
	if allowed, err := confirmedRequirementTarget(state, base, native); err != nil || !allowed {
		t.Fatalf("confirmed requirement plus saved settings = %t %v", allowed, err)
	}
	if err := os.WriteFile(filepath.Join(root, "app.go"), []byte("package main // user change\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if allowed, err := confirmedRequirementTarget(state, base, native); err != nil || allowed {
		t.Fatalf("unconfirmed code accepted with the requirement = %t %v", allowed, err)
	}
}
