package qa

import (
	"encoding/json"
	"formal-gates/internal/commandline"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestManifestOperationsValidateVariants(t *testing.T) {
	for name, operation := range map[string]Operation{
		"argv":          {Kind: OperationArgv, Argv: []string{"tool", "", "a b", `"quoted"`, "$value"}, Stdin: "a\n\x00b"},
		"shell":         {Kind: OperationShell, Command: "printf '%s' \"$value\"\n", Stdin: "input\n"},
		"missing kind":  {Argv: []string{"tool"}},
		"unknown kind":  {Kind: "EXEC", Argv: []string{"tool"}},
		"missing argv":  {Kind: OperationArgv},
		"empty program": {Kind: OperationArgv, Argv: []string{"", "arg"}},
		"missing shell": {Kind: OperationShell},
		"argv mixed":    {Kind: OperationArgv, Argv: []string{"tool"}, Command: "tool"},
		"shell mixed":   {Kind: OperationShell, Argv: []string{""}, Command: "tool"},
	} {
		t.Run(name, func(t *testing.T) {
			wantValid := name == "argv" || name == "shell"
			for _, shared := range []bool{false, true} {
				c, _ := fixtureContract()
				if shared {
					c.Manifests[0].SharedSteps = []SharedStep{{ID: "prepare", Procedure: "prepare data", Operations: []Operation{operation}}}
					c.Manifests[0].Cases[0].SharedSteps = []string{"prepare"}
				} else {
					c.Manifests[0].Cases[0].Operations = []Operation{operation}
				}
				if err := c.Validate(); (err == nil) != wantValid {
					t.Fatalf("shared=%v validity=%v: %v", shared, wantValid, err)
				}
			}
		})
	}
}

func TestOperationJSONPreservesApprovedValues(t *testing.T) {
	want := []Operation{{Kind: OperationArgv, Argv: []string{"tool", "", "two words", `"quoted"`, "$value"}, Stdin: "input\n"}, {Kind: OperationShell, Command: "printf '%s' \"$value\"\n"}}
	data, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	var got []Operation
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("approved values changed: %#v != %#v", got, want)
	}
}

func TestManifestOperationsHaveOneInvocationSource(t *testing.T) {
	c, _ := fixtureContract()
	c.Manifests[1].Cases[0].Operations = []Operation{{Kind: OperationArgv, Argv: []string{"go", "test"}}}
	if err := c.Validate(); err == nil {
		t.Fatal("Go reference and operations accepted as two invocation sources")
	}
	c.Manifests[1].Cases[0].TestRef = "behavior.spec.ts::runs"
	if err := c.Validate(); err != nil {
		t.Fatalf("opaque reference with approved operations rejected: %v", err)
	}
	c.Manifests[1].Cases[0].Operations = nil
	if err := c.Validate(); err != nil {
		t.Fatalf("partial design without an execution recipe rejected: %v", err)
	}
}

func TestWhiteboxRecipeUsesApprovedOperationsWithoutTestReference(t *testing.T) {
	c, _ := fixtureContract()
	item := &c.Manifests[1].Cases[0]
	item.TestRef = ""
	item.Files = []string{"test_behavior.py"}
	item.Operations = []Operation{{Kind: OperationArgv, Argv: []string{"python3", "test_behavior.py"}}}
	if err := c.Validate(); err != nil {
		t.Fatal("approved whitebox recipe rejected", err)
	}
	item.PublicEntry = "app run"
	if err := c.Validate(); err == nil {
		t.Fatal("whitebox recipe accepted blackbox entry fields")
	}
	item.PublicEntry, item.Operations = "", nil
	if err := c.Validate(); err == nil {
		t.Fatal("whitebox case without reference or invocation accepted")
	}
}

