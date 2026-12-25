package host

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// codexWorkspaceProfile is the permission_profile Codex Desktop 0.174 records
// for workspace-write with network restricted.
func codexWorkspaceProfile(workspace string) string {
	return `{"type":"managed","file_system":{"type":"restricted","entries":[` +
		`{"path":{"type":"special","value":{"kind":"root"}},"access":"read"},` +
		`{"path":{"type":"path","path":` + quoteJSON(workspace) + `},"access":"write"},` +
		`{"path":{"type":"special","value":{"kind":"slash_tmp"}},"access":"write"},` +
		`{"path":{"type":"special","value":{"kind":"tmpdir"}},"access":"write"},` +
		`{"path":{"type":"path","path":` + quoteJSON(filepath.Join(workspace, ".git")) + `},"access":"read","missing_path_behavior":"skip"},` +
		`{"path":{"type":"path","path":` + quoteJSON(filepath.Join(workspace, ".codex")) + `},"access":"read","missing_path_behavior":"skip"}` +
		`]},"network":"restricted"}`
}

func quoteJSON(value string) string {
	body, _ := json.Marshal(value)
	return string(body)
}

func TestCodexControllerGrantReadsTheLiveTurnPermissions(t *testing.T) {
	workspace := filepath.Join(t.TempDir(), "project")
	for _, scenario := range []struct {
		name, approval, profile, sandbox string
		want                             Grant
		cause                            string
	}{
		{name: "full access", approval: `"never"`, profile: `{"type":"disabled"}`, sandbox: `{"type":"danger-full-access"}`,
			want: Grant{Write: WriteAll, Read: ReadAll, Network: NetworkOn, Escalation: EscalationDeny}},
		{name: "legacy full access", approval: `{"granular":{"mcp_elicitations":true,"rules":true}}`, sandbox: `{"type":"danger-full-access"}`,
			want: Grant{Write: WriteAll, Read: ReadAll, Network: NetworkOn, Escalation: EscalationDeny}},
		{name: "workspace write", approval: `"on-request"`, profile: codexWorkspaceProfile(workspace), sandbox: `{"type":"workspace-write","network_access":false}`,
			want: Grant{Write: WriteWorkspace, Read: ReadAll, Network: NetworkOff, Escalation: EscalationAsk}},
		{name: "another workspace", approval: `"untrusted"`, profile: codexWorkspaceProfile(filepath.Join(filepath.Dir(workspace), "other")),
			want: Grant{Write: WriteNone, Read: ReadAll, Network: NetworkOff, Escalation: EscalationAsk}},
		{name: "legacy restricted", approval: `"never"`, sandbox: `{"type":"workspace-write"}`, cause: "no permission profile"},
		{name: "external sandbox", approval: `"never"`, profile: `{"type":"external","network":"enabled"}`, cause: `"external" permission profile`},
		{name: "unknown approval", approval: `"sometimes"`, profile: `{"type":"disabled"}`, cause: `"sometimes" approval policy`},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			home := t.TempDir()
			context := map[string]any{"turn_id": "controller-turn", "model": "model", "effort": "low", "approval_policy": json.RawMessage(scenario.approval)}
			if scenario.profile != "" {
				context["permission_profile"] = json.RawMessage(scenario.profile)
			}
			if scenario.sandbox != "" {
				context["sandbox_policy"] = json.RawMessage(scenario.sandbox)
			}
			writeCodexRollout(t, filepath.Join(home, "sessions", "2026", "12", "08"), codexParentID,
				codexIdentity(codexParentID, "")+codexStarted("controller-turn")+codexRecord("turn_context", context))
			got, err := readCodexControllerGrant(Call{Provider: Codex, Session: codexParentID, Turn: "controller-turn"}, home, workspace)
			if scenario.cause != "" {
				if !errors.Is(err, ErrUnmappableGrant) || !strings.Contains(err.Error(), scenario.cause) {
					t.Fatalf("unmappable permission was mapped: %+v %v", got, err)
				}
				return
			}
			if err != nil || got != scenario.want {
				t.Fatalf("grant = %+v, %v; want %+v", got, err, scenario.want)
			}
		})
	}
}

