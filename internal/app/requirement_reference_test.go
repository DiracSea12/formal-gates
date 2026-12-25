package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestRequirementReferencedMaterialsFollowPrecheckAndRevision(t *testing.T) {
	root := t.TempDir()
	write := func(path, content string) {
		t.Helper()
		target := filepath.Join(root, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	content := "[说明](<docs/with space.md>) [比例](docs/100%25.md)\n" +
		"同目录 ./notes.md，父目录 ../references/policy.md，项目 references/policy.md。\n" +
		"重复引用 `./notes.md`，远端 https://example.invalid/remote.md\n"
	write("requirements/main.md", content)
	write("requirements/docs/with space.md", "linked material\n")
	write("requirements/docs/100%.md", "percent path\n")
	write("requirements/notes.md", "original notes\n")
	write("references/policy.md", "project policy\n")
	preview, err := PrepareIntake(root, "requirements/main.md", "", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	expected := map[string]string{}
	expected["requirements/main.md"] = content
	expected["requirements/docs/with space.md"] = "linked material\n"
	expected["requirements/docs/100%.md"] = "percent path\n"
	expected["requirements/notes.md"] = "original notes\n"
	expected["references/policy.md"] = "project policy\n"
	if len(preview.Materials) != len(expected) {
		t.Fatalf("materials = %#v", preview.Materials)
	}
	for _, material := range preview.Materials {
		want, exists := expected[material.Path]
		if !exists || material.Content != want || material.Revision != RequirementContentRevision([]byte(want)) {
			t.Fatalf("unexpected frozen material: %#v", material)
		}
		delete(expected, material.Path)
	}
	write("requirements/notes.md", "revised notes\n")
	if _, err := CheckIntakeCandidate(root, preview.IntakeCandidate, false); err == nil {
		t.Fatal("changed referenced material retained its old candidate")
	}
	refreshed, err := PrepareIntake(root, "requirements/main.md", "", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if refreshed.IntakeCandidate.Digest == preview.IntakeCandidate.Digest {
		t.Fatal("referenced material change did not change the intake digest")
	}
	write("requirements/extra.md", "additional obligation\n")
	write("requirements/main.md", content+"\n`extra.md`\n")
	revised, err := intakeFiles{}.prepareConfirmed(root, &refreshed.IntakeCandidate, false)
	if err != nil {
		t.Fatal(err)
	}
	changes, _ := materialDelta(refreshed, revised)
	if len(revised.Materials) != 6 || len(changes) != 2 {
		t.Fatalf("revision materials = %#v; delta = %#v", revised.Materials, changes)
	}
}

func TestRequirementMaterialDeltaMatchesPathsAcrossAdditionsAndRemovals(t *testing.T) {
	base := IntakePreview{Materials: []IntakeMaterial{
		{Path: "kept.md", Content: "kept", Revision: "kept"},
		{Path: "removed.md", Content: "removed", Revision: "removed"},
		{Path: "changed.md", Content: "before", Revision: "before"},
	}}
	candidate := IntakePreview{Materials: []IntakeMaterial{
		{Path: "added.md", Content: "added", Revision: "added"},
		{Path: "changed.md", Content: "after", Revision: "after"},
		{Path: "kept.md", Content: "kept", Revision: "kept"},
	}}
	changes, _ := materialDelta(base, candidate)
	if len(changes) != 3 {
		t.Fatalf("delta = %#v", changes)
	}
	expected := map[string][2]string{}
	expected["added.md"] = [2]string{"", "added"}
	expected["changed.md"] = [2]string{"before", "after"}
	expected["removed.md"] = [2]string{"removed", ""}
	for _, change := range changes {
		want, exists := expected[change.Path]
		if !exists || change.BaseRevision != want[0] || change.CandidateRevision != want[1] || len(change.Hunks) == 0 {
			t.Fatalf("unexpected delta: %#v", change)
		}
		delete(expected, change.Path)
	}
}

func TestRequirementReferencesExcludeDevelopmentPlanArtifacts(t *testing.T) {
	root := t.TempDir()
	plan := commandPlan()
	plan.Batches[0].Artifacts = []string{"planned-output.md"}
	encoded, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	content := "Read `reference.md`.\n\n\x60\x60\x60formal-gates-plan\n" + string(encoded) + "\n\x60\x60\x60\n"
	for name, body := range map[string]string{"requirements.md": content, "reference.md": "Frozen input", "planned-output.md": "Delivery output"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	preview, err := PrepareIntake(root, "requirements.md", "", nil, false)
	if err != nil || len(preview.Materials) != 2 {
		t.Fatalf("plan artifacts became requirement references: %#v %v", preview.Materials, err)
	}
	for _, material := range preview.Materials {
		if material.Path == "planned-output.md" {
			t.Fatal("planned output was frozen as a business reference")
		}
	}
}

func TestRequirementRevisionRefreshesReferencedMaterials(t *testing.T) {
	for _, operation := range []string{"rename", "remove", "delete", "explicit"} {
		t.Run(operation, func(t *testing.T) {
			root := t.TempDir()
			write := func(path, content string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(root, path), []byte(content), 0600); err != nil {
					t.Fatal(err)
				}
			}
			write("requirements.md", "Read `reference.md`.\n")
			write("reference.md", "Reference obligation\n")
			write("selected.md", "Explicit obligation\n")
			selected := []string{"selected.md"}
			if operation == "explicit" {
				selected = append(selected, "reference.md")
			}
			original, err := PrepareIntake(root, "requirements.md", "", selected, false)
			if err != nil {
				t.Fatal(err)
			}
			encoded, err := json.Marshal(original.IntakeCandidate)
			if err != nil {
				t.Fatal(err)
			}
			var receipt IntakeConfirmationReceipt
			if err := json.Unmarshal(encoded, &receipt); err != nil {
				t.Fatal(err)
			}
			content := "Reference no longer required.\n"
			if operation == "rename" {
				if err := os.Rename(filepath.Join(root, "reference.md"), filepath.Join(root, "renamed.md")); err != nil {
					t.Fatal(err)
				}
				content = "Read `renamed.md`.\n"
			} else if operation == "delete" {
				if err := os.Remove(filepath.Join(root, "reference.md")); err != nil {
					t.Fatal(err)
				}
			}
			write("requirements.md", content)
			revised, err := intakeFiles{}.prepareConfirmed(root, &receipt, false)
			if err != nil {
				t.Fatal(err)
			}
			expected := map[string]string{"requirements.md": content, "selected.md": "Explicit obligation\n"}
			if operation == "rename" {
				expected["renamed.md"] = "Reference obligation\n"
			} else if operation == "explicit" {
				expected["reference.md"] = "Reference obligation\n"
			}
			if len(revised.Materials) != len(expected) {
				t.Fatalf("revised materials = %#v", revised.Materials)
			}
			for _, material := range revised.Materials {
				want, exists := expected[material.Path]
				if !exists || material.Content != want || material.Revision != RequirementContentRevision([]byte(want)) {
					t.Fatalf("unexpected revised material: %#v", material)
				}
			}
			for _, artifact := range revised.IntakeCandidate.Artifacts {
				if artifact.Referenced != (artifact.Path == "renamed.md") {
					t.Fatalf("material selection source changed: %#v", artifact)
				}
			}
			changes, _ := materialDelta(original, revised)
			wantChanges := 2
			if operation == "rename" {
				wantChanges = 3
			} else if operation == "explicit" {
				wantChanges = 1
			}
			if len(changes) != wantChanges {
				t.Fatalf("material delta = %#v", changes)
			}
		})
	}
}

func TestRequirementReferencesIgnoreProseAndBinaryFiles(t *testing.T) {
	root := t.TempDir()
	content := "Use `runner` and `runner.exe`. Read `notes.md` and `docs/README`. " +
		"An incomplete quote: `notes.md\"` and an unclosed quote: \".\n"
	if err := os.MkdirAll(filepath.Join(root, "docs"), 0755); err != nil {
		t.Fatal(err)
	}
	for path, body := range map[string]string{
		"docs/README":     "Extensionless project documentation\n",
		"requirements.md": content,
		"runner":          "\x00\x01executable",
		"runner.exe":      "MZ\x00binary",
		"notes.md":        "Documented obligation\n",
	} {
		if err := os.WriteFile(filepath.Join(root, path), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	preview, err := PrepareIntake(root, "requirements.md", "", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(preview.Materials) != 3 || len(preview.IntakeCandidate.Artifacts) != 3 {
		t.Fatalf("prose or binary became intake material: %#v", preview.Materials)
	}
	for _, material := range preview.Materials {
		if material.Path != "requirements.md" && (material.Path != "notes.md" || material.Content != "Documented obligation\n") && (material.Path != "docs/README" || material.Content != "Extensionless project documentation\n") {
			t.Fatalf("unexpected material: %#v", material)
		}
	}
}
