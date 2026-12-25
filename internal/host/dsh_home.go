package host

import (
	"os"
	"path/filepath"
	"strings"
)

// DSHConfigRoot identifies the home patch layer for the selected DSH program.
func DSHConfigRoot(home, configured string, desktop bool) (root, source string, err error) {
	if configured == "" {
		configured = strings.TrimSpace(os.Getenv("DSH_HOME"))
	}
	if configured != "" {
		if configured == "~" {
			configured = home
		} else if strings.HasPrefix(configured, "~/") || strings.HasPrefix(configured, `~\`) {
			configured = filepath.Join(home, configured[2:])
		}
		return configured, "DSH_HOME", nil
	}
	if desktop {
		config, err := os.UserConfigDir()
		if err != nil {
			return "", "", err
		}
		return filepath.Join(config, "dsh-desktop", "harness"), "desktop profile", nil
	}
	return filepath.Join(home, ".dsh"), "dshHome", nil
}
