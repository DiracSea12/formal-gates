package vcs

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestRecordsUseSharedWriteOwnership(t *testing.T) {
	provider := (&Provider{}).WithRecords("findings.csv", "decisions.log", "NOTES", "notes.md").WithDeliveryPaths([]string{"guide.csv"})
	for _, tc := range []struct {
		path string
		want bool
	}{
		{"findings.csv", true},
		{"decisions.log", true},
		{"NOTES", true},
		{"notes.md", true},
		{"guide.csv", false},
		{"app.go", false},
		{"config.json", false},
		{".gates/engine/run/state.json", false},
	} {
		t.Run(tc.path, func(t *testing.T) {
			if got := provider.recordPath(tc.path); got != tc.want {
				t.Fatalf("recordPath(%q) = %t, want %t", tc.path, got, tc.want)
			}
			if (&Provider{}).recordPath(tc.path) {
				t.Fatal("owned workspace excluded a project input")
			}
		})
	}
}

func TestDeclaredDeliveryKeepsIndependentRecords(t *testing.T) {
	p := realRepo(t)
	base, err := p.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	records := map[string]string{"findings.csv": "finding,status\n", "decisions.log": "owner decision\n", "NOTES": "pending findings\n"}
	for path, body := range records {
		if err := os.WriteFile(filepath.Join(p.root, path), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.Track([]string{"findings.csv"}); err != nil {
		t.Fatal(err)
	}
	staged, err := p.runner.Run(p.root, "git", "ls-files", "--stage", "findings.csv")
	if err != nil {
		t.Fatal(err)
	}
	paths := []string{"guide.csv"}
	if err := os.WriteFile(filepath.Join(p.root, paths[0]), []byte("documented,delivery\n"), 0600); err != nil {
		t.Fatal(err)
	}
	native := p.WithRecords("findings.csv", "decisions.log", "NOTES").WithDeliveryPaths(paths)
	if changed, err := native.ChangedPathsFrom(base); err != nil || !slices.Equal(changed, paths) {
		t.Fatalf("candidate inputs = %v, %v; want %v", changed, err, paths)
	}
	if _, _, err := native.ValidateDeclaredChanges(base, paths); err != nil {
		t.Fatal(err)
	}
	if err := native.Track(paths); err != nil {
		t.Fatal(err)
	}
	if err := native.CommitPaths("develop", base, paths); err != nil {
		t.Fatal(err)
	}
	source, err := native.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	digest, err := native.TreeDigest(source)
	if err != nil {
		t.Fatal(err)
	}
	start, err := native.ObservePromotion()
	if err != nil {
		t.Fatal(err)
	}
	plan := PromotionPlan{Source: source, SourceDigest: digest, TargetBase: base, TargetStart: start, Message: "delivery"}
	for range 2 {
		prefix, err := native.PromotionPrefix(plan)
		if err != nil {
			t.Fatal(err)
		}
		end, err := native.AdvancePromotion(plan, prefix, func() error { return nil }, func(write func() error) error { return write() })
		if err != nil || end.Tree != digest {
			t.Fatalf("delivery = %+v, %v", end, err)
		}
		for path, body := range records {
			if data, err := os.ReadFile(filepath.Join(p.root, path)); err != nil || string(data) != body {
				t.Fatalf("record %s = %q, %v", path, data, err)
			}
			if entry, err := p.Entry(end.Head, path); err != nil || entry != "" {
				t.Fatalf("record %s entered delivery: %s, %v", path, entry, err)
			}
		}
		if got, err := p.runner.Run(p.root, "git", "ls-files", "--stage", "findings.csv"); err != nil || got != staged {
			t.Fatalf("staged record = %q, %v; want %q", got, err, staged)
		}
	}
}

func TestDeliveryPreservesStagedAndUntrackedRecords(t *testing.T) {
	for _, staged := range []bool{false, true} {
		t.Run(map[bool]string{false: "working", true: "staged"}[staged], func(t *testing.T) {
			p := realRepo(t)
			base, err := p.Resolve()
			if err != nil {
				t.Fatal(err)
			}
			write := func(path, body string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(p.root, path), []byte(body), 0600); err != nil {
					t.Fatal(err)
				}
			}
			write("notes.md", "owner decisions\n")
			write("loose.md", "new findings\n")
			if staged {
				if err := p.Track([]string{"notes.md"}); err != nil {
					t.Fatal(err)
				}
			}
			native := p.WithRecords("notes.md", "loose.md").WithDeliveryPaths([]string{"app.go"})
			for _, body := range []string{"package app\n", "package app\nvar Ready = true\n"} {
				write("app.go", body)
				if _, _, err := native.ValidateDeclaredChanges(base, []string{"app.go"}); err != nil {
					t.Fatal(err)
				}
				if err := native.Track([]string{"app.go"}); err != nil {
					t.Fatal(err)
				}
				if err := native.CommitPaths("develop", "HEAD", []string{"app.go"}); err != nil {
					t.Fatal(err)
				}
			}
			source, err := native.Resolve()
			if err != nil {
				t.Fatal(err)
			}
			digest, err := native.TreeDigest(source)
			if err != nil {
				t.Fatal(err)
			}
			start, err := native.ObservePromotion()
			if err != nil {
				t.Fatal(err)
			}
			plan := PromotionPlan{Source: source, SourceDigest: digest, TargetBase: base, TargetStart: start, Message: "delivery", AllowUnstaged: func() (bool, error) { return false, nil }}
			current, err := native.PromotionPrefix(plan)
			if err != nil {
				t.Fatal(err)
			}
			current, err = native.AdvancePromotion(plan, current, func() error { return nil }, func(write func() error) error { return write() })
			if err != nil {
				t.Fatal(err)
			}
			if current.Tree != digest {
				t.Fatal("delivery changed candidate values")
			}
			if count, err := p.CommitCount(base, current.Head); err != nil || count != 1 {
				t.Fatalf("delivery history %d %v", count, err)
			}
			for path, want := range map[string]string{"notes.md": "owner decisions\n", "loose.md": "new findings\n"} {
				if data, err := os.ReadFile(filepath.Join(p.root, path)); err != nil || string(data) != want {
					t.Fatalf("record %s lost: %q %v", path, data, err)
				}
				if entry, err := p.Entry(current.Head, path); err != nil || entry != "" {
					t.Fatalf("record absorbed into candidate: %s %v", path, err)
				}
			}
			if staged {
				out, err := p.runner.Run(p.root, "git", "diff", "--cached", "--name-only")
				if err != nil || out != "notes.md" {
					t.Fatalf("staged record lost: %q %v", out, err)
				}
			}
			replay, err := native.PromotionPrefix(plan)
			if err != nil {
				t.Fatal(err)
			}
			if done, err := native.PromotionComplete(plan, replay); err != nil || !done {
				t.Fatalf("replay %t %v", done, err)
			}
		})
	}
}

func TestDeliveryPreservesCandidateModesAndStagedRecords(t *testing.T) {
	p := realRepo(t)
	git := func(args ...string) string {
		t.Helper()
		out, err := p.runner.Run(p.root, "git", args...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	base := git("rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(p.root, "app.go"), []byte("package app\n"), 0644); err != nil {
		t.Fatal(err)
	}
	git("add", "app.go")
	git("update-index", "--chmod=+x", "app.go")
	git("commit", "-qm", "Executable input")
	source := git("rev-parse", "HEAD")
	git("reset", "--hard", base)
	if err := os.WriteFile(filepath.Join(p.root, "notes.md"), []byte("owner record\n"), 0644); err != nil {
		t.Fatal(err)
	}
	git("add", "notes.md")
	record := git("ls-files", "--stage", "notes.md")
	native := p.WithRecords("notes.md", "loose.md").WithDeliveryPaths([]string{"app.go"})
	digest, err := native.TreeDigest(source)
	if err != nil {
		t.Fatal(err)
	}
	start, err := native.ObservePromotion()
	if err != nil {
		t.Fatal(err)
	}
	plan := PromotionPlan{Source: source, SourceDigest: digest, TargetBase: base, TargetStart: start, Message: "delivery"}
	end, err := native.AdvancePromotion(plan, start, func() error { return nil }, func(write func() error) error { return write() })
	if err != nil {
		t.Fatal(err)
	}
	if end.Tree != digest || git("ls-files", "--stage", "notes.md") != record || git("rev-list", "--count", base+"..HEAD") != "1" {
		t.Fatal("delivery changed the candidate mode, staged record or final history")
	}
	replay, err := native.PromotionPrefix(plan)
	if err != nil {
		t.Fatal(err)
	}
	if complete, err := native.PromotionComplete(plan, replay); err != nil || !complete || replay.Head != end.Head {
		t.Fatalf("completed promotion did not replay: %v %v", complete, err)
	}
}

func TestResourceInventoryIncludesMissingWorktreesAndProtectsActiveOwners(t *testing.T) {
	p := realRepo(t)
	base, err := p.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(p.root, ".gates", "qa-isolation", "orphan")
	if err := p.AddWorktree(path, base); err != nil {
		t.Fatal(err)
	}
	ref := "refs/formal-gates/orphan/development"
	if err := p.Pin(ref, base); err != nil {
		t.Fatal(err)
	}
	items, _, err := p.ResourceInventory()
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 {
		t.Fatal(items)
	}
	for _, r := range items {
		r.Active = true
		if err := p.CleanupResidue(r); err == nil {
			t.Fatal("active resource removed")
		}
	}
	// Simulate removal of a state projection and checkout directory independently.
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	items, _, err = p.ResourceInventory()
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 {
		t.Fatal("missing directory hid registration", items)
	}
	for _, r := range items {
		if err := p.CleanupResidue(r); err != nil {
			t.Fatal(err)
		}
	}
	items, _, err = p.ResourceInventory()
	if err != nil || len(items) != 0 {
		t.Fatalf("residue %v %v", items, err)
	}
	if _, err := p.Resolve(); err != nil {
		t.Fatal("project removed", err)
	}
}
