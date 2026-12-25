// Package nativefixture supplies isolated configuration for path validation.
package nativefixture

import (
	"fmt"
	"os"
	"path/filepath"

	"formal-gates/internal/host"
)

type Options struct {
	Executable string
	ScriptDir  string
	Home       string
}

// Paths binds the host's declared options to fixture paths.
func Paths(provider string, fixture Options) (map[string]string, error) {
	descriptor, err := host.Lookup(provider)
	if err != nil {
		return nil, err
	}
	values := map[string]string{}
	program := false
	for _, field := range descriptor.Configuration {
		var path, content string
		switch {
		case field.Executable:
			program = true
			values[field.Name] = fixture.Executable
		case field.Name == descriptor.InstallName+"Home" && fixture.Home != "":
			values[field.Name] = fixture.Home
		case field.Name == "zcodeScript" && fixture.ScriptDir != "":
			path = filepath.Join(fixture.ScriptDir, "native-fixture.cjs")
			content = `throw new Error("path-only fixture cannot start a model host");`
		case field.Name == "workbuddyProductConfig" && fixture.Home != "":
			path = filepath.Join(fixture.Home, ".workbuddy", "cache", "acc-product-config-v3.json")
			content = "{}"
		}
		if path != "" {
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				return nil, err
			}
			if err := os.WriteFile(path, []byte(content), 0600); err != nil {
				return nil, err
			}
			values[field.Name] = path
		}
	}
	if !program {
		return nil, fmt.Errorf("native fixture binding unavailable for %s", provider)
	}
	return values, nil
}
