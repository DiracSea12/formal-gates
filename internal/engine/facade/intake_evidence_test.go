package facade

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestIntakeEvidenceBindsOriginalContentWithoutWorkspaceReads(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "requirements.md"), []byte(validationDocument), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "solution.md"), []byte("# Solution\nComplete original solution.\n"), 0600); err != nil {
		t.Fatal(err)
	}
	original, err := PrepareIntake(root, "requirements.md", "solution.md", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "requirements.md"), []byte("Unrelated current workspace content.\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := validateIntakeEvidence(original, original.IntakeCandidate); err != nil {
		t.Fatal("original evidence depended on current workspace files", err)
	}
	for _, test := range []struct {
		name  string
		alter func(*IntakePreview)
	}{
		{"material body", func(preview *IntakePreview) { preview.Materials[0].Content += "Changed body.\n" }},
		{"requirement body", func(preview *IntakePreview) { preview.Content += "Changed body.\n" }},
		{"material revision", func(preview *IntakePreview) { preview.Materials[0].Revision = "another-revision" }},
		{"missing material", func(preview *IntakePreview) { preview.Materials = preview.Materials[:1] }},
		{"receipt binding", func(preview *IntakePreview) { preview.IntakeCandidate.Artifacts[0].Revision = "another-revision" }},
		{"requirement projection", func(preview *IntakePreview) { preview.RequirementDocument.ContentDigest = "another-digest" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			body, err := json.Marshal(original)
			if err != nil {
				t.Fatal(err)
			}
			var candidate IntakePreview
			if err := json.Unmarshal(body, &candidate); err != nil {
				t.Fatal(err)
			}
			test.alter(&candidate)
			if err := validateIntakeEvidence(candidate, original.IntakeCandidate); err == nil {
				t.Fatal("altered evidence retained the original content binding")
			}
		})
	}
}
