package harness

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
)

type zcodeLoginFixture struct {
	user      string
	directory string
	binding   map[string]any
}

// newZcodeLoginFixture is a user whose ZCode selected the individual plan of p1
// and whose own login the system protects.
func newZcodeLoginFixture(t *testing.T) *zcodeLoginFixture {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not available")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	f := &zcodeLoginFixture{user: t.TempDir(), directory: zcodeTestCredentialHelper(t)}
	script, catalogue := filepath.Join(home, "zcode.cjs"), filepath.Join(home, "zcode-builtin.json")
	if err := os.WriteFile(script, []byte(`console.log('zcode 0.18.4')`), 0o600); err != nil {
		t.Fatal(err)
	}
	rule := func(provider, mode string) map[string]any {
		return map[string]any{"providerId": provider, "config": map[string]any{"access": map[string]any{"type": zcodeAccountAccessType, "accountType": "bigmodel", "mode": mode}}}
	}
	if err := writeAtomicJSON(catalogue, map[string]any{"revision": 1, "config": map[string]any{"providerConfigRules": map[string]any{"providerRules": []any{
		rule("p1", "individual-coding-plan"), rule("p2", "team-coding-plan"), map[string]any{"providerId": "personal", "config": map[string]any{"access": map[string]any{"type": "api-key"}}},
	}}}}); err != nil {
		t.Fatal(err)
	}
	f.write(t, zcodeCredentialsFile, map[string]any{"oauth:active_provider": "enc:v2:os:protected"})
	f.selectPlan(t, "individual-coding-plan")
	f.binding = map[string]any{
		"launch": map[string]any{"executable": resolveNativePath(node), "script": script}, "cataloguePinned": true,
		"environment": map[string]any{"ZCODE_DATA_BASE_DIR": f.user, zcodeBuiltinCatalogueEnv: catalogue,
			zcodePersonalConfigEnv: f.file(zcodePersonalConfig), zcodeCredentialHelperEnv: f.file(zcodeCredentialsFile)},
	}
	return f
}

func (f *zcodeLoginFixture) file(name string) string {
	return filepath.Join(f.user, ".zcode", "v2", name)
}

func (f *zcodeLoginFixture) write(t *testing.T, name string, value map[string]any) {
	t.Helper()
	if err := writeAtomicJSON(f.file(name), value); err != nil {
		t.Fatal(err)
	}
}

func (f *zcodeLoginFixture) selectPlan(t *testing.T, mode string) {
	t.Helper()
	f.write(t, zcodeSettingFile, map[string]any{"providerFamilyDomain": "bigmodel", "providerFamilyConnectionSelections": map[string]any{"bigmodel": map[string]any{"kind": mode}}})
}

func (f *zcodeLoginFixture) request(provider string) map[string]any {
	request := map[string]any{"provider": host.ZCode, "binding": f.binding, "workspace": f.user, "read_only": true}
	if provider != "" {
		request["model"] = `{"modelId":"m1","providerId":"` + provider + `"}`
	}
	return request
}

