package lifecycle

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"formal-gates/internal/atomicfile"
)

// ProjectLocations sits beside the shared user gates. Root-local lifecycle
// discovery cannot find projects borrowing the same gate files; these payloads
// locate original run state without copying any workflow facts. Mutating callers
// register and retire locations while holding the shared gate-source window.
func ProjectLocations(userGates string) string {
	return filepath.Join(filepath.Dir(userGates), "projects")
}

func projectRoot(root string) (string, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(root)
	if errors.Is(err, os.ErrNotExist) {
		return filepath.Clean(root), nil
	}
	return resolved, err
}

func projectKey(root string) string {
	if os.PathSeparator == '\\' {
		root = strings.ToLower(root)
	}
	sum := sha256.Sum256([]byte(root))
	return hex.EncodeToString(sum[:])
}

func RegisterProjectLocation(directory, root string) error {
	root, err := projectRoot(root)
	if err != nil {
		return err
	}
	path := filepath.Join(directory, projectKey(root)+".json")
	if _, err := os.Stat(path); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	data, err := json.Marshal(struct {
		Root string `json:"root"`
	}{root})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(directory, 0700); err != nil {
		return err
	}
	file, err := os.CreateTemp(directory, "."+projectKey(root)+".*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(append(data, '\n'))
	err = errors.Join(writeErr, atomicfile.Sync(file), file.Close())
	if err != nil {
		return err
	}
	return atomicfile.Replace(file.Name(), path)
}

// IsProjectLocationFile recognizes only the owner's direct digest-named
// payloads and publication temporaries, including before their creation.
func IsProjectLocationFile(directory, path string) bool {
	parent := filepath.Clean(filepath.Dir(path))
	directory = filepath.Clean(directory)
	if os.PathSeparator == '\\' {
		parent, directory = strings.ToLower(parent), strings.ToLower(directory)
	}
	if parent != directory {
		return false
	}
	name := filepath.Base(path)
	key, temporary := strings.TrimSuffix(name, ".json"), false
	if strings.HasPrefix(name, ".") && strings.HasSuffix(name, ".tmp") {
		key, _, _ = strings.Cut(strings.TrimPrefix(name, "."), ".")
		temporary = true
	}
	if !temporary && key == name || len(key) != 64 {
		return false
	}
	for _, char := range key {
		if !strings.ContainsRune("0123456789abcdef", char) {
			return false
		}
	}
	return true
}

// ProjectRoots performs mutation-side discovery and retires only owned
// locations whose original project namespace is absent.
func ProjectRoots(directory string) ([]string, error) {
	return projectRoots(directory, true)
}

// ReadProjectRoots discovers locations without retiring absent projects, so
// callers outside the shared gate-source window cannot mutate the index.
func ReadProjectRoots(directory string) ([]string, error) {
	return projectRoots(directory, false)
}

func projectRoots(directory string, retire bool) ([]string, error) {
	entries, err := os.ReadDir(directory)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var roots []string
	for _, entry := range entries {
		path := filepath.Join(directory, entry.Name())
		if !entry.Type().IsRegular() || !strings.HasSuffix(entry.Name(), ".json") || !IsProjectLocationFile(directory, path) {
			continue
		}
		data, err := atomicfile.ReadFile(path)
		if err != nil {
			return nil, err
		}
		var location struct {
			Root string `json:"root"`
		}
		if err := json.Unmarshal(data, &location); err != nil {
			return nil, fmt.Errorf("project location %s: %w", path, err)
		}
		if location.Root == "" || projectKey(location.Root)+".json" != entry.Name() {
			return nil, fmt.Errorf("project location %s does not name its original root", path)
		}
		if _, err := os.Stat(filepath.Join(location.Root, ".gates", "engine")); errors.Is(err, os.ErrNotExist) {
			if retire {
				if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
					return nil, err
				}
			}
			continue
		} else if err != nil {
			return nil, err
		}
		roots = append(roots, location.Root)
	}
	return roots, nil
}
