package commandline

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"syscall"
	"testing"
)

func TestHookArgumentEcho(t *testing.T) {
	if os.Getenv("FORMAL_GATES_ARGUMENT_ECHO") != "1" {
		return
	}
	for i, arg := range os.Args {
		if arg == "--" {
			_ = json.NewEncoder(os.Stdout).Encode(os.Args[i+1:])
			os.Exit(0)
		}
	}
	os.Exit(2)
}

func TestHookCommandExecutesWindowsPaths(t *testing.T) {
	original, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(original)
	if err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(t.TempDir(), "Program Files", "O'Reilly")
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	executable := filepath.Join(directory, "arguments.exe")
	if err := os.WriteFile(executable, data, 0700); err != nil {
		t.Fatal(err)
	}
	for _, binary := range []string{original, executable} {
		arguments := []string{"C:/job's files", "C:/plain/job"}
		command := QuoteArg(binary) + " -test.run=^TestHookArgumentEcho$ -- " + QuoteArg(arguments[0]) + " " + QuoteArg(arguments[1])
		cmd := exec.Command(os.Getenv("ComSpec"))
		cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: `cmd.exe /d /s /c "` + command + `"`}
		cmd.Env = append(os.Environ(), "FORMAL_GATES_ARGUMENT_ECHO=1")
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("hook launch failed: %v: %s", err, output)
		}
		var got []string
		if err := json.Unmarshal(output, &got); err != nil {
			t.Fatalf("invalid hook reply: %v: %s", err, output)
		}
		if !reflect.DeepEqual(got, arguments) {
			t.Fatalf("hook arguments = %q, want %q", got, arguments)
		}
	}
}
