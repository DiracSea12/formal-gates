//go:build windows

package harness

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"unicode/utf16"

	"formal-gates/internal/coordination"
	"formal-gates/internal/jsondoc"
	"formal-gates/internal/processowner"
	"golang.org/x/sys/windows"
)

func startChild(cmd *exec.Cmd, owned bool) (func() error, error) {
	ApplyNativeCommandLine(cmd)
	return processowner.StartChild(cmd, owned)
}

// childProcessGroup is absent: Windows has no process groups to signal.
func childProcessGroup(*exec.Cmd) any { return nil }

// ApplyNativeCommandLine prepares CMD's command line while keeping the issued
// arguments, working directory, environment, and process attributes intact.
func ApplyNativeCommandLine(cmd *exec.Cmd) {
	if cmd.Err != nil || cmd.SysProcAttr != nil && cmd.SysProcAttr.CmdLine != "" {
		return
	}
	argv := cmd.Args
	var line string
	switch strings.ToLower(filepath.Ext(cmd.Path)) {
	case ".bat", ".cmd":
		line, cmd.Err = windowsBatchCommandLine(cmd)
		if cmd.Err != nil {
			return
		}
	default:
		if len(argv) < 3 || !strings.EqualFold(filepath.Base(cmd.Path), "cmd.exe") || !strings.EqualFold(argv[len(argv)-2], "/C") {
			return
		}
		prefix := make([]string, len(argv)-1)
		for i, argument := range argv[:len(argv)-1] {
			prefix[i] = syscall.EscapeArg(argument)
		}
		line = strings.Join(prefix, " ") + ` "` + argv[len(argv)-1] + `"`
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CmdLine = line
}

func windowsBatchCommandLine(cmd *exec.Cmd) (string, error) {
	script := cmd.Path
	if !filepath.IsAbs(script) && cmd.Dir != "" {
		script = filepath.Join(cmd.Dir, script)
	}
	script, err := filepath.Abs(script)
	if err != nil {
		return "", err
	}
	// Opening the interpreter cannot establish that the original PATH candidate
	// exists. Resolve that failure before starting CMD so the PATH walk can continue.
	info, err := os.Stat(script)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("Windows batch launcher is not a regular file: %s", script)
	}
	arguments := []string{`"` + script + `"`}
	for i := 1; i < len(cmd.Args); i++ {
		argument, err := windowsBatchArgument(cmd.Args[i])
		if err != nil {
			return "", fmt.Errorf("Windows batch launcher %s argument %d: %w", script, i, err)
		}
		arguments = append(arguments, argument)
	}
	system, err := windows.GetSystemDirectory()
	if err != nil {
		return "", err
	}
	shell := filepath.Join(system, "cmd.exe")
	// The empty CMD substring expansion preserves a literal percent through
	// the initial command parse without changing the child's environment.
	command := strings.ReplaceAll(strings.Join(arguments, " "), "%", "%%cd:~,%")
	line := syscall.EscapeArg(shell) + ` /D /S /E:ON /V:OFF /C "` + command + `"`
	if len(utf16.Encode([]rune(line))) > 8191 {
		return "", fmt.Errorf("Windows batch launcher %s exceeds CMD's command-line limit of 8191 characters", script)
	}
	cmd.Path = shell
	return line, nil
}

func windowsBatchArgument(value string) (string, error) {
	if strings.ContainsAny(value, "\x00\r\n") {
		return "", errors.New("cannot pass a line break or NUL through a batch launcher")
	}
	const operators = "&|<>()^"
	argument := syscall.EscapeArg(value)
	if !strings.ContainsRune(argument, '"') && strings.ContainsAny(argument, operators+",;=") {
		trailing := len(argument) - len(strings.TrimRight(argument, `\`))
		argument = `"` + argument + strings.Repeat(`\`, trailing) + `"`
	}
	quoted := false
	for _, char := range argument {
		if char == '"' {
			quoted = !quoted
		} else if !quoted && strings.ContainsRune(operators, char) {
			return "", errors.New("cannot pass embedded quotes and unquoted CMD syntax together; use a native executable")
		}
	}
	if quoted {
		return "", errors.New("cannot pass unmatched quotes through a batch launcher; use a native executable")
	}
	return argument, nil
}

func signalSupervisedChild(cmd *exec.Cmd, kill bool) {
	if kill {
		_ = cmd.Process.Kill()
		return
	}
	_ = windows.GenerateConsoleCtrlEvent(windows.CTRL_BREAK_EVENT, uint32(cmd.Process.Pid))
}

// The supervisor owns a KILL_ON_JOB_CLOSE job. Its recorded native child
// must also be gone before acknowledging the stopped tree.
func nativeProcessTreeStopped(directory string, _ int) bool {
	process, err := readJSONFile(filepath.Join(directory, "native-process.json"))
	if err != nil {
		return false
	}
	pid := intOf(jsondoc.Get(process, "pid"))
	return pid > 0 && !coordination.ProcessAlive(pid)
}

func nativeEvidenceBusy(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_LOCK_VIOLATION)
}
