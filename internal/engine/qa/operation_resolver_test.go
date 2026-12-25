package qa

import (
	"reflect"
	"testing"
)

func TestGoTestReferenceValidatesExactFileFunctionAndPackageDirectory(t *testing.T) {
	for name, source := range map[string]string{
		"empty result list":     "package sample\nimport \"testing\"\nfunc TestValue(t *testing.T) () {}\n",
		"method with same name": "package sample\nimport \"testing\"\ntype sample struct{}\nfunc TestValue(t *testing.T) {}\nfunc (sample) TestValue() {}\n",
		"ordinary import":       "package sample\nimport \"testing\"\nfunc TestValue(t *testing.T) {}\nfunc TestValueOther(t *testing.T) {}\n",
		"external package":      "package sample_test\nimport check \"testing\"\nfunc TestValue(t *check.T) {}\n",
		"unnamed parameter":     "package sample\nimport \"testing\"\nfunc TestValue(*testing.T) {}\n",
		"dot import":            "package sample\nimport . \"testing\"\nfunc TestValue(t *T) {}\n",
	} {
		t.Run(name, func(t *testing.T) {
			file := "nested/value_test.go"
			ref := file + "::TestValue"
			if err := ValidateGoTestSource(file, ref, []byte(source)); err != nil {
				t.Fatal(err)
			}
			got, err := GoTestOperation(ref)
			if err != nil {
				t.Fatal(err)
			}
			want := GoTestInvocation{Directory: "nested", GoTestName: "TestValue", Operation: Operation{Kind: OperationArgv, Argv: []string{"go", "test", "-timeout=0", "-count=1", "-json", "-run", "^TestValue$", "."}}}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("invocation = %#v; want %#v", got, want)
			}
		})
	}
}

func TestGoTestReferenceRejectsMissingAmbiguousOrInvalidTestDeclarations(t *testing.T) {
	for name, source := range map[string]string{
		"missing":        "package sample\nimport \"testing\"\nfunc TestOther(t *testing.T) {}\n",
		"duplicate":      "package sample\nimport \"testing\"\nfunc TestValue(t *testing.T) {}\nfunc TestValue(t *testing.T) {}\n",
		"method":         "package sample\nimport \"testing\"\ntype sample struct{}\nfunc (sample) TestValue(t *testing.T) {}\n",
		"generic":        "package sample\nimport \"testing\"\nfunc TestValue[T any](t *testing.T) {}\n",
		"no parameter":   "package sample\nfunc TestValue() {}\n",
		"two parameters": "package sample\nimport \"testing\"\nfunc TestValue(t, other *testing.T) {}\n",
		"non pointer":    "package sample\nimport \"testing\"\nfunc TestValue(t testing.T) {}\n",
		"wrong type":     "package sample\nimport \"testing\"\nfunc TestValue(t *testing.B) {}\n",
		"wrong import":   "package sample\nimport testing \"elsewhere\"\nfunc TestValue(t *testing.T) {}\n",
		"no import":      "package sample\nfunc TestValue(t *testing.T) {}\n",
		"result":         "package sample\nimport \"testing\"\nfunc TestValue(t *testing.T) bool { return true }\n",
		"syntax":         "package sample\nfunc TestValue( {\n",
	} {
		t.Run(name, func(t *testing.T) {
			if err := ValidateGoTestSource("value_test.go", "value_test.go::TestValue", []byte(source)); err == nil {
				t.Fatal("invalid declaration accepted")
			}
		})
	}
}
