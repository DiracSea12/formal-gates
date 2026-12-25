// Package settings reads the editable configuration once at run creation.
// A restart uses the persisted effective values and never resets cost or grants.
package settings

import (
	"bytes"
	"encoding/json"
	"fmt"
	"formal-gates/internal/atomicfile"
	"formal-gates/internal/host"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
)

type Values struct {
	Native     map[string]string `json:"-"`
	QACapacity int               `json:"qaCapacity"`
	TokenCap   *int64            `json:"tokenCap,omitempty"`
	Capacity   int               `json:"capacity"`

	Model           string `json:"model,omitempty"`
	ReasoningEffort string `json:"reasoningEffort,omitempty"`

	PanelSelection bool `json:"panelSelection"`
}

// commonFields are the overlay fields owned by Values; the remaining scalar
// fields belong to platform adapters.
var commonFields = []string{"qaCapacity", "tokenCap", "capacity", "model", "reasoningEffort", "panelSelection"}

type Effective struct {
	Values              Values            `json:"values"`
	Sources             map[string]string `json:"sources"`
	Files               []string          `json:"files"`
	ConfigurationName   string            `json:"configurationName,omitempty"`
	Configuration       Configuration     `json:"configuration"`
	ConfigurationSource string            `json:"configurationSource,omitempty"`
	// Revisions hashes the exact overlay bytes used by this load, not run state.
	Revisions map[string]string `json:"-"`
}
type input struct {
	QACapacity *int   `json:"qaCapacity,omitempty"`
	TokenCap   *int64 `json:"tokenCap,omitempty"`
	Capacity   *int   `json:"capacity,omitempty"`

	Model           *string `json:"model,omitempty"`
	ReasoningEffort *string `json:"reasoningEffort,omitempty"`

	PanelSelection *bool `json:"panelSelection,omitempty"`
}

// Freeze resolves only the selected native platform into the persisted values.
func Freeze(provider string, effective Effective) (Effective, error) {
	adapter, err := host.LookupAdapter(provider)
	if err != nil {
		return effective, err
	}
	if !adapter.HostDescriptor().Installable || len(adapter.HostDescriptor().Configuration) == 0 {
		return effective, nil
	}
	resolver, ok := adapter.(host.NativePathResolver)
	if !ok {
		return effective, fmt.Errorf("native path resolver unavailable for %s", adapter.HostDescriptor().ID)
	}
	resolved := effective
	resolved.Values.Native = maps.Clone(effective.Values.Native)
	if resolved.Values.Native == nil {
		resolved.Values.Native = map[string]string{}
	}
	resolved.Sources = maps.Clone(effective.Sources)
	if resolved.Sources == nil {
		resolved.Sources = map[string]string{}
	}
	if err := resolver.ResolveNativePaths(resolved.Values.Native, resolved.Sources); err != nil {
		return effective, err
	}
	return resolved, nil
}

// Load overlays project values over installation/user values field by field.
// Unknown fields and null are errors: a typo must never silently remove a cap.
func Load(root, home string) (Effective, error) {
	effective, _, err := load(root, home, "", nil)
	return effective, err
}

func load(root, home, candidatePath string, candidate []byte) (Effective, []ConfigurationOption, error) {
	nativeFields := host.Configuration()
	e := Effective{Values: Values{QACapacity: 4, Capacity: 16, PanelSelection: true, Native: map[string]string{}}, Sources: map[string]string{}, Files: overlayPaths(root, home), Revisions: map[string]string{"user": "", "project": ""}}
	configurations := newConfigurationSet()
	for _, name := range commonFields {
		e.Sources[name] = "default"
	}
	for name, field := range nativeFields {
		if _, exists := e.Sources[name]; exists {
			return e, nil, fmt.Errorf("platform configuration shadows common field %q", name)
		}
		e.Values.Native[name] = field.Default
		e.Sources[name] = "default"
	}
	// The supported project cap input participates in this same overlay.
	legacy := ProjectTokenCapPath(root)
	if data, err := os.ReadFile(legacy); err == nil {
		var value struct {
			Cap *int64 `json:"engineDispatchMaxTotalTokens"`
		}
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&value); err != nil {
			return e, nil, fmt.Errorf("token cap config %s is invalid: %w", legacy, err)
		}
		if value.Cap == nil || *value.Cap < 0 {
			return e, nil, fmt.Errorf("token cap config %s is invalid: engineDispatchMaxTotalTokens must be non-negative", legacy)
		}
		if err := decoder.Decode(new(any)); err != io.EOF {
			return e, nil, fmt.Errorf("token cap config %s has trailing JSON data", legacy)
		}
		e.Values.TokenCap, e.Sources["tokenCap"] = value.Cap, legacy
	} else if !os.IsNotExist(err) {
		return e, nil, err
	}
	for i, scope := range []string{"user", "project"} {
		path := e.Files[i]
		data, err := atomicfile.ReadFile(path)
		if path == candidatePath {
			data, err = candidate, nil
		}
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return e, nil, err
		}
		e.Revisions[scope] = overlayRevision(data)
		if err := applyOverlay(&e, configurations, path, data, path == e.Files[0] && e.Sources["tokenCap"] == legacy); err != nil {
			return e, nil, err
		}
	}
	selected, ok := configurations.values[configurations.active]
	if !ok {
		return e, configurations.options(), fmt.Errorf("configuration %q %w", configurations.active, ErrActiveConfigurationMissing)
	}
	e.ConfigurationName, e.Configuration, e.ConfigurationSource = configurations.active, selected, configurations.sources[configurations.active]
	return e, configurations.options(), nil
}

