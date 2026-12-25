package canary

import (
	"os"
	"path/filepath"

	"formal-gates/internal/installation"
)

func absPath(path string) string {
	full, err := filepath.Abs(path)
	if err != nil {
		return filepath.Clean(path)
	}
	return full
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func isFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func addFailure(result *installation.Result, path, message string) {
	result.Failures = append(result.Failures, installation.Failure{Path: filepath.ToSlash(path), Message: message})
}
