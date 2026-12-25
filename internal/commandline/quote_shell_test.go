package commandline

import (
	"bytes"
	"os/exec"
	"reflect"
	"strings"
	"testing"
)

func TestPOSIXHookArgumentsRemainLiteral(t *testing.T) {
	shell, err := exec.LookPath("sh")
	if err != nil {
		t.Fatal("POSIX shell required for hook argument oracle:", err)
	}
	t.Setenv("FG_HOOK_SEGMENT", "expanded")
	arguments := []string{
		"/tmp/fg$FG_HOOK_SEGMENT/job with spaces",
		"/tmp/fg$FG_HOOK_SEGMENT/job",
		"/tmp/fg`printf expanded`/job with spaces",
		"/tmp/O'Reilly/job with spaces",
		"/tmp/back\\slash/job",
		"/tmp/glob*/job",
		"",
	}
	var command strings.Builder
	command.WriteString("printf '%s\\0'")
	for _, arg := range arguments {
		command.WriteByte(' ')
		command.WriteString(quotePOSIXArg(arg))
	}
	cmd := exec.Command(shell, "-c", command.String())
	// Git sh must leave absolute POSIX-looking arguments unchanged on Windows.
	cmd.Env = append(cmd.Environ(), "MSYS_NO_PATHCONV=1")
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("shell argument oracle failed: %v: %s", err, output)
	}
	fields := bytes.Split(output, []byte{0})
	if len(fields) == 0 || len(fields[len(fields)-1]) != 0 {
		t.Fatalf("missing argv terminator: %q", output)
	}
	got := make([]string, len(fields)-1)
	for i := range got {
		got[i] = string(fields[i])
	}
	if !reflect.DeepEqual(got, arguments) {
		t.Fatalf("shell argv = %q, want %q", got, arguments)
	}
}

func TestPOSIXHookLeavesSafeExecutableUnquoted(t *testing.T) {
	if got := quotePOSIXArg("/opt/formal-gates/bin/formal-gates"); got != "/opt/formal-gates/bin/formal-gates" {
		t.Fatalf("safe executable unnecessarily quoted: %s", got)
	}
}
