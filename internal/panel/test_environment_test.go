package panel

import (
	"fmt"
	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/harness"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// userFolderKeys locate the user's own directories. Tests point them at
// temporary homes to isolate formal-gates. An installed browser resolves its
// own folders through them, so it runs with the values the suite started with.
var userFolderKeys = []string{"HOME", "USERPROFILE", "LOCALAPPDATA", "APPDATA", "XDG_CACHE_HOME", "XDG_CONFIG_HOME"}

// userFolderRecord prefixes the variables that carry the user's folders from
// the suite to its native test children.
const userFolderRecord = "FORMAL_GATES_DOM_USER_"

func TestMain(m *testing.M) {
	testkit.IsolateHostEnvironment()
	// Native test children inherit the suite-owned browser profile and folders.
	if os.Getenv("FORMAL_GATES_DOM_PROFILE") != "" {
		os.Exit(testkit.RunWithIsolatedHome(m.Run))
	}
	for _, key := range userFolderKeys {
		value, ok := os.LookupEnv(key)
		if !ok {
			continue
		}
		if err := os.Setenv(userFolderRecord+key, value); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
	os.Exit(testkit.RunWithIsolatedHome(func() int {
		profile := filepath.Join(os.Getenv("HOME"), "browser")
		if err := os.Setenv("FORMAL_GATES_DOM_PROFILE", profile); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		defer os.Unsetenv("FORMAL_GATES_DOM_PROFILE")
		code := m.Run()
		if err := removeBrowserProfile(profile); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return code
	}))
}

// browserCommand runs a browser, or the probe that starts one, in the user's
// own folders.
func browserCommand(name string, args ...string) *exec.Cmd {
	cmd := exec.Command(name, args...)
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if !slices.ContainsFunc(userFolderKeys, func(folder string) bool { return strings.EqualFold(folder, key) }) {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	for _, key := range userFolderKeys {
		if value, ok := os.LookupEnv(userFolderRecord + key); ok {
			cmd.Env = append(cmd.Env, key+"="+value)
		}
	}
	return cmd
}

// browserSlots serializes native children sharing the suite's browser profile.
var browserSlots = make(chan struct{}, 1)

func testDependencies() app.Dependencies {
	return app.Dependencies{
		ResolveInstallation: testkit.FixtureInstallation[app.Admission],
		NativeConfigRoot:    harness.NativeConfigRoot,
		NativeUsageSource:   harness.NativeUsageSource,
		WorkerTools:         harness.WorkerToolDeclarations,
		NativeStartVerifier: harness.VerifyNativeStart,
		NativeJobAlive:      harness.NativeJobAlive,
	}
}