func TestManifestDigestBindsCaseAndSharedOperations(t *testing.T) {
	for _, shared := range []bool{false, true} {
		c, _ := fixtureContract()
		operations := []Operation{{Kind: OperationArgv, Argv: []string{"tool", "first"}}}
		if shared {
			c.Manifests[0].SharedSteps = []SharedStep{{ID: "prepare", Procedure: "prepare data", Operations: operations}}
			c.Manifests[0].Cases[0].SharedSteps = []string{"prepare"}
		} else {
			c.Manifests[0].Cases[0].Operations = operations
		}
		before, err := c.manifestDigest()
		if err != nil {
			t.Fatal(err)
		}
		operations[0].Argv[1] = "second"
		after, err := c.manifestDigest()
		if err != nil {
			t.Fatal(err)
		}
		if before == after {
			t.Fatalf("shared=%v operation change absent from manifest digest", shared)
		}
	}
}

func TestTestFilesRequireExactUniqueRelations(t *testing.T) {
	m := AcceptanceManifest{Cases: []AcceptanceCase{{CaseID: "case", Files: []string{"assertion.bin"}, SharedSteps: []string{"setup"}}}, SharedSteps: []SharedStep{{ID: "setup", Files: []string{"fixture.data"}}, {ID: "orphan", Files: []string{"unrelated.data"}}}}
	if got := m.TestFiles(); !reflect.DeepEqual(got, []string{"assertion.bin", "fixture.data"}) {
		t.Fatalf("unrelated file granted test relation: %v", got)
	}
	for _, files := range [][]string{{"../app.py"}, {"."}, {"same", "same"}, {"./uncanonical"}} {
		if err := validateTestFiles(files, "case.files"); err == nil {
			t.Fatalf("invalid test file relation accepted: %v", files)
		}
	}
}

