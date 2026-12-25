package host

import "testing"

func TestConfirmationUsesVerifiedNativePolicyContract(t *testing.T) {
	for _, descriptor := range All() {
		if !descriptor.Installable {
			continue
		}
		want := ConfirmationHostPermission
		if descriptor.ID == Codex {
			want = ConfirmationElicitation
		}
		if descriptor.Confirmation != want {
			t.Errorf("%s ordinary confirmation source=%q want=%q", descriptor.ID, descriptor.Confirmation, want)
		}
	}
}

func TestRegistryExposesFiniteInstallableHostCapabilities(t *testing.T) {
	for _, want := range []struct {
		value       string
		id          string
		installName string
	}{
		{"claude", Claude, "claude"},
		{"codex", Codex, "codex"},
		{"cursor", Cursor, "cursor"},
		{"dsh", DeepSeek, "dsh"},
		{"z-code", ZCode, "zcode"},
		{"cbc", WorkBuddy, "workbuddy"},
		{"devin", "devin", "devin"},
	} {
		descriptor, err := Lookup(want.value)
		if err != nil {
			t.Fatal(err)
		}
		if descriptor.ID != want.id || descriptor.InstallName != want.installName {
			t.Fatalf("Lookup(%q)=%+v", want.value, descriptor)
		}
		if !descriptor.Installable {
			t.Fatalf("%q is not installable", want.id)
		}
	}
}

func TestZCodeDescriptorDeclaresHooksInBothScopes(t *testing.T) {
	descriptor, err := Lookup(ZCode)
	if err != nil {
		t.Fatal(err)
	}
	if descriptor.Paths.GlobalHookConfig != ".zcode/cli/config.json" || descriptor.Paths.ProjectHookConfig != ".zcode/config.json" {
		t.Fatalf("unexpected ZCode hook paths: %+v", descriptor.Paths)
	}
	if descriptor.Hook.Kind != HookZCode || descriptor.Hook.Protocol != ProtocolZCode || descriptor.Hook.GateEvent != "PreToolUse" || descriptor.Hook.GateMatcher != ".*" || descriptor.Hook.TurnEndEvent != "Stop" || !descriptor.Hook.LimitsTurnEnds {
		t.Fatalf("unexpected ZCode hook descriptor: %+v", descriptor.Hook)
	}

}

func TestInstallableListsComeFromRegistry(t *testing.T) {
	if got, want := InstallableNames(), []string{"claude", "codex", "cursor", "dsh", "zcode", "workbuddy", "devin"}; !equalStrings(got, want) {
		t.Fatalf("InstallableNames()=%v, want %v", got, want)
	}
	if got, want := InstallableIDs(), []string{Claude, Codex, Cursor, DeepSeek, ZCode, WorkBuddy, "devin"}; !equalStrings(got, want) {
		t.Fatalf("InstallableIDs()=%v, want %v", got, want)
	}
}

func TestDSHUsesNativeToolPermissionAuthority(t *testing.T) {
	d, err := Lookup(DeepSeek)
	if err != nil || d.Confirmation != ConfirmationHostPermission {
		t.Fatalf("DSH tool permission channel: %+v %v", d, err)
	}
}

