package harness

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

func cursorWindowsScript(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".cmd", ".bat", ".ps1":
		return true
	}
	return false
}

// An official Cursor launcher delegates to this install's Node and index.js.
// Bind those files so the original argv reaches Node without a CMD parse.
func cursorWindowsLaunch(executable string) (map[string]any, map[string]any, error) {
	root, invokedAs := filepath.Dir(executable), filepath.Base(executable)
	unsupported := &blockedError{message: "CURSOR_LAUNCH: Windows launcher has no verified native entry: " + executable}
	launcher, err := os.ReadFile(executable)
	if err != nil {
		return nil, nil, err
	}
	launcherText := strings.ToLower(string(launcher))
	if strings.Contains(launcherText, "cursor-agent-host-switch") {
		return nil, nil, unsupported
	}
	script := launcherText
	environment := map[string]any{}
	switch strings.ToLower(invokedAs) {
	case "agent.cmd", "cursor-agent.cmd":
		if !strings.Contains(launcherText, `set "cursor_invoked_as=%~nx0"`) || !strings.Contains(launcherText, `-file "%script_dir%\cursor-agent.ps1" %*`) {
			return nil, nil, unsupported
		}
		body, err := os.ReadFile(filepath.Join(root, "cursor-agent.ps1"))
		if err != nil {
			return nil, nil, err
		}
		script = strings.ToLower(string(body))
		environment["SCRIPT_DIR"] = strings.TrimSuffix(root, `\`)
	case "agent.ps1", "cursor-agent.ps1":
		if original := os.Getenv("CURSOR_INVOKED_AS"); original != "" {
			invokedAs = original
		}
	default:
		return nil, nil, unsupported
	}
	if !strings.Contains(script, `& "$scriptpath\node.exe" "$scriptpath\index.js" $args`) ||
		!strings.Contains(script, `& "$nodepath" "$scriptpath\versions\$versionname\index.js" $args`) ||
		strings.Contains(script, "cursor-agent-host-switch") {
		return nil, nil, unsupported
	}
	runtimeRoot, err := cursorWindowsRuntimeRoot(root, strings.Contains(launcherText, "cursor-agent-promote-staged"))
	if err != nil {
		return nil, nil, err
	}
	node, entry := filepath.Join(runtimeRoot, "node.exe"), filepath.Join(runtimeRoot, "index.js")
	if !nativeRegularFile(node) || !nativeRegularFile(entry) {
		return nil, nil, &blockedError{message: "CURSOR_LAUNCH: official runtime is incomplete: " + runtimeRoot}
	}
	environment["CURSOR_INVOKED_AS"] = invokedAs
	return map[string]any{"executable": resolveNativePath(node), "script": resolveNativePath(entry)}, environment, nil
}

var cursorWindowsVersion = regexp.MustCompile(`(?i)^(\d{4})\.(\d{1,2})\.(\d{1,2})(-\d{2}-\d{2}-\d{2})?-[a-f0-9]+$`)

func cursorWindowsRuntimeRoot(root string, promotes bool) (string, error) {
	versions := filepath.Join(root, "versions")
	pending := &blockedError{message: "CURSOR_LAUNCH: official update has staged launcher or runtime files: " + versions}
	if promotes {
		files, err := os.ReadDir(filepath.Join(versions, "pending-launchers"))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		for _, file := range files {
			if strings.HasSuffix(strings.ToLower(file.Name()), ".pending") {
				return "", pending
			}
		}
	}
	if nativeRegularFile(filepath.Join(root, "node.exe")) && !promotes {
		return root, nil
	}
	entries, err := os.ReadDir(versions)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	var selected, date string
	var sameDay bool
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() {
			continue
		}
		if promotes && strings.HasSuffix(strings.ToLower(name), ".new") {
			return "", pending
		}
		parts := cursorWindowsVersion.FindStringSubmatch(name)
		if parts == nil {
			continue
		}
		// The official launcher sorts by the date alone, with no tie rule.
		candidate := fmt.Sprintf("%s.%02s.%02s", parts[1], parts[2], parts[3])
		switch compareNativeBundlePaths(candidate, date) {
		case 1:
			selected, date, sameDay = name, candidate, false
		case 0:
			sameDay = true
		}
	}
	if nativeRegularFile(filepath.Join(root, "node.exe")) {
		return root, nil
	}
	if selected == "" {
		return "", &blockedError{message: "CURSOR_LAUNCH: no official runtime in " + versions}
	}
	if sameDay {
		return "", &blockedError{message: "CURSOR_LAUNCH: official launcher has multiple latest versions on " + date + " in " + versions}
	}
	return filepath.Join(versions, selected), nil
}
