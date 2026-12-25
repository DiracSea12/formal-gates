package settings

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"formal-gates/internal/atomicfile"
	"formal-gates/internal/coordination"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

var ErrRevisionChanged = errors.New("configuration changed since it was read")

// CheckRevisions compares the opened configuration sources with their current revisions.
func CheckRevisions(root, home string, expected map[string]string) error {
	current, err := Revisions(root, home)
	if err != nil {
		return err
	}
	return checkRevisions(current, expected)
}

func checkRevisions(current, expected map[string]string) error {
	for scope, revision := range expected {
		if current[scope] != revision {
			return fmt.Errorf("the %s configuration file changed since it was read; reload the settings and retry: %w", scope, ErrRevisionChanged)
		}
	}
	return nil
}

type EditableField struct {
	Position int             `json:"position"`
	Name     string          `json:"name"`
	Value    json.RawMessage `json:"value"`
	Source   string          `json:"source"`
}

// EditableFields uses the loader's published sources for both common fields and
// adapter-owned fields. Positions refer to this sorted view.
func EditableFields(e Effective) ([]EditableField, error) {
	data, err := json.Marshal(e.Values)
	if err != nil {
		return nil, err
	}
	var values map[string]json.RawMessage
	if err := json.Unmarshal(data, &values); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(e.Sources))
	for name := range e.Sources {
		names = append(names, name)
	}
	sort.Strings(names)
	fields := make([]EditableField, 0, len(names))
	for i, name := range names {
		value := values[name]
		if value == nil {
			value = json.RawMessage("null")
		}
		fields = append(fields, EditableField{Position: i + 1, Name: name, Value: value, Source: e.Sources[name]})
	}
	return fields, nil
}

// EditField changes only the selected field in its original overlay file. The
// same Load rules validate the complete candidate before it replaces that file.
func EditField(root, home, scope string, position int, value string, remove bool, expected map[string]string) (Effective, error) {
	return editOverlay(root, home, scope, expected, func(raw map[string]json.RawMessage, effective Effective, _ []ConfigurationOption) error {
		fields, err := EditableFields(effective)
		if err != nil {
			return err
		}
		if position < 1 || position > len(fields) {
			return fmt.Errorf("field position must be 1..%d", len(fields))
		}
		name := fields[position-1].Name
		if remove {
			delete(raw, name)
			return nil
		}
		var encoded []byte
		switch name {
		case "capacity", "qaCapacity", "tokenCap":
			var number int64
			number, err = strconv.ParseInt(strings.TrimSpace(value), 10, 64)
			if err != nil {
				return fmt.Errorf("%s: expected an integer: %w", name, err)
			}
			encoded, err = json.Marshal(number)
		case "panelSelection":
			var enabled bool
			enabled, err = strconv.ParseBool(strings.TrimSpace(value))
			if err != nil {
				return fmt.Errorf("%s: expected true or false: %w", name, err)
			}
			encoded, err = json.Marshal(enabled)
		default:
			encoded, err = json.Marshal(value)
		}
		if err != nil {
			return err
		}
		raw[name] = encoded
		return nil
	})
}

// Revisions identifies the current content of the user and project overlay
// files; a missing file has an empty revision.
func Revisions(root, home string) (map[string]string, error) {
	files := overlayPaths(root, home)
	revisions := map[string]string{}
	for scope, path := range map[string]string{"user": files[0], "project": files[1]} {
		data, err := atomicfile.ReadFile(path)
		if os.IsNotExist(err) {
			revisions[scope] = ""
			continue
		}
		if err != nil {
			return nil, err
		}
		revisions[scope] = overlayRevision(data)
	}
	return revisions, nil
}

