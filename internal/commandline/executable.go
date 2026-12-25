package commandline

import (
	"fmt"
	"os/exec"
	"path/filepath"
)

func IsBareExecutable(program string) bool {
	return filepath.Base(program) == program
}

// ValidateExecutable checks bare program names on PATH.
// The working directory is resolved during execution, so explicit paths can be
// produced by an earlier approved operation.
func ValidateExecutable(program string) error {
	if !IsBareExecutable(program) {
		return nil
	}
	if _, err := exec.LookPath(program); err != nil {
		return fmt.Errorf("verification executable %q is unavailable on PATH: %w; name an explicit interpreter for shell commands", program, err)
	}
	return nil
}
