package testkit

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	_ "formal-gates/internal/engine/testkit/gitenv"
	"formal-gates/internal/host"
	"formal-gates/internal/lifecycle"
)

// IsolateHostEnvironment clears calling-host identity and native configuration
// variables. Fixtures that need them set their own values.
func IsolateHostEnvironment() {
	for _, key := range lifecycle.ProviderEnvironmentKeys() {
		os.Unsetenv(key)
	}
}

// RunWithIsolatedHome runs package tests with disposable user directories.
// Native peers inherit their caller's environment and return before this entry.
func RunWithIsolatedHome(run func() int) (code int) {
	PinGoCaches()
	if err := resolveTemporaryRoot(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	home, err := os.MkdirTemp("", "formal-gates-test-home-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer func() {
		if err := os.RemoveAll(home); err != nil {
			fmt.Fprintln(os.Stderr, err)
			code = 1
		}
	}()
	if os.Getenv(buildDirectoryEnvironment) == "" {
		if err := os.Setenv(buildDirectoryEnvironment, filepath.Join(home, "builds")); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		defer os.Unsetenv(buildDirectoryEnvironment)
	}
	for _, key := range []string{"HOME", "USERPROFILE", "LOCALAPPDATA", "APPDATA", "XDG_CACHE_HOME", "XDG_CONFIG_HOME"} {
		if err := os.Setenv(key, home); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
	}
	if err := provideInertHosts(filepath.Join(home, "host-programs")); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return run()
}

// resolveTemporaryRoot names the temporary root by its real path, the form the
// program records. macOS reaches it through a symbolic link, and Windows may
// abbreviate the user directory in it.
func resolveTemporaryRoot() error {
	resolved, err := filepath.EvalSymlinks(os.TempDir())
	if err != nil {
		return err
	}
	keys := []string{"TMPDIR"}
	if runtime.GOOS == "windows" {
		keys = []string{"TMP", "TEMP"}
	}
	for _, key := range keys {
		if err := os.Setenv(key, resolved); err != nil {
			return err
		}
	}
	return nil
}

// provideInertHosts puts a stand-in for every platform's default program first
// on PATH. Tests resolve the same programs on every machine and never reach a
// host installed there; a stand-in that is run only fails. ZCode's default
// program is node, which tests need, so ZCode has no stand-in.
func provideInertHosts(directory string) error {
	if err := os.Mkdir(directory, 0700); err != nil {
		return err
	}
	for _, platform := range host.All() {
		for _, field := range platform.Configuration {
			if !field.Executable || field.Default == "node" {
				continue
			}
			name := field.Default
			if name == "" {
				name = platform.InstallName
			}
			script := "#!/bin/sh\nexit 91\n"
			if runtime.GOOS == "windows" {
				name, script = name+".cmd", "@exit /b 91\r\n"
			}
			if err := os.WriteFile(filepath.Join(directory, name), []byte(script), 0700); err != nil {
				return err
			}
		}
	}
	return os.Setenv("PATH", directory+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// HostFilteredEnvironment removes every host identity and configuration variable
// owned by the platform layer from base, so a subprocess under test observes the
// default provider; extra entries are appended after filtering.
func HostFilteredEnvironment(base []string, extra ...string) []string {
	hostKeys := map[string]bool{}
	for _, key := range lifecycle.ProviderEnvironmentKeys() {
		hostKeys[key] = true
	}
	filtered := make([]string, 0, len(base)+len(extra))
	for _, entry := range base {
		if key, _, _ := strings.Cut(entry, "="); !hostKeys[key] {
			filtered = append(filtered, entry)
		}
	}
	return append(filtered, extra...)
}