// codexSandboxState is the codex/sandbox-state Codex Desktop 0.174 sends for
// workspace-write with network restricted, spaced as received.
const codexSandboxState = `{"permissionProfile": {"type": "managed", "network": "restricted"}, "sandboxCwd": "file:///C:/project", "useMxc": false}`

func TestCodexCallCarriesOnlyItsOwnLentSandbox(t *testing.T) {
	executable := filepath.Join(t.TempDir(), "codex.exe")
	launcher := `{"codexExecutable":` + quoteJSON(executable) + `}`
	turn := `"x-codex-turn-metadata":{"thread_id":"` + codexParentID + `","turn_id":"controller-turn"}`
	call, err := ReadCall(json.RawMessage(`{`+turn+`,"codex/sandbox-state":`+codexSandboxState+`,"codex/sandbox-state-meta":{},"codex/sandbox-launcher":`+launcher+`}`), nil)
	want := &Confinement{Argv: []string{executable, "sandbox", "--sandbox-state-json", codexSandboxState, "--"}}
	if err != nil || call.Provider != Codex || !call.Sandbox.Equal(want) || call.Sandbox.MissingLauncher() {
		t.Fatalf("the Codex call lost its exact sandbox: %+v %v", call.Sandbox, err)
	}
	incomplete := &Confinement{Argv: []string{"", "sandbox", "--sandbox-state-json", codexSandboxState, "--"}}
	for _, fields := range []string{"", `,"codex/sandbox-launcher":{"codexExecutable":""}`} {
		call, err := ReadCall(json.RawMessage(`{`+turn+`,"codex/sandbox-state":`+codexSandboxState+fields+`}`), nil)
		if err != nil || !call.Sandbox.MissingLauncher() || !call.Sandbox.Equal(incomplete) {
			t.Fatalf("missing launcher lost the original Codex declaration: %+v %v", call.Sandbox, err)
		}
	}
	for name, metadata := range map[string]string{
		"Claude":       `{"claudecode/toolUseId":"tool","codex/sandbox-state":` + codexSandboxState + `,"codex/sandbox-launcher":` + launcher + `}`,
		"generic":      `{"threadId":"thread","codex/sandbox-state":` + codexSandboxState + `,"codex/sandbox-launcher":` + launcher + `}`,
		"Codex native": `{` + turn + `}`,
	} {
		call, err := ReadCall(json.RawMessage(metadata), nil)
		if err != nil || call.Sandbox != nil || call.Sandbox.MissingLauncher() {
			t.Fatalf("a %s call took Codex sandbox keys as a lent sandbox: %+v %v", name, call, err)
		}
	}
}

func TestDSHRootCallCarriesTheShellItsParentLent(t *testing.T) {
	shell := `{"argv":["G:\\DSH Desktop\\DSH Desktop.exe","G:\\DSH Desktop\\resources\\app.asar\\runner.js","--workspace","C:\\project","--mode","read-only","--"],"environment":{"ELECTRON_RUN_AS_NODE":"1"}}`
	source := `"formal-gates/native-command-source":{"turn":"4","policy":"C:\\temp\\record.json","editChecks":true,"sandbox":` + shell + `}`
	call, err := ReadCall(json.RawMessage(`{"formal-gates/owner":{"provider":"deepseek-harness","session":"controller","transcript":"C:\\controller.jsonl"},"formal-gates/call-id":"call",`+source+`}`), nil)
	want := &Confinement{Argv: []string{`G:\DSH Desktop\DSH Desktop.exe`, `G:\DSH Desktop\resources\app.asar\runner.js`, "--workspace", `C:\project`, "--mode", "read-only", "--"},
		Environment: map[string]string{"ELECTRON_RUN_AS_NODE": "1"}}
	if err != nil || !call.Sandbox.Equal(want) || !call.DirectCommands || call.NativeCommandPolicy != `C:\temp\record.json` {
		t.Fatalf("the DSH root call lost its lent shell: %+v %v", call, err)
	}
	child, err := ReadCall(json.RawMessage(`{"formal-gates/owner":{"provider":"deepseek-harness","session":"child","parent":"controller"},"formal-gates/call-id":"call",`+source+`}`), nil)
	if err != nil || child.Sandbox != nil {
		t.Fatalf("a DSH child call took the parent's shell: %+v %v", child, err)
	}
	unconfined, err := ReadCall(json.RawMessage(`{"formal-gates/owner":{"provider":"deepseek-harness","session":"controller"},"formal-gates/native-command-source":{"turn":"4","policy":"C:\\temp\\record.json"}}`), nil)
	if err != nil || unconfined.Sandbox != nil || !unconfined.DirectCommands {
		t.Fatalf("a DSH call without a lent shell gained one: %+v %v", unconfined, err)
	}
}

