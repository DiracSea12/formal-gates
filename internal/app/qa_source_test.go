package app

import (
	"os"
	"path/filepath"
	"testing"
)

func writeGoTestSource(t *testing.T, workspace, file, source string) {
	t.Helper()
	filename := filepath.Join(workspace, file)
	if err := os.MkdirAll(filepath.Dir(filename), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filename, []byte(source), 0644); err != nil {
		t.Fatal(err)
	}
}

func TestGoTestReferenceRejectsInvalidReferencesWithoutGuessing(t *testing.T) {
	workspace := t.TempDir()
	writeGoTestSource(t, workspace, "value_test.go", "package sample\nimport \"testing\"\nfunc TestValue(t *testing.T) {}\nfunc Testlower(t *testing.T) {}\n")
	for _, ref := range []string{
		"missing_test.go::TestValue",
		"../value_test.go::TestValue",
		filepath.Join(workspace, "value_test.go") + "::TestValue",
		"value_test.go::Testlower",
		"value_test.go::Value",
		"value_test.go::TestValue::extra",
		"value_test.go::TestValue/subtest",
		"value_test.go#TestValue",
		"value.go::TestValue",
		"behavior.spec.ts::TestValue",
		"TestValue",
	} {
		t.Run(ref, func(t *testing.T) {
			if err := validateGoTestSource(workspace, ref); err == nil {
				t.Fatal("unsupported reference accepted")
			}
		})
	}
}

func TestGoTestReferenceRequiresWorkspace(t *testing.T) {
	for _, workspace := range []string{"", "  "} {
		if err := validateGoTestSource(workspace, "value_test.go::TestValue"); err == nil {
			t.Fatal("missing workspace accepted")
		}
	}
}
