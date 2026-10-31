package validate

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/harness"
	"formal-gates/internal/host"
)

func init() {
	if os.Getenv("FORMAL_GATES_NATIVE_CHILD_PEER") != "1" {
		return
	}
	channel := &harness.HostChannel{}
	code := harness.ServeToolsWithContext(context.Background(), os.Stdin, os.Stdout, os.Stderr, []any{map[string]any{"name": "drive", "description": "Original native-child protocol request", "inputSchema": map[string]any{"type": "object"}}}, func(ctx context.Context, name string, raw json.RawMessage, _ func(any) error, metadata json.RawMessage) (any, error) {
		if name != "drive" || !channel.SupportsNativeChild(host.DeepSeek) {
			return nil, fmt.Errorf("native dispatch capability missing")
		}
		var owner struct {
			Owner struct {
				Session string `json:"session"`
			} `json:"formal-gates/owner"`
		}
		if json.Unmarshal(metadata, &owner) != nil || owner.Owner.Session != "actual-parent" {
			return nil, fmt.Errorf("actual parent identity changed")
		}
		var request map[string]any
		if err := json.Unmarshal(raw, &request); err != nil {
			return nil, err
		}
		return channel.NativeChild(ctx, request)
	}, nil, channel)
	os.Exit(code)
}

func TestDSHNativeChildSDKCreationUsesPluginOwner(t *testing.T) {
	sdk := os.Getenv("FORMAL_GATES_DSH_SDK_ROOT")
	if sdk == "" {
		t.Skip("FORMAL_GATES_DSH_SDK_ROOT is not set")
	}
	if _, err := os.Stat(filepath.Join(sdk, "@deepseek-ai", "dsh-agent-loop", "lib", "index.js")); err != nil {
		t.Fatal(err)
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"named", "custom"} {
		t.Run(mode, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
			t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
			t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
			t.Setenv("DSH_HOME", filepath.Join(home, ".dsh"))
			binary := filepath.Join(home, ".local", "bin", "formal-gates")
			if runtime.GOOS == "windows" {
				binary = filepath.Join(home, "AppData", "Local", "formal-gates", "bin", "formal-gates.exe")
			}
			relative, err := filepath.Rel(home, binary)
			if err != nil || relative == ".." || filepath.IsAbs(relative) || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
				t.Fatalf("isolated native peer is outside fixture home: %s", binary)
			}
			if err := os.MkdirAll(filepath.Dir(binary), 0700); err != nil {
				t.Fatal(err)
			}
			body, err := os.ReadFile(exe)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(binary, body, 0700); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			command := exec.CommandContext(ctx, node, filepath.Join("testdata", "dsh_native_child_sdk.test.mjs"), sdk, home, mode)
			command.Env = append(os.Environ(), "FORMAL_GATES_NATIVE_CHILD_PEER=1", "HOME="+home, "USERPROFILE="+home, "LOCALAPPDATA="+filepath.Join(home, "AppData", "Local"), "APPDATA="+filepath.Join(home, "AppData", "Roaming"), "CODEX_HOME="+filepath.Join(home, ".codex"), "DSH_HOME="+filepath.Join(home, ".dsh"))
			if out, err := command.CombinedOutput(); err != nil {
				t.Fatalf("actual SDK child creation failed: %v\n%s", err, out)
			} else {
				t.Log(string(out))
			}
			evidence, err := os.ReadFile(filepath.Join(home, "sdk-child-evidence.json"))
			if err != nil {
				t.Fatal(err)
			}
			t.Log(string(evidence))
		})
	}
}

func TestDSHNativeChildUsesOriginalHostConnection(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
	t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
	t.Setenv("DSH_HOME", filepath.Join(home, ".dsh"))
	binary := filepath.Join(home, ".local", "bin", "formal-gates")
	if runtime.GOOS == "windows" {
		binary = filepath.Join(home, "AppData", "Local", "formal-gates", "bin", "formal-gates.exe")
	}
	if err := os.MkdirAll(filepath.Dir(binary), 0700); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binary, body, 0700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(node, filepath.Join("testdata", "dsh_native_child.test.mjs"), home)
	cmd.Env = append(os.Environ(), "FORMAL_GATES_NATIVE_CHILD_PEER=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("original stdio native-child protocol failed: %v\n%s", err, out)
	} else {
		t.Log(string(out))
	}
}
