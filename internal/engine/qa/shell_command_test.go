package qa_test

import (
	"os/exec"
	"runtime"
	"testing"

	"formal-gates/internal/engine/qa"
	"formal-gates/internal/harness"
)

func TestOperationExecutesExplicitInterpreterOnCurrentPlatform(t *testing.T) {
	command, expected := `sh -c "printf '%s' 'two words'"`, "two words"
	if runtime.GOOS == "windows" {
		command = `powershell -NoProfile -Command "[Console]::Write('two words')"`
	}
	argv, err := (qa.Operation{Kind: qa.OperationShell, Command: command}).Invocation()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	harness.ApplyNativeCommandLine(cmd)
	body, err := cmd.Output()
	if err != nil || string(body) != expected {
		t.Fatalf("platform shell execution: %q %v", body, err)
	}
}
