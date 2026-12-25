package installation

import (
	"encoding/json"
	"fmt"
	"formal-gates/internal/atomicfile"
	"formal-gates/internal/engine/vcs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

const controlServerName = "formal-gates"

const controlTOMLStart = "# formal-gates:control:start"
const controlTOMLEnd = "# formal-gates:control:end"

func controlConfigPath(target installTarget) string {
	paths := controlConfigPaths(target)
	if len(paths) == 0 {
		return ""
	}
	return paths[0]
}

func controlConfigPaths(target installTarget) []string {
	if target.controlPaths != nil {
		return target.controlPaths
	}
	adapter, err := platformAdapterFor(target.host)
	if err != nil || adapter.controlPaths == nil {
		return nil
	}
	var paths []string
	for _, path := range adapter.controlPaths(target) {
		if !slices.ContainsFunc(paths, func(existing string) bool { return vcs.SamePath(existing, path) }) {
			paths = append(paths, path)
		}
	}
	return paths
}

func configureControlServer(target installTarget, remove bool) (bool, error) {
	var changed bool
	for i, path := range controlConfigPaths(target) {
		file := target
		if target.controlConfigs != nil {
			file.controlConfigCreated = target.controlConfigs[path]
		} else {
			file.controlConfigCreated = i == 0 && target.controlConfigCreated
		}
		written, err := configureControlFile(file, path, path, remove)
		if err != nil {
			return changed, err
		}
		changed = changed || written
	}
	return changed, nil
}

func configureControlFile(target installTarget, path, workingPath string, remove bool) (bool, error) {
	adapter, _ := platformAdapterFor(target.host)
	before, err := os.ReadFile(workingPath)
	if err != nil && !os.IsNotExist(err) {
		return false, err
	}
	desired, err := adapter.controlDocument(target, path, before, remove)
	if err != nil {
		return false, err
	}
	return writeControlConfig(target, workingPath, before, desired)
}

func codexControlDocument(target installTarget, path string, before []byte, remove bool) ([]byte, error) {
	text := string(before)
	start, end := strings.Index(text, controlTOMLStart), strings.Index(text, controlTOMLEnd)
	if (start < 0) != (end < 0) || start >= 0 && end < start {
		return nil, fmt.Errorf("incomplete formal-gates MCP configuration in %s", path)
	}
	var config struct {
		Servers map[string]map[string]any `toml:"mcp_servers"`
	}
	if err := toml.Unmarshal(before, &config); err != nil {
		return nil, fmt.Errorf("existing Codex MCP configuration is invalid in %s: %w", path, err)
	}
	entry := config.Servers[controlServerName]
	command := filepath.ToSlash(targetLauncherPath(target))
	root := filepath.ToSlash(target.targetPath)
	args := []any{"workflow", "serve", "--package-root", root}
	if start < 0 && entry != nil && (entry["command"] != command || !ownControlArgs(entry["args"], args)) {
		if remove {
			return before, nil
		}
		return nil, fmt.Errorf("MCP server %q in %s is not owned by this installation", controlServerName, path)
	}
	timeout, configured := entry["tool_timeout_sec"]
	if !configured {
		timeout = int(controlWait.Seconds())
	}
	timeoutLine := fmt.Sprintf("tool_timeout_sec = %v\n", timeout)
	current := entry["command"] == command && reflect.DeepEqual(entry["args"], args)
	if start >= 0 && (remove || !current) {
		end += len(controlTOMLEnd)
		if end < len(text) && text[end] == '\n' {
			end++
		}
		text = text[:start] + text[end:]
	} else if !remove && entry != nil {
		if configured {
			return before, nil
		}
		return insertCodexControlTimeout(text, timeoutLine), nil
	}
	if remove {
		return removeCodexControlTables(text), nil
	}
	if text != "" && !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	text += controlTOMLStart + "\n[mcp_servers.formal-gates]\n" + timeoutLine +
		fmt.Sprintf("command = %q\nargs = [\"workflow\", \"serve\", \"--package-root\", %q]\n", command, root) +
		controlTOMLEnd + "\n"
	return []byte(text), nil
}

var codexControlHeader = regexp.MustCompile(`^\s*\[\s*(?:mcp_servers|"mcp_servers"|'mcp_servers')\s*\.\s*(?:formal-gates|"formal-gates"|'formal-gates')\s*(\]|\.)`)

func codexTableHeaders(text string) [][]int {
	headers := regexp.MustCompile(`(?m)^[ \t]*\[[^\r\n]*\][ \t]*(?:#[^\r\n]*)?(?:\r?\n|$)`).FindAllStringIndex(text, -1)
	return slices.DeleteFunc(headers, func(header []int) bool {
		// A table starts after a complete document, not inside a TOML value.
		var prefix map[string]any
		return toml.Unmarshal([]byte(text[:header[0]]), &prefix) != nil
	})
}

func insertCodexControlTimeout(text, line string) []byte {
	for _, header := range codexTableHeaders(text) {
		start, next := header[0], header[1]
		if match := codexControlHeader.FindStringSubmatch(text[start:next]); match != nil && match[1] == "]" {
			return []byte(text[:next] + line + text[next:])
		}
	}
	return []byte(text)
}

func removeCodexControlTables(text string) []byte {
	end := len(text)
	for _, header := range slices.Backward(codexTableHeaders(text)) {
		start, next := header[0], header[1]
		if codexControlHeader.MatchString(text[start:next]) {
			text = text[:start] + text[end:]
		}
		end = start
	}
	return []byte(text)
}

// controlWait is how long a host lets one control tool call run when the user
// has set no limit: a call lasts until the worker or the user has answered.
const controlWait = 24 * time.Hour

// jsonServerControl configures the installer-owned MCP server entry inside a
// JSON document. serversPath locates the server map (e.g. ["mcp","servers"]
// or ["mcpServers"]). entryType is the entry's transport type and
// timeoutMilliseconds its field for the longest tool call, each empty when the
// host does not declare one.
func jsonServerControl(label string, serversPath []string, entryType, timeoutMilliseconds string) func(installTarget, string, []byte, bool) ([]byte, error) {
	return func(target installTarget, path string, before []byte, remove bool) ([]byte, error) {
		config := map[string]any{}
		if len(before) != 0 {
			if err := json.Unmarshal(before, &config); err != nil || config == nil {
				return nil, fmt.Errorf("existing %s MCP configuration must be a JSON object: %s", label, path)
			}
		}
		node := config
		parents := []map[string]any{config}
		for _, key := range serversPath {
			child, ok := node[key].(map[string]any)
			if node[key] != nil && !ok {
				return nil, fmt.Errorf("existing %s MCP configuration has malformed %s object: %s", label, key, path)
			}
			if child == nil {
				child = map[string]any{}
			}
			node[key] = child
			parents = append(parents, child)
			node = child
		}
		servers := node
		if _, present := servers[controlServerName]; remove && !present {
			return before, nil
		}
		desired := map[string]any{"command": filepath.ToSlash(targetLauncherPath(target)), "args": []any{"workflow", "serve", "--package-root", filepath.ToSlash(target.targetPath)}}
		if entryType != "" {
			desired["type"] = entryType
		}
		if timeoutMilliseconds != "" {
			desired[timeoutMilliseconds] = float64(controlWait.Milliseconds())
		}
		if existing, present := servers[controlServerName]; present {
			entry, ok := existing.(map[string]any)
			if !ok || entry["command"] != desired["command"] || !ownControlArgs(entry["args"], desired["args"]) {
				if remove {
					return before, nil
				}
				return nil, fmt.Errorf("MCP server %q in %s is not owned by this installation", controlServerName, path)
			}
			for key, value := range entry {
				if _, owned := desired[key]; !owned || key == timeoutMilliseconds {
					desired[key] = value
				}
			}
		}
		if remove {
			delete(servers, controlServerName)
		} else {
			if reflect.DeepEqual(servers[controlServerName], desired) {
				return before, nil
			}
			servers[controlServerName] = desired
		}
		for i := len(serversPath); i > 0; i-- {
			if len(parents[i]) == 0 {
				delete(parents[i-1], serversPath[i-1])
			}
		}
		if len(config) == 0 && target.controlConfigCreated {
			return nil, nil
		}
		desiredBytes, err := json.MarshalIndent(config, "", "  ")
		if err != nil {
			return nil, err
		}
		return append(desiredBytes, '\n'), nil
	}
}

// ownControlArgs reports whether args matches an argument list this installer
// accepts as its own control-server entry: bare "workflow serve" or the
// desired slice.
func ownControlArgs(args, desired any) bool {
	return reflect.DeepEqual(args, desired) || reflect.DeepEqual(args, []any{"workflow", "serve"})
}

func writeControlConfig(target installTarget, path string, before, desired []byte) (bool, error) {
	if string(before) == string(desired) {
		return false, nil
	}
	if len(desired) == 0 && target.controlConfigCreated {
		err := os.Remove(path)
		if os.IsNotExist(err) {
			err = nil
		}
		return true, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return false, err
	}
	mode := os.FileMode(0o600)
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode().Perm()
	}
	return true, atomicfile.Publish(path, desired, mode, false)
}
