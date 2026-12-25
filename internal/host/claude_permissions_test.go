package host

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// The mode in force arrives in the call's source; the transcript rows of the
// same conversation can keep recording another mode.
func TestClaudeControllerGrantFollowsTheModeSuppliedWithTheCall(t *testing.T) {
	const session = "453fc047-66cc-4ebb-b3c7-3f01d0766bb8"
	home := t.TempDir()
	directory := filepath.Join(home, "projects", "G--project")
	if err := os.MkdirAll(directory, 0o755); err != nil {
		t.Fatal(err)
	}
	row := `{"type":"user","uuid":"user","cwd":"project","sessionId":"` + session + `","permissionMode":"default"}` + "\n"
	if err := os.WriteFile(filepath.Join(directory, session+".jsonl"), []byte(row), 0o644); err != nil {
		t.Fatal(err)
	}
	for mode, full := range map[string]bool{"bypassPermissions": true, "default": false, "": false} {
		source, err := DecodeCallSource([]byte(`{"session":"` + session + `","permissionMode":"` + mode + `"}`))
		if err != nil {
			t.Fatal(err)
		}
		call, err := ReadCall([]byte(`{"claudecode/toolUseId":"toolu_original"}`), source)
		if err != nil {
			t.Fatal(err)
		}
		grant, err := readClaudeControllerGrant(call, home, "")
		if full && runtime.GOOS == "windows" {
			if err != nil || !grant.Unconfined() {
				t.Fatalf("mode %q = %+v, %v; want the full grant", mode, grant, err)
			}
		} else if !errors.Is(err, ErrUnmappableGrant) || grant != (Grant{}) {
			t.Fatalf("mode %q = %+v, %v; want an unmappable grant", mode, grant, err)
		}
	}
}

func TestClaudeBypassPermissionsGrantsEverythingOnlyWithoutACommandSandbox(t *testing.T) {
	full := Grant{Write: WriteAll, Read: ReadAll, Network: NetworkOn, Escalation: EscalationAllow}
	if grant, err := claudeModeGrant("bypassPermissions", "windows"); err != nil || grant != full {
		t.Fatalf("windows bypass = %+v, %v; want %+v", grant, err, full)
	}
	for _, goos := range []string{"darwin", "linux"} {
		if grant, err := claudeModeGrant("bypassPermissions", goos); err == nil || grant != (Grant{}) {
			t.Fatalf("%s bypass = %+v, %v; want an unmappable grant", goos, grant, err)
		}
	}
	for _, mode := range []string{"default", "acceptEdits", "plan", "auto", "dontAsk"} {
		if grant, err := claudeModeGrant(mode, "windows"); err == nil || grant != (Grant{}) {
			t.Fatalf("windows %s = %+v, %v; want an unmappable grant", mode, grant, err)
		}
	}
}
