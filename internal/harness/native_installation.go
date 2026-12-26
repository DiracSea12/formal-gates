package harness

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
	"formal-gates/internal/settings"
)

// nativePaths declares how one platform is installed: its program, its
// settings, and the variables that pin both for the process it starts. The
// frozen configuration names every value by the platform's install name plus
// Executable, Script, Archive, Home or the setting's own name.
type nativePaths struct {
	provider string
	// program finds the executable, with the script or archive it runs.
	program  func(native map[string]string) (nativeFound, error)
	settings []nativeSetting
	// locate finds the settings that follow no home directory convention. The
	// program, the home and the conventional settings are already in native.
	locate func(native map[string]string, homeChosen bool) (nativeFound, error)
	// bind completes the binding's launch and environment with what the
	// settings alone do not say.
	bind func(native map[string]string, binding map[string]any) error
}

// nativeSetting is one native directory or file the platform reads.
type nativeSetting struct {
	name     string
	variable string
	// directory is the setting's place in the user's home; empty leaves the
	// search to the platform's locate.
	directory string
	// optional settings pin their variable to empty when absent.
	optional bool
}

// nativeFound names the values one search produced and where each came from.
type nativeFound map[string]nativeOrigin

type nativeOrigin struct{ value, source string }

func (found nativeFound) record(native, sources map[string]string) {
	for name, origin := range found {
		native[name] = origin.value
		if sources[name] == "" || sources[name] == "default" {
			sources[name] = origin.source
		}
	}
}

func (paths nativePaths) prefix() string { return strings.ToUpper(paths.provider) }

// resolve completes native with the program, home and settings of this
// installation. Values that are already present stay selected.
func (paths nativePaths) resolve(native, sources map[string]string) error {
	homeChosen := native[paths.provider+"Home"] != ""
	program, err := paths.program(native)
	if err != nil {
		return err
	}
	home, homeSource, err := nativeUserHome(native[paths.provider+"Home"])
	if err != nil {
		return err
	}
	found := nativeFound{paths.provider + "Home": {resolveNativePath(home), homeSource}}
	for _, setting := range paths.settings {
		if setting.directory != "" {
			value, source := setting.inHome(paths.provider, native[setting.name], home, homeChosen)
			found[setting.name] = nativeOrigin{resolveNativePath(value), source}
		}
	}
	program.record(native, sources)
	found.record(native, sources)
	if paths.locate == nil {
		return nil
	}
	located, err := paths.locate(native, homeChosen)
	if err != nil {
		return err
	}
	located.record(native, sources)
	return nil
}

// inHome selects the configured value, then the variable unless the user chose
// another home, then the setting's directory in that home.
func (setting nativeSetting) inHome(provider, configured, home string, homeChosen bool) (value, source string) {
	if configured != "" {
		return configured, provider + "Home"
	}
	if selected := os.Getenv(setting.variable); selected != "" && !homeChosen {
		return resolveNativePath(selected), setting.variable
	}
	return resolveNativePath(filepath.Join(home, setting.directory)), provider + "Home"
}

// binding pins the frozen program and settings of one platform process.
func (paths nativePaths) binding(config settings.Values) (map[string]any, error) {
	native := config.Native
	home := native[paths.provider+"Home"]
	launch := map[string]any{"executable": native[paths.provider+"Executable"]}
	environment := map[string]any{"HOME": home}
	if runtime.GOOS == "windows" {
		environment["USERPROFILE"] = home
	}
	complete := launch["executable"] != "" && home != ""
	for _, setting := range paths.settings {
		value := native[setting.name]
		complete = complete && (value != "" || setting.optional)
		environment[setting.variable] = value
	}
	if !complete {
		return nil, &blockedError{message: paths.prefix() + "_CONFIG: frozen native paths required"}
	}
	for operand, name := range map[string]string{"script": "Script", "archive": "Archive"} {
		if path := native[paths.provider+name]; path != "" {
			launch[operand] = path
		}
	}
	binding := map[string]any{"launch": launch, "environment": environment}
	if paths.bind != nil {
		if err := paths.bind(native, binding); err != nil {
			return nil, err
		}
	}
	captured, err := buildCaptureBinding(paths.provider, jsondoc.Object(binding["launch"]))
	if err != nil {
		return nil, err
	}
	maps.Copy(binding, captured)
	return binding, nil
}

// capture resolves this installation from the default configuration and binds it.
func (paths nativePaths) capture() (map[string]any, error) {
	native := map[string]string{}
	for name, field := range host.Configuration() {
		native[name] = field.Default
	}
	if err := paths.resolve(native, map[string]string{}); err != nil {
		return nil, err
	}
	return paths.binding(settings.Values{Native: native})
}

// nativeUserHome is the chosen home, or the current user's own.
func nativeUserHome(home string) (string, string, error) {
	if home != "" {
		return home, "configured", nil
	}
	home, err := os.UserHomeDir()
	source := "HOME"
	if runtime.GOOS == "windows" {
		source = "USERPROFILE"
	}
	return home, source, err
}

// buildCaptureBinding binds the provider, launch and each executed file proof.
func buildCaptureBinding(provider string, launch map[string]any) (map[string]any, error) {
	files := map[string]any{}
	for _, target := range launch {
		path := jsondoc.Text(target)
		proof, err := fileProofOf(path)
		if err != nil {
			return nil, err
		}
		files[path] = proof
	}
	return map[string]any{"provider": provider, "launch": launch, "files": files}, nil
}

// validateBinding checks the provider and each bound file proof.
func (paths nativePaths) validateBinding(binding any) error {
	object, ok := binding.(map[string]any)
	if !ok {
		return fmt.Errorf("binding must be a JSON object")
	}
	if !jsondoc.ValuesEqual(jsondoc.Get(object, "provider"), paths.provider) {
		return &bindingError{message: "HOST_BINDING: provider differs"}
	}
	files := jsondoc.Object(jsondoc.GetOr(object, "files", nil))
	for name, bound := range files {
		proof, err := fileProofOf(jsondoc.Text(name))
		if err != nil {
			return err
		}
		if !jsondoc.ValuesEqual(proof, bound) {
			return &blockedError{
				message: "HOST_CHANGED: bound native executable/script changed: " + jsondoc.Text(name),
			}
		}
	}
	return nil
}
