package panel

import (
	"errors"
	"maps"

	"formal-gates/internal/host"
)

// installedExecutables reports program recognition through the native resolver.
// The selection query owns any native execution capability error.
func installedExecutables(native map[string]string, platforms []string) map[string]bool {
	installed := map[string]bool{}
	for _, name := range platforms {
		adapter, err := host.LookupAdapter(name)
		if err != nil {
			installed[name] = false
			continue
		}
		resolver, ok := adapter.(host.NativePathResolver)
		if !ok {
			installed[name] = false
			continue
		}
		resolved := maps.Clone(native)
		if resolved == nil {
			resolved = map[string]string{}
		}
		err = resolver.ResolveNativePaths(resolved, map[string]string{})
		installed[name] = err == nil || errors.Is(err, host.ErrNativeProgramRecognized)
	}
	return installed
}