// ProjectPath returns the program-owned project settings file.
func ProjectPath(root string) string {
	return filepath.Join(root, ".gates", "config.json")
}

// ProjectTokenCapPath returns the supported project token cap input.
func ProjectTokenCapPath(root string) string {
	return filepath.Join(root, ".gates", "token-cap.json")
}

// UserPath returns the program-owned user settings file.
func UserPath(home string) string {
	return filepath.Join(home, ".config", "formal-gates", "config.json")
}

func overlayPaths(root, home string) []string {
	return []string{UserPath(home), ProjectPath(root)}
}

// GateDirs returns the user and project gate directories beside their overlays.
func GateDirs(root, home string) (user, project string) {
	paths := overlayPaths(root, home)
	return filepath.Join(filepath.Dir(paths[0]), "gates"), filepath.Join(filepath.Dir(paths[1]), "gates")
}

// applyOverlay is the single-file parser and validator for persisted and edited
// configuration. A project cap can retain precedence over the user cap field.
func applyOverlay(e *Effective, configurations *configurationSet, path string, data []byte, preserveTokenCap bool) error {
	nativeFields := host.Configuration()
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("%s: expected a JSON object: %v", path, err)
	}
	if raw == nil {
		return fmt.Errorf("%s: expected a JSON object", path)
	}
	// panelIdleTimeout is accepted as an ignored configuration field.
	delete(raw, "panelIdleTimeout")
	for field, value := range raw {
		if _, ok := e.Sources[field]; !ok && field != "configurations" && field != "configuration" {
			return fmt.Errorf("%s: unknown configuration field %q; see references/user-configuration.md", path, field)
		}
		if bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return fmt.Errorf("%s: %s: null is invalid; remove the field to inherit its default", path, field)
		}
	}
	if err := configurations.apply(path, raw); err != nil {
		return err
	}
	var in input
	dec := json.NewDecoder(bytes.NewReader(data))
	// Exact names (including platform fields) were checked against the one registry above.
	if err := dec.Decode(&in); err != nil {
		return fmt.Errorf("%s: %w; see references/user-configuration.md for supported fields", path, err)
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return fmt.Errorf("%s: trailing JSON data", path)
	}
	if in.TokenCap != nil {
		if *in.TokenCap < 0 {
			return fmt.Errorf("%s: tokenCap: use a non-negative integer in tokens", path)
		}
		if !preserveTokenCap {
			e.Values.TokenCap = in.TokenCap
		}
	}
	if in.QACapacity != nil {
		if *in.QACapacity < 1 || *in.QACapacity > 64 {
			return fmt.Errorf("%s: qaCapacity must be 1..64", path)
		}
		e.Values.QACapacity = *in.QACapacity
	}

	if in.Capacity != nil {
		if *in.Capacity < 1 || *in.Capacity > 64 {
			return fmt.Errorf("%s: capacity: use an integer from 1 to 64", path)
		}
		e.Values.Capacity = *in.Capacity
	}
	for name, field := range nativeFields {
		value, present := raw[name]
		if !present {
			continue
		}
		var decoded string
		if err := json.Unmarshal(value, &decoded); err != nil {
			return fmt.Errorf("%s: %s: %w", path, name, err)
		}
		if field.Validate != nil {
			if err := field.Validate(decoded); err != nil {
				return fmt.Errorf("%s: %w", path, err)
			}
		}
		e.Values.Native[name] = decoded
	}
	if in.Model != nil {
		if strings.TrimSpace(*in.Model) == "" {
			return fmt.Errorf("%s: model: use a nonempty model identifier or remove the field", path)
		}
		e.Values.Model = *in.Model
	}
	if in.ReasoningEffort != nil {
		if strings.TrimSpace(*in.ReasoningEffort) == "" {
			return fmt.Errorf("%s: reasoningEffort: use a nonempty native effort identifier or remove the field", path)
		}
		e.Values.ReasoningEffort = *in.ReasoningEffort
	}
	if in.PanelSelection != nil {
		e.Values.PanelSelection = *in.PanelSelection
	}
	for field := range raw {
		if field == "configurations" || field == "configuration" {
			continue
		}
		if field != "tokenCap" || !preserveTokenCap {
			e.Sources[field] = path
		}
	}
	return nil
}

// NativeString reads an adapter-owned option from resolved settings.
func (v Values) NativeString(name string) string {
	return v.Native[name]
}

// The flat JSON wire carries common values and all adapter-owned strings.
func (v Values) MarshalJSON() ([]byte, error) {
	type common Values
	data, err := json.Marshal(common(v))
	if err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return nil, err
	}
	for name, value := range v.Native {
		if _, exists := fields[name]; exists {
			return nil, fmt.Errorf("native option shadows common field %q", name)
		}
		fields[name], err = json.Marshal(value)
		if err != nil {
			return nil, err
		}
	}
	return json.Marshal(fields)
}

func (v *Values) UnmarshalJSON(data []byte) error {
	type common Values
	var base common
	if err := json.Unmarshal(data, &base); err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	for _, name := range commonFields {
		delete(fields, name)
	}
	nativeFields := host.Configuration()
	native := map[string]string{}
	for name, raw := range fields {
		_, known := nativeFields[name]
		var value *string
		if err := json.Unmarshal(raw, &value); err != nil {
			if known {
				return fmt.Errorf("%s: %w", name, err)
			}
			continue
		}
		if value != nil {
			native[name] = *value
		} else if known {
			native[name] = ""
		}
	}
	*v = Values(base)
	v.Native = native
	return nil
}

func configurationScopePath(files []string, scope string) string {
	if scope == "user" {
		return files[0]
	}
	return files[1]
}