func TestCodexProfileGrantAppliesEntryPrecedenceToTheWorkspace(t *testing.T) {
	workspace := filepath.Join(t.TempDir(), "project")
	entry := func(path, access string) string {
		return `{"path":{"type":"path","path":` + quoteJSON(path) + `},"access":"` + access + `"}`
	}
	root := func(access string) string {
		return `{"path":{"type":"special","value":{"kind":"root"}},"access":"` + access + `"}`
	}
	profile := func(entries ...string) json.RawMessage {
		return json.RawMessage(`{"type":"managed","network":"enabled","file_system":{"type":"restricted","entries":[` + strings.Join(entries, ",") + `]}}`)
	}
	for _, scenario := range []struct {
		name        string
		profile     json.RawMessage
		write, read string
	}{
		{"unrestricted files", json.RawMessage(`{"type":"managed","network":"enabled","file_system":{"type":"unrestricted"}}`), WriteAll, ReadAll},
		{"whole disk write", profile(root("write")), WriteAll, ReadAll},
		{"whole disk write with read-only metadata", profile(root("write"), entry(filepath.Join(workspace, ".git"), "read")), WriteWorkspace, ReadAll},
		{"ancestor write", profile(root("read"), entry(filepath.Dir(workspace), "write")), WriteWorkspace, ReadAll},
		{"workspace read-only under a writable ancestor", profile(root("read"), entry(filepath.Dir(workspace), "write"), entry(workspace, "read")), WriteNone, ReadAll},
		{"deny beats write on the same path", profile(root("read"), entry(workspace, "write"), entry(workspace, "deny")), WriteNone, ReadRestricted},
		{"credential deny", profile(root("read"), entry(workspace, "write"), `{"path":{"type":"glob_pattern","pattern":"**/.ssh"},"access":"deny"}`), WriteWorkspace, ReadRestricted},
		{"workspace only", profile(entry(workspace, "write")), WriteWorkspace, ReadWorkspace},
	} {
		got, err := codexProfileGrant(scenario.profile, workspace)
		if err != nil || got.Write != scenario.write || got.Read != scenario.read || got.Network != NetworkOn {
			t.Fatalf("%s: grant = %+v, %v; want write %s read %s", scenario.name, got, err, scenario.write, scenario.read)
		}
	}
	for _, unmappable := range []json.RawMessage{
		profile(entry(filepath.Join(filepath.Dir(workspace), "other"), "write")),
		profile(root("read"), `{"path":{"type":"special","value":{"kind":"project_roots"}},"access":"write"}`),
		json.RawMessage(`{"type":"managed","network":"partial","file_system":{"type":"unrestricted"}}`),
	} {
		if got, err := codexProfileGrant(unmappable, workspace); err == nil {
			t.Fatalf("unmappable profile %s was mapped to %+v", unmappable, got)
		}
	}
}

