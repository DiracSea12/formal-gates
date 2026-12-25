package harness

import (
	"maps"
	"os"
	"path/filepath"
	"testing"

	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

func TestNativeConversationRootsFollowHomeAndConfiguration(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for _, key := range []string{"CLAUDE_CONFIG_DIR", "CODEX_HOME", "WORKBUDDY_CONFIG_DIR"} {
		t.Setenv(key, "")
	}
	for _, provider := range []string{"claude", "codex", "workbuddy"} {
		t.Run(provider, func(t *testing.T) {
			want := filepath.Join(home, "."+provider)
			if got, err := NativeConfigRoot(provider, settings.Values{}); err != nil || got != want {
				t.Fatal(got, want, err)
			}
			explicit := filepath.Join(home, "explicit")
			if got, err := NativeConfigRoot(provider, settings.Values{Native: map[string]string{provider + "ConfigRoot": explicit}}); err != nil || got != explicit {
				t.Fatal(got, explicit, err)
			}
		})
	}
	for _, selection := range []struct{ provider, key string }{{"claude", "CLAUDE_CONFIG_DIR"}, {"codex", "CODEX_HOME"}, {"workbuddy", "WORKBUDDY_CONFIG_DIR"}} {
		t.Run(selection.key, func(t *testing.T) {
			environmentRoot := filepath.Join(home, "environment")
			t.Setenv(selection.key, environmentRoot)
			want := environmentRoot
			if got, err := NativeConfigRoot(selection.provider, settings.Values{}); err != nil || got != want {
				t.Fatal(got, want, err)
			}
			configuredHome := filepath.Join(home, "configured")
			want = filepath.Join(configuredHome, "."+selection.provider)
			if got, err := NativeConfigRoot(selection.provider, settings.Values{Native: map[string]string{selection.provider + "Home": configuredHome}}); err != nil || got != want {
				t.Fatal(got, want, err)
			}
		})
	}
}

func TestNativeConfigRootSharesFrozenPathAndSourceWithoutExecutionAssets(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, platform := range []struct{ name, environment string }{{"claude", "CLAUDE_CONFIG_DIR"}, {"codex", "CODEX_HOME"}} {
		t.Run(platform.name, func(t *testing.T) {
			environmentRoot := filepath.Join(home, "environment", platform.name)
			t.Setenv(platform.environment, environmentRoot)
			for _, choice := range []struct {
				name, configuredHome, root, expected, source string
			}{
				{"environment", "", "", environmentRoot, platform.environment},
				{"home", filepath.Join(home, "configured"), "", filepath.Join(home, "configured", "."+platform.name), platform.name + "Home"},
				{"root", filepath.Join(home, "configured"), filepath.Join(home, "root"), filepath.Join(home, "root"), platform.name + "Home"},
			} {
				t.Run(choice.name, func(t *testing.T) {
					native := map[string]string{platform.name + "Executable": filepath.Join(home, "missing-executable"), platform.name + "Home": choice.configuredHome, platform.name + "ConfigRoot": choice.root, "workbuddyProductConfig": filepath.Join(home, "missing-product")}
					original := maps.Clone(native)
					root, err := NativeConfigRoot(platform.name, settings.Values{Native: native})
					if err != nil || root != choice.expected || !maps.Equal(native, original) {
						t.Fatal("session root required execution assets or changed configuration", root, err, native)
					}
					adapter, err := host.LookupAdapter(platform.name)
					if err != nil {
						t.Fatal(err)
					}
					native[platform.name+"Executable"] = executable
					sources := map[string]string{}
					if err := adapter.(host.NativePathResolver).ResolveNativePaths(native, sources); err != nil {
						t.Fatal(err)
					}
					key := platform.name + "ConfigRoot"
					if native[key] != root || sources[key] != choice.source {
						t.Fatal("frozen path differs from session lookup", native[key], root, sources[key], choice.source)
					}
				})
			}
		})
	}
}