func (f *zcodeLoginFixture) signedIn(t *testing.T, provider string) bool {
	t.Helper()
	ok, err := zcodeSignedIn(f.request(provider), f.directory)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

func TestZcodeNeedsALoginOnlyForAnAccountProvider(t *testing.T) {
	f := newZcodeLoginFixture(t)
	for _, provider := range []string{"", "p1", "p2"} {
		if f.signedIn(t, provider) {
			t.Fatalf("a protected login served %q", provider)
		}
	}
	if !f.signedIn(t, "personal") {
		t.Fatal("a personal provider asked for an account login")
	}
	f.selectPlan(t, "team-coding-plan")
	if !f.signedIn(t, "") {
		t.Fatal("a plan the official login cannot serve asked for it while looking at the models")
	}
	if _, err := zcodeLoginCommands(f.request("p2"), f.directory); err == nil || !strings.Contains(err.Error(), "个人编码套餐") {
		t.Fatalf("team plan login = %v", err)
	}
	f.write(t, zcodeCredentialsFile, map[string]any{"account-provider:p1:identity": "account", "account-provider:coding-plan:p1:account:account:api-key": "fixture-key"})
	if !f.signedIn(t, "p1") {
		t.Fatal("the user's own readable login was not used")
	}
}

func TestZcodeLoginCommandsUseThePluginsOwnStore(t *testing.T) {
	f := newZcodeLoginFixture(t)
	protected := readTestFile(t, f.file(zcodeCredentialsFile))
	commands, err := zcodeLoginCommands(f.request(""), f.directory)
	if err != nil {
		t.Fatal(err)
	}
	store, err := zcodeOwnLoginStore()
	if err != nil {
		t.Fatal(err)
	}
	launch := jsondoc.Get(f.binding, "launch")
	program := []any{jsondoc.Get(launch, "executable"), jsondoc.Get(launch, "script")}
	want := [][]any{append(program[:2:2], "login", "bigmodel", "--no-browser"), append(program[:2:2], "--mode", "plan", "--prompt", "只回复 OK")}
	if len(commands) != len(want) || !commands[0].printsPage || commands[1].printsPage {
		t.Fatalf("official commands = %v", commands)
	}
	secret := commands[0].environment[zcodeCredentialSecretEnv]
	if len(secret) != 64 || strings.HasPrefix(string(store), f.user) {
		t.Fatalf("secret of %d characters in %s", len(secret), store)
	}
	for index, command := range commands {
		if mustCanonical(t, want[index]) != mustCanonical(t, stringsAsList(command.argv)) {
			t.Fatalf("official command = %q, want %q", command.argv, want[index])
		}
		if command.environment["ZCODE_DATA_BASE_DIR"] != store.data() || command.environment[zcodeCredentialSecretEnv] != secret ||
			command.environment[zcodePersonalConfigEnv] != store.native(zcodePersonalConfig) {
			t.Fatalf("official command writes outside the plugin's store: %v", command.environment)
		}
	}
	if again, err := zcodeLoginCommands(f.request(""), f.directory); err != nil || again[0].environment[zcodeCredentialSecretEnv] != secret {
		t.Fatal("a later login lost the key of the stored one", err)
	}
	if readTestFile(t, f.file(zcodeCredentialsFile)) != protected || nativeBindingEnvironment(f.binding)["ZCODE_DATA_BASE_DIR"] != f.user {
		t.Fatal("the user's own login or the frozen launch changed")
	}
}

func stringsAsList(values []string) []any {
	list := make([]any, len(values))
	for index, value := range values {
		list[index] = value
	}
	return list
}

func TestZcodeOfficialLoginServesTheProtectedAccount(t *testing.T) {
	var status atomic.Int32
	status.Store(http.StatusOK)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/biz/v1/organization/org/projects/project/api_keys/key/access_tokens" || r.Header.Get("Authorization") != "Bearer fixture-login" {
			t.Error("the login or its project changed")
		}
		w.WriteHeader(int(status.Load()))
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "data": map[string]any{"accessToken": "fixture-token", "tokenType": "Bearer", "expiresIn": 600, "expiresAt": time.Now().Unix() + 600}})
	}))
	defer server.Close()
	f := newZcodeLoginFixture(t)
	commands, err := zcodeLoginCommands(f.request(""), f.directory)
	if err != nil {
		t.Fatal(err)
	}
	secret := commands[0].environment[zcodeCredentialSecretEnv]
	scope := mustCanonical(t, []any{server.URL, "bigmodel", "account", nil, 1, "default"})
	entries := map[string]any{}
	for key, value := range map[string]string{
		"account-provider:p1:identity":                     "account",
		"account-provider:p1:auth-source":                  "oauth",
		"oauth:active_provider":                            "bigmodel",
		"oauth:bigmodel:access_token":                      "fixture-login",
		"project-key-location:v2:" + url.PathEscape(scope): `{"organizationId":"org","projectId":"project","apiKeyId":"key"}`,
	} {
		entries[key] = zcodeTestEncryptEnvironment(t, secret, value)
	}
	store, err := zcodeOwnLoginStore()
	if err != nil {
		t.Fatal(err)
	}
	if err := writeAtomicJSON(store.native(zcodeCredentialsFile), entries); err != nil {
		t.Fatal(err)
	}
	launch := jsondoc.Get(f.binding, "launch")
	client := &zcodeClient{directory: f.directory, executable: jsondoc.Text(jsondoc.Get(launch, "executable")), script: jsondoc.Text(jsondoc.Get(launch, "script")),
		hostData: f.user, environment: nativeBindingEnvironment(f.binding)}
	if token, err := client.requestAuth("p1", "bigmodel", "individual-coding-plan"); err != nil || token != "fixture-token" {
		t.Fatalf("credential of the plugin's login = %q %v", token, err)
	}
	if !f.signedIn(t, "") {
		t.Fatal("the plugin's login was not recognized")
	}
	overlay, err := zcodeAccountProviderConfiguration(zcodePinnedCatalogue(f.binding), nil, client)
	if err != nil || mustCanonical(t, jsondoc.Get(overlay, "providers")) != `["p1"]` {
		t.Fatalf("providers of the plugin's login = %v %v", overlay, err)
	}
	// A platform outage leaves the login alone; a refused login needs a new one.
	status.Store(http.StatusBadGateway)
	if !f.signedIn(t, "") {
		t.Fatal("an outage was taken for a missing login")
	}
	status.Store(http.StatusUnauthorized)
	if f.signedIn(t, "") {
		t.Fatal("an expired login passed as usable")
	}
}
