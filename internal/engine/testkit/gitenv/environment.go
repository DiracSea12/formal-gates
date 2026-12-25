// Package gitenv isolates fixture repositories from the invoking Git process.
package gitenv

import (
	"errors"
	"os"
	"os/exec"
	"strings"
)

func init() {
	output, err := exec.Command("git", "rev-parse", "--local-env-vars").Output()
	if errors.Is(err, exec.ErrNotFound) {
		return
	}
	if err != nil {
		panic(err)
	}
	for _, key := range strings.Fields(string(output)) {
		if err := os.Unsetenv(key); err != nil {
			panic(err)
		}
	}
}
