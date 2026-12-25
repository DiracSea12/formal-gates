package validate_test

import (
	"formal-gates/internal/installation"
	"formal-gates/internal/prompts"
	"os"
	"path/filepath"
	"reflect"

	"testing"
)

func TestGateDiscoveryIsLexicalAndFileDriven(t *testing.T) {
	root := promptPackage(t, map[string]string{"z-last": "last checks", "a-first": "first checks", "a-first-child": "child checks"})
	catalog, err := prompts.LoadPromptCatalog(root)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := catalog.Gates, []prompts.PromptDefinition{{ID: "a-first", Content: "first checks"}, {ID: "a-first-child", Content: "child checks"}, {ID: "z-last", Content: "last checks"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("gate order=%v want=%v", got, want)
	}
	writeTestFile(t, filepath.Join(root, "gates", "middle.md"), "middle checks\n")
	added, err := prompts.LoadPromptCatalog(root)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := added.Gates, []prompts.PromptDefinition{{ID: "a-first", Content: "first checks"}, {ID: "a-first-child", Content: "child checks"}, {ID: "middle", Content: "middle checks"}, {ID: "z-last", Content: "last checks"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("added gate order=%v", got)
	}
	if err := os.Remove(filepath.Join(root, "gates", "a-first.md")); err != nil {
		t.Fatal(err)
	}
	removed, err := prompts.LoadPromptCatalog(root)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := removed.Gates, []prompts.PromptDefinition{{ID: "a-first-child", Content: "child checks"}, {ID: "middle", Content: "middle checks"}, {ID: "z-last", Content: "last checks"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("removed gate order=%v", got)
	}
}

func TestPackageRouteCandidatesUsePromptCatalog(t *testing.T) {
	root := promptPackage(t, map[string]string{"z-last": "last checks", "a-first": "first checks"})
	candidates, err := prompts.PackageRouteCandidates(root)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := candidates, []string{"a-first", "z-last"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("candidates=%v want=%v", got, want)
	}

	emptyRoot := promptPackage(t, nil)
	emptyCandidates, err := prompts.PackageRouteCandidates(emptyRoot)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := emptyCandidates, []string{}; !reflect.DeepEqual(got, want) {
		t.Fatalf("empty candidates=%v want=%v", got, want)
	}

	if _, err := prompts.PackageRouteCandidates(t.TempDir()); err == nil {
		t.Fatal("invalid prompt package was accepted")
	}
}

func TestGateDiscoveryIgnoresUnrelatedDirectEntries(t *testing.T) {
	root := promptPackage(t, map[string]string{"quality": "checks"})
	if err := os.Mkdir(filepath.Join(root, "gates", "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(root, "gates", "notes.txt"), "not a gate\n")

	catalog, err := prompts.LoadPromptCatalog(root)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := catalog.Gates, []prompts.PromptDefinition{{ID: "quality", Content: "checks"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("gates=%v want=%v", got, want)
	}
}

func TestGateDiscoveryRejectsInvalidDirectEntries(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		make func(string)
	}{
		{"bad-id", func(root string) { writeTestFile(t, filepath.Join(root, "gates", "Bad.md"), "bad") }},
		{"empty", func(root string) { writeTestFile(t, filepath.Join(root, "gates", "empty.md"), " \n") }},
		{"invalid-utf8", func(root string) {
			if err := os.WriteFile(filepath.Join(root, "gates", "bad.md"), []byte{0xff}, 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"directory", func(root string) {
			if err := os.Mkdir(filepath.Join(root, "gates", "nested.md"), 0o700); err != nil {
				t.Fatal(err)
			}
		}},
		{"reserved-qa", func(root string) {
			writeTestFile(t, filepath.Join(root, "gates", "qa.md"), "collides with built-in QA")
		}},
		{"reserved-blackbox", func(root string) {
			writeTestFile(t, filepath.Join(root, "gates", "blackbox.md"), "collides with the blackbox QA mode")
		}},
		{"reserved-whitebox", func(root string) {
			writeTestFile(t, filepath.Join(root, "gates", "whitebox.md"), "collides with the whitebox QA mode")
		}},
		{"reserved-merge-qa", func(root string) {
			writeTestFile(t, filepath.Join(root, "gates", "merge-qa.md"), "collides with the merge QA mode")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := promptPackage(t, map[string]string{"good": "checks"})
			tc.make(root)
			if _, err := prompts.LoadPromptCatalog(root); err == nil {
				t.Fatal("invalid gate entry was accepted")
			}
		})
	}
}

func TestActionCatalogIsFixedWhileGatesRemainFileDriven(t *testing.T) {
	for _, mutate := range []func(string){
		func(root string) {
			if err := os.Remove(filepath.Join(root, "prompts", "actions", "qa-review-blackbox.md")); err != nil {
				t.Fatal(err)
			}
		},
		func(root string) {
			writeTestFile(t, filepath.Join(root, "prompts", "actions", "extra.md"), "extra action\n")
		},
	} {
		root := promptPackage(t, map[string]string{"quality": "checks"})
		mutate(root)
		if _, err := prompts.LoadPromptCatalog(root); err == nil {
			t.Fatal("changed fixed action catalog was accepted")
		}
	}
}

func promptPackage(t *testing.T, gates map[string]string) string {
	t.Helper()
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "formal-gates.manifest.json"), `{"package_parts":["formal-gates.manifest.json","prompts/","gates/"]}`)
	writeTestFile(t, filepath.Join(root, "prompts", "reviewer-base.md"), "shared contract\n")
	if err := os.MkdirAll(filepath.Join(root, "gates"), 0o700); err != nil {
		t.Fatal(err)
	}
	catalog, err := prompts.LoadPromptCatalog(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	for _, action := range catalog.Actions {
		writeTestFile(t, filepath.Join(root, "prompts", "actions", action.ID+".md"), action.Content)
	}
	for id, text := range gates {
		writeTestFile(t, filepath.Join(root, "gates", id+".md"), text+"\n")
	}
	return root
}
func writeTestFile(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestActionsBindCatalogAndPackageContent(t *testing.T) {
	t.Parallel()
	root := promptPackage(t, map[string]string{"quality": "checks"})
	before, err := prompts.LoadPromptCatalog(root)
	if err != nil {
		t.Fatal(err)
	}
	inventory, err := installation.PackageReceipt(root)
	if err != nil {
		t.Fatal(err)
	}
	for index, action := range before.Actions {
		t.Run(action.ID, func(t *testing.T) {
			if _, gate := before.Gate(action.ID); gate {
				t.Fatal("action payload became a gate")
			}
			path := filepath.Join(root, "prompts", "actions", action.ID+".md")
			found := false
			for _, entry := range inventory.Entries {
				if entry.Path == filepath.ToSlash(filepath.Join("prompts", "actions", action.ID+".md")) {
					found = true
				}
			}
			if !found {
				t.Fatal("action payload missing from original package inventory")
			}
			writeTestFile(t, path, action.Content+"\nAdditional action duty.\n")
			after, err := prompts.LoadPromptCatalog(root)
			if err != nil {
				t.Fatal(err)
			}
			receipt, err := installation.PackageReceipt(root)
			if err != nil {
				t.Fatal(err)
			}
			if inventory.Digest == receipt.Digest {
				t.Fatal("action body change escaped package binding")
			}
			wantActions := append([]prompts.PromptDefinition(nil), before.Actions...)
			wantActions[index].Content = action.Content + "\nAdditional action duty."
			if !reflect.DeepEqual(after.Actions, wantActions) {
				t.Fatal("catalog did not load the exact changed action payload and unchanged other actions")
			}
			if got, ok := after.Action(action.ID); !ok || !reflect.DeepEqual(got, wantActions[index]) {
				t.Fatal("action lookup did not return the exact changed payload")
			}
			if before.Base != after.Base || !reflect.DeepEqual(before.Gates, after.Gates) || !reflect.DeepEqual(before.RouteCandidates(), after.RouteCandidates()) {
				t.Fatal("action payload changed shared/gate/route content")
			}
			writeTestFile(t, path, action.Content)
		})
	}
}

func TestActionCatalogRejectsIncompletePayloads(t *testing.T) {
	t.Parallel()
	for _, missing := range prompts.RequiredActionIDs {
		t.Run(missing, func(t *testing.T) {
			root := promptPackage(t, nil)
			if err := os.Remove(filepath.Join(root, "prompts", "actions", missing+".md")); err != nil {
				t.Fatal(err)
			}
			if _, err := prompts.LoadPromptCatalog(root); err == nil {
				t.Fatal("catalog accepted a missing required action payload")
			}
		})
	}
}