func TestOperationCommandExecutesLiteralArguments(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	body, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	name := "argument tool" + filepath.Ext(executable)
	if err := os.WriteFile(filepath.Join(directory, name), body, 0700); err != nil {
		t.Fatal(err)
	}
	executable = "." + string(os.PathSeparator) + name
	quote := func(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'" }
	want := []string{"", "a b", "can't", `"quoted"`, "$HOME", "*.md", "|", ";", "中文", `C:\Program Files\tool`, `\\server\share`}
	command := quote(executable) + " -test.run=^TestOperationArgumentEcho$ --"
	for _, value := range want {
		command += " " + quote(value)
	}
	operation, err := CommandOperation(command)
	if err != nil || operation.Kind != OperationArgv {
		t.Fatal("command did not bind direct arguments", err)
	}
	argv, err := CommandInvocation(command)
	if err != nil || len(argv) != len(want)+3 || argv[0] != executable {
		t.Fatal("command acquired an implicit interpreter", argv, err)
	}
	if err := validateCommandFixture(command); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "expanded.md"), []byte("glob fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	process := exec.Command(argv[0], argv[1:]...)
	process.Dir = directory
	process.Env = append(os.Environ(), "FORMAL_GATES_ARGUMENT_ECHO=1")
	output, err := process.CombinedOutput()
	if err != nil {
		t.Fatal(err, string(output))
	}
	var actual []string
	if err := json.Unmarshal(output, &actual); err != nil || !reflect.DeepEqual(actual, want) {
		t.Fatalf("argument values expanded or changed: %q %v", output, err)
	}
}

func TestOperationArgumentEcho(t *testing.T) {
	if os.Getenv("FORMAL_GATES_ARGUMENT_ECHO") != "1" {
		t.Skip("subprocess argument probe")
	}
	index := slices.Index(os.Args, "--")
	if index < 0 {
		os.Exit(2)
	}
	if err := json.NewEncoder(os.Stdout).Encode(os.Args[index+1:]); err != nil {
		os.Exit(3)
	}
	os.Exit(0)
}

func TestOperationCommandRejectsUnavailableExecutableAndIncompleteQuotes(t *testing.T) {
	for _, command := range []string{"", "''", "go 'unfinished", "go \"unfinished"} {
		if _, err := CommandOperation(command); err == nil {
			t.Fatalf("incomplete command accepted: %q", command)
		}
	}
	command := "formal-gates-unavailable-program argument"
	if err := validateCommandFixture(command); err == nil || !strings.Contains(err.Error(), "unavailable-program") || !strings.Contains(err.Error(), "PATH") {
		t.Fatal("binding did not report its unavailable executable", err)
	}
}

func TestCommandRejectsUnquotedShellOperators(t *testing.T) {
	for command, operator := range map[string]string{
		"node --check a.mjs && node --check b.mjs": "&&",
		"go test ./... || true":                    "||",
		"go test ./... | tee log":                  "|",
		"go vet ./...; go test ./...":              ";",
		"server &":                                 "&",
		"go test ./... > log":                      ">",
		"go test ./... 2>&1":                       ">",
		"program < input":                          "<",
	} {
		for _, invoke := range []func() error{
			func() error { _, err := CommandInvocation(command); return err },
			func() error { _, err := Operation{Kind: OperationShell, Command: command}.Invocation(); return err },
		} {
			err := invoke()
			if err == nil {
				t.Fatalf("%q would pass its shell operator to the program", command)
			}
			for _, part := range []string{`"` + operator + `"`, "sh -c", "pwsh -NoProfile -Command"} {
				if !strings.Contains(err.Error(), part) {
					t.Fatalf("%q rejection does not name %q: %v", command, part, err)
				}
			}
		}
	}
	for _, command := range []string{"sh -c 'node --check a.mjs && node --check b.mjs'", `go test -run "A|B" ./...`, "program 'a;b' 'x>y'"} {
		if _, err := CommandInvocation(command); err != nil {
			t.Fatalf("quoted operator rejected in %q: %v", command, err)
		}
	}
	if argv, err := (Operation{Kind: OperationArgv, Argv: []string{"program", "&&", "a|b"}}).Invocation(); err != nil || len(argv) != 3 {
		t.Fatal("exact arguments were read as shell text", argv, err)
	}
}

func TestOperationShellUsesDirectArgumentModel(t *testing.T) {
	operation := Operation{Kind: OperationShell, Command: "go 'two words' '' '$HOME' '*.md' '|' ';'"}
	argv, err := operation.Invocation()
	want := []string{"go", "two words", "", "$HOME", "*.md", "|", ";"}
	if err != nil || !reflect.DeepEqual(argv, want) {
		t.Fatal("SHELL acquired implicit interpreter or expansion", argv, err)
	}
	if err := validateExecutableFixture(operation); err != nil {
		t.Fatal(err)
	}
	operation.Command = "formal-gates-unavailable-tool argument"
	if err := validateExecutableFixture(operation); err == nil || !strings.Contains(err.Error(), "PATH") {
		t.Fatal("SHELL binding accepted unavailable executable", err)
	}
}

func TestOperationExecutableDefersPathsUntilExecution(t *testing.T) {
	for _, program := range []string{"./produced", filepath.Join(t.TempDir(), "produced")} {
		operation := Operation{Kind: OperationArgv, Argv: []string{program}}
		if err := validateExecutableFixture(operation); err != nil {
			t.Fatalf("path-based executable must be allowed before its preparation: %q: %v", program, err)
		}
		if err := validateCommandFixture("'" + program + "' argument"); err != nil {
			t.Fatalf("development and QA disagree about a produced executable: %v", err)
		}
	}
}

func TestOperationShellReportsUnclosedQuote(t *testing.T) {
	_, err := Operation{Kind: OperationShell, Command: "go 'unfinished"}.Invocation()
	if err == nil || !strings.Contains(err.Error(), "unclosed ' quote") {
		t.Fatalf("operation lost its actionable parser error: %v", err)
	}
}

func validateCommandFixture(command string) error {
	return validateExecutableFixture(Operation{Kind: OperationShell, Command: command})
}

func validateExecutableFixture(operation Operation) error {
	argv, err := operation.Invocation()
	if err != nil {
		return err
	}
	return commandline.ValidateExecutable(argv[0])
}
