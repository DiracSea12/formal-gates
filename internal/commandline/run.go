package commandline

import (
	"bytes"
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

// Run executes an argument vector and returns trimmed stdout.
func Run(dir, command string, args ...string) (string, error) {
	body, err := RunRaw(dir, command, nil, args...)
	return strings.TrimSpace(string(body)), err
}

// RunRaw executes an argument vector and preserves stdout and stdin bytes.
func RunRaw(dir, command string, input []byte, args ...string) ([]byte, error) {
	cmd := exec.Command(command, args...)
	if errors.Is(cmd.Err, exec.ErrNotFound) {
		return nil, fmt.Errorf("TOOL_UNAVAILABLE: %s 未安装或不在 PATH 中；请安装它或把它加入 PATH 后重试: %w", command, cmd.Err)
	}
	if cmd.Err != nil {
		return nil, fmt.Errorf("%s: %w", command, cmd.Err)
	}
	cmd.Dir = dir
	cmd.Stdin = bytes.NewReader(input)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = err.Error()
		}
		return stdout.Bytes(), fmt.Errorf("%s: cwd=%q argv=%q: %s", command, cmd.Dir, cmd.Args, detail)
	}
	return stdout.Bytes(), nil
}