func TestDSHControllerGrantReadsTheLiveParentRecord(t *testing.T) {
	directory := t.TempDir()
	workspace := filepath.Join(directory, "project")
	transcript := filepath.Join(directory, "controller.jsonl")
	policy := filepath.Join(directory, "policy.json")
	call := Call{Provider: DeepSeek, Session: "controller", Owner: CallOwner{Transcript: transcript}, NativeCommandPolicy: policy}
	var lent *Confinement
	record := func(mode, root string, pid int) {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"session": "controller", "transcript": transcript, "mode": mode, "workspaceRoot": root, "sandbox": lent, "pid": pid})
		if err := os.WriteFile(policy, body, 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, scenario := range []struct {
		mode, root string
		want       Grant
	}{
		{"danger-full-access", "", Grant{Write: WriteAll, Read: ReadAll, Network: NetworkOn, Escalation: EscalationDeny}},
		{"workspace-write", directory, Grant{Write: WriteWorkspace, Read: ReadAll, Network: NetworkOn, Escalation: EscalationDeny}},
		{"workspace-write", filepath.Join(directory, "other"), Grant{Write: WriteNone, Read: ReadAll, Network: NetworkOn, Escalation: EscalationDeny}},
		{"read-only", directory, Grant{Write: WriteNone, Read: ReadAll, Network: NetworkOn, Escalation: EscalationDeny}},
	} {
		record(scenario.mode, scenario.root, os.Getpid())
		got, err := readDSHControllerGrant(call, "", workspace)
		if err != nil || got != scenario.want {
			t.Fatalf("%s under %s: grant = %+v, %v", scenario.mode, scenario.root, got, err)
		}
	}
	record("custom", directory, os.Getpid())
	if got, err := readDSHControllerGrant(call, "", workspace); !errors.Is(err, ErrUnmappableGrant) {
		t.Fatalf("an unknown DSH mode was mapped: %+v", got)
	}
	record("danger-full-access", "", 0)
	if got, err := readDSHControllerGrant(call, "", workspace); err == nil || errors.Is(err, ErrUnmappableGrant) {
		t.Fatalf("a record without its live parent supplied a grant: %+v", got)
	}
	readOnly := &Confinement{Argv: []string{"runner", "--mode", "read-only", "--"}}
	call.Sandbox, lent = readOnly, readOnly
	record("read-only", directory, os.Getpid())
	if got, err := readDSHControllerGrant(call, "", workspace); err != nil || got.Write != WriteNone {
		t.Fatalf("the shell lent under the recorded mode lost its grant: %+v %v", got, err)
	}
	lent = nil
	record("workspace-write", directory, os.Getpid())
	if got, err := readDSHControllerGrant(call, "", workspace); err == nil {
		t.Fatalf("a shell lent under another mode supplied the recorded grant: %+v", got)
	}
}

func TestGrantWidensNamesEachWiderDimension(t *testing.T) {
	controller := Grant{Write: WriteWorkspace, Read: ReadRestricted, Network: NetworkOff, Escalation: EscalationAsk}
	for _, scenario := range []struct {
		grant   Grant
		widened []string
	}{
		{controller, nil},
		{Grant{Write: WriteNone, Read: ReadWorkspace, Network: NetworkOff, Escalation: EscalationDeny}, nil},
		{Grant{Write: WriteAll, Read: ReadAll, Network: NetworkOn, Escalation: EscalationAllow}, []string{"file write", "file read", "network", "escalation"}},
		{Grant{Write: WriteWorkspace, Read: ReadRestricted, Network: NetworkOn, Escalation: EscalationDeny}, []string{"network"}},
	} {
		if got := scenario.grant.Widens(controller); !slices.Equal(got, scenario.widened) {
			t.Fatalf("%+v widens %v, want %v", scenario.grant, got, scenario.widened)
		}
	}
}

func TestDSHExecutorLevelsAreDeclaredNarrowestFirst(t *testing.T) {
	dsh, err := Lookup(DeepSeek)
	if err != nil {
		t.Fatal(err)
	}
	for _, goos := range []string{"windows", "darwin", "linux", runtime.GOOS} {
		levels := dsh.ExecutorLevels[goos]
		if len(levels) == 0 {
			t.Fatalf("DSH declares no runner level on %s", goos)
		}
		for i, level := range levels {
			// Windows workspace-write leaves a standing Low integrity label on
			// the workspace.
			if goos == "windows" && level.Sandbox == "workspace-write" {
				t.Fatalf("DSH applies workspace-write as a Windows runner: %+v", levels)
			}
			if level.Sandbox == "" || level.Approval != "never" || level.Grant.Escalation != EscalationDeny {
				t.Fatalf("%s level %+v is not a non-interactive native setting", goos, level)
			}
			if i > 0 && len(levels[i-1].Grant.Widens(level.Grant)) != 0 {
				t.Fatalf("%s levels are not ordered narrowest first: %+v", goos, levels)
			}
		}
	}
}
