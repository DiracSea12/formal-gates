package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"formal-gates/internal/commandline"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/vcs"
)

func workspaceInputOwnership(root string, testReferences ...string) (map[string]bool, error) {
	return goInputOwnership(root, commandline.Run, testReferences...)
}

// goInputOwnership reads configured Go build inputs from the candidate's
// workspace. A nil graph indicates that the resolver or its scope is absent.
func goInputOwnership(workspace string, run func(string, string, ...string) (string, error), testReferences ...string) (map[string]bool, error) {
	root := vcs.CanonicalPath(workspace)
	configured := false
	for directory := root; ; directory = filepath.Dir(directory) {
		for _, name := range []string{"go.mod", "go.work"} {
			_, err := os.Stat(filepath.Join(directory, name))
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
			configured = configured || err == nil
		}
		if configured || filepath.Dir(directory) == directory {
			break
		}
	}
	for _, reference := range testReferences {
		file, symbol, qualified := strings.Cut(reference, "::")
		configured = configured || qualified && symbol != "" && strings.HasSuffix(file, "_test.go")
	}
	if !configured {
		return nil, nil
	}
	configuration, err := run(workspace, "go", "env", "-json", "GOMOD", "GOWORK")
	if errors.Is(err, exec.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var env struct{ GOMOD, GOWORK string }
	if err := json.Unmarshal([]byte(configuration), &env); err != nil {
		return nil, err
	}
	if env.GOMOD == os.DevNull && (env.GOWORK == "" || env.GOWORK == "off") {
		return nil, nil
	}
	// Build input queries also run in nested workspaces without VCS stamping.
	out, err := run(workspace, "go", "list", "-buildvcs=false", "-test", "-json", "./...")
	if err != nil {
		return nil, fmt.Errorf("test ownership is unavailable: %w", err)
	}
	return qa.GoInputOwnership(strings.NewReader(out), func(dir string) (string, error) {
		return filepath.Rel(root, vcs.CanonicalPath(dir))
	})
}