func overlayRevision(data []byte) string {
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

// LockConfigurations serializes overlay edits and run binding commits in
// user/project order. Callers load inside the window and release it before
// waiting for user confirmation. Reads and binding resolvers take no locks.
func LockConfigurations(root, home string) (func(), error) {
	files := overlayPaths(root, home)
	userRelease, err := coordination.AcquirePathWaiting(files[0]+".lock", "settings edit")
	if err != nil {
		return nil, err
	}
	projectRelease, err := coordination.AcquirePathWaiting(files[1]+".lock", "settings edit")
	if err != nil {
		userRelease()
		return nil, err
	}
	return func() {
		projectRelease()
		userRelease()
	}, nil
}

// ConfigurationWrite carries original and proposed values for the edited
// layer and the effective project library.
type ConfigurationWrite struct {
	Scope                           string
	Values                          Values
	Before, After                   []ConfigurationOption
	EffectiveBefore, EffectiveAfter []ConfigurationOption
}

// ConfigurationWriteGuard checks a candidate inside the overlay transaction.
// User interaction must take place outside it.
type ConfigurationWriteGuard func(candidate ConfigurationWrite, holdUntilWrite func(func())) error

// editOverlay is the one locked candidate-validation and atomic-write path for
// scalar fields and named workflow configurations. Each expected revision the
// caller read must still match while both overlays are locked in user/project
// order through commit; nil skips only the comparison, not the locks. Readers
// take no locks, including loads inside change callbacks. A dangling active
// pointer does not block the change, but the candidate must pass the loader.
func editOverlay(root, home, scope string, expected map[string]string, change func(map[string]json.RawMessage, Effective, []ConfigurationOption) error, guards ...ConfigurationWriteGuard) (Effective, error) {
	release, err := LockConfigurations(root, home)
	if err != nil {
		return Effective{}, err
	}
	defer release()
	return editOverlayLocked(root, home, scope, expected, change, guards...)
}

func editOverlayLocked(root, home, scope string, expected map[string]string, change func(map[string]json.RawMessage, Effective, []ConfigurationOption) error, guards ...ConfigurationWriteGuard) (Effective, error) {
	files := overlayPaths(root, home)
	if scope != "project" && scope != "user" {
		return Effective{}, fmt.Errorf("configuration scope must be project or user")
	}
	path := configurationScopePath(files, scope)
	effective, options, err := LoadConfigurations(root, home)
	if err != nil && !errors.Is(err, ErrActiveConfigurationMissing) {
		return Effective{}, err
	}
	if err := checkRevisions(effective.Revisions, expected); err != nil {
		return Effective{}, err
	}
	data, err := atomicfile.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return Effective{}, err
	}
	raw := map[string]json.RawMessage{}
	if err == nil {
		if err := json.Unmarshal(data, &raw); err != nil {
			return Effective{}, err
		}
	}
	guardOptions := func(merged []ConfigurationOption) ([]ConfigurationOption, error) {
		if scope != "user" {
			return merged, nil
		}
		source := newConfigurationSet()
		if err := source.apply(path, raw); err != nil {
			return nil, err
		}
		return source.options(), nil
	}
	before, err := guardOptions(options)
	if err != nil {
		return Effective{}, err
	}
	if err := change(raw, effective, options); err != nil {
		return Effective{}, err
	}
	candidate, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		return Effective{}, err
	}
	candidate = append(candidate, '\n')
	validated, proposed, err := load(root, home, path, candidate)
	if err != nil {
		return Effective{}, err
	}
	after, err := guardOptions(proposed)
	if err != nil {
		return Effective{}, err
	}
	var release []func()
	defer func() {
		for i := len(release) - 1; i >= 0; i-- {
			release[i]()
		}
	}()
	for _, guard := range guards {
		if err := guard(ConfigurationWrite{Scope: scope, Values: effective.Values, Before: before, After: after, EffectiveBefore: options, EffectiveAfter: proposed}, func(unlock func()) {
			release = append(release, unlock)
		}); err != nil {
			return Effective{}, err
		}
	}
	temp, err := os.CreateTemp(filepath.Dir(path), ".config-*.json")
	if err != nil {
		return Effective{}, err
	}
	defer os.Remove(temp.Name())
	_, writeErr := temp.Write(candidate)
	closeErr := temp.Close()
	if writeErr != nil {
		return Effective{}, writeErr
	}
	if closeErr != nil {
		return Effective{}, closeErr
	}
	if err := atomicfile.Replace(temp.Name(), path); err != nil {
		return Effective{}, err
	}
	return validated, nil
}
