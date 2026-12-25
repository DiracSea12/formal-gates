package panel

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	"formal-gates/internal/processowner"
)

func pickProgramPath(ctx context.Context, title string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	path, err := selectProgramFile(ctx, title)
	if err != nil || path == "" {
		return path, err
	}
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("file picker did not return a complete local path")
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("selected program: %w", err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("select a program file, not a directory")
	}
	return path, nil
}

func runFilePicker(ctx context.Context, cmd *exec.Cmd) (string, error) {
	var output, diagnostic bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &diagnostic
	proc, err := processowner.StartOwnedProcess(cmd)
	if err != nil {
		return "", err
	}
	select {
	case <-ctx.Done():
		_ = proc.Stop()
		return "", ctx.Err()
	case <-proc.Done():
		if err := ctx.Err(); err != nil {
			_ = proc.Join()
			return "", err
		}
		if err := proc.Join(); err != nil {
			return "", fmt.Errorf("system file picker: %w: %s", err, diagnostic.String())
		}
		return output.String(), nil
	}
}