func TestDevinDescriptorExposesItsExecutableAndHostContract(t *testing.T) {
	d, err := Lookup("devin")
	if err != nil {
		t.Fatal(err)
	}
	if d.ManifestName != "Devin" || d.Paths.ProjectBase != ".devin/skills" || d.Paths.ProjectHookConfig != ".devin/config.json" || d.Paths.ProjectManaged != "AGENTS.md" {
		t.Fatalf("native host paths: %+v", d)
	}
	if d.Hook.Kind != HookNested || d.Hook.Protocol != ProtocolGeneric || d.Hook.GateEvent != "PreToolUse" || d.Hook.GateMatcher != ".*" || !d.Hook.BindProvider || d.Hook.ProjectDirEnv != "DEVIN_PROJECT_DIR" {
		t.Fatalf("native hooks: %+v", d.Hook)
	}
	if d.Confirmation != ConfirmationHostPermission {
		t.Fatalf("devin confirmation channel: %q", d.Confirmation)
	}
	if d.ReadUsage != nil || d.LifecycleRequired {
		t.Fatalf("unsupported capabilities advertised: %+v", d)
	}
	if len(d.Configuration) != 1 || d.Configuration[0].Name != "devinExecutable" || d.Configuration[0].Default != "devin" {
		t.Fatalf("devin executable configuration: %+v", d.Configuration)
	}
	adapter, err := LookupAdapter("devin")
	if err != nil {
		t.Fatal(err)
	}
	// The bare descriptor (no registered native adapter in this binary) keeps
	// the adapter-less contract: never an execution-selection platform.
	if _, ok := adapter.(SelectionAdapter); ok {
		t.Fatal("unverified native model catalogue advertised")
	}
}

func equalStrings(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

func TestWorkBuddyDescriptorProvidesNativeInstallationWithoutGlobalHooks(t *testing.T) {
	descriptor, err := Lookup(WorkBuddy)
	if err != nil {
		t.Fatal(err)
	}
	if descriptor.Paths.GlobalBase != ".codebuddy/skills" || descriptor.Paths.ProjectManaged != "CODEBUDDY.md" || descriptor.Paths.GlobalHookConfig != "" || descriptor.Paths.ProjectHookConfig != "" || !descriptor.LifecycleRequired {
		t.Fatalf("native WorkBuddy install contract=%+v", descriptor)
	}
}

func TestConversationSessionReadsNativeToolMetadata(t *testing.T) {
	for _, test := range []struct {
		metadata, session string
		wantError         bool
	}{
		{metadata: ""},
		{metadata: `{"com.zcode/request-context":{"session_id":"zcode-session","turn_id":"original-turn"}}`, session: "zcode-session"},
		{metadata: `{"x-codex-turn-metadata":{"thread_id":"codex-session","turn_id":"original-turn"}}`, session: "codex-session"},
		{metadata: `{"x-codex-turn-metadata":"{\"thread_id\":\"codex-string-session\",\"turn_id\":\"original-turn\"}"}`, session: "codex-string-session"},
		{metadata: `{"thread_id":"codex-flat-session","threadId":"codex-flat-session"}`, session: "codex-flat-session"},
		{metadata: `{"threadId":"codex-camel-session"}`, session: "codex-camel-session"},
		{metadata: `{"x-codex-turn-metadata":"invalid-json"}`, wantError: true},
	} {
		call, err := ReadCall([]byte(test.metadata), nil)
		session := call.Session
		if session != test.session || (err != nil) != test.wantError {
			t.Fatalf("metadata %s: session=%q err=%v, want session=%q error=%v", test.metadata, session, err, test.session, test.wantError)
		}
	}
}

// User configuration is commonly set globally for every terminal, so only the
// markers a host sets for its own processes identify the calling host.
func TestFromEnvironmentIgnoresUserConfiguration(t *testing.T) {
	for _, descriptor := range All() {
		for _, key := range descriptor.EnvironmentKeys {
			t.Setenv(key, "")
		}
		for _, key := range descriptor.ConfigurationKeys {
			t.Setenv(key, t.TempDir())
		}
	}
	t.Setenv("CODEX_CLI_PATH", "codex")
	if current, known := FromEnvironment(); known {
		t.Fatalf("user configuration identified calling host %q", current)
	}
	t.Setenv("CODEX_THREAD_ID", "01900000-0000-7000-8000-000000000001")
	if current, known := FromEnvironment(); !known || current != Codex {
		t.Fatalf("Codex thread marker identified %q, %v", current, known)
	}
	t.Setenv("CODEX_THREAD_ID", "")
	t.Setenv("DSH_SESSION_ID", "original-dsh-session")
	if current, known := FromEnvironment(); !known || current != DeepSeek {
		t.Fatalf("DSH session marker identified %q, %v", current, known)
	}
}
