package harness

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
)

func TestZcodeCredentialHelperReadsOnlyValuesItsKeyOpens(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not available")
	}
	helper, err := filepath.Abs(zcodeCredentialHelper)
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	store := filepath.Join(home, zcodeCredentialsFile)
	setting := filepath.Join(home, zcodeSettingFile)
	if err := writeAtomicJSON(setting, map[string]any{"providerFamilyDomain": "family", "providerFamilyConnectionSelections": map[string]any{"family": map[string]any{"kind": "coding-plan"}}}); err != nil {
		t.Fatal(err)
	}
	format, _ := json.Marshal([]string{zcodeAccountKeyPrefix, zcodeAccountKeyInfix, zcodeAccountKeySuffix, zcodeAccountIdentityPrefix, zcodeAccountIdentitySuffix, setting})
	const identity = "account-provider:p1:identity"
	const requestKey = "account-provider:coding-plan:p1:account:fixture:api-key"
	const protected = "enc:v2:os:synthetic-protected-value"
	for _, tc := range []struct {
		name, key string
		values    map[string]string
		code      int
		secret    string
	}{
		{name: "identity", key: identity, values: map[string]string{requestKey: "fixture-key"}, code: 3},
		{name: "request-key", key: requestKey, values: map[string]string{identity: "fixture"}, code: 3},
		{name: "active-family", key: "oauth:active_provider", values: map[string]string{}, code: 3},
		{name: "user-info", key: "oauth:family:user_info", values: map[string]string{"oauth:active_provider": "family"}, code: 3},
		{name: "login", key: "oauth:family:access_token", values: map[string]string{"oauth:active_provider": "family", "oauth:family:user_info": `{"id":"fixture"}`}, code: 3},
		{name: "missing", values: map[string]string{identity: "fixture"}, code: 3},
		{name: "plain", values: map[string]string{identity: "fixture", requestKey: "fixture-key"}, secret: "fixture-key"},
		{name: "v1", values: map[string]string{identity: zcodeTestEncrypt(t, "fixture-secret", "fixture"), requestKey: zcodeTestEncrypt(t, "fixture-secret", "fixture-key")}, secret: "fixture-key"},
		{name: "v2-environment-key", values: map[string]string{identity: zcodeTestEncryptEnvironment(t, "fixture-secret", "fixture"), requestKey: zcodeTestEncryptEnvironment(t, "fixture-secret", "fixture-key")}, secret: "fixture-key"},
		{name: "v2-another-environment-key", values: map[string]string{identity: zcodeTestEncryptEnvironment(t, "another-secret", "fixture"), requestKey: "fixture-key"}, code: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.key != "" {
				tc.values[tc.key] = protected
			}
			if err := writeAtomicJSON(store, tc.values); err != nil {
				t.Fatal(err)
			}
			before := readTestFile(t, store)
			cmd := exec.Command(node, helper, "p1", store, "family", "unused-script", "coding-plan", string(format))
			cmd.Env = nativeChildEnvironment(map[string]string{"ZCODE_CREDENTIAL_SECRET": "fixture-secret"})
			body, err := cmd.Output()
			code := 0
			if exit, ok := err.(*exec.ExitError); ok {
				code = exit.ExitCode()
				if strings.Contains(string(exit.Stderr), protected) {
					t.Fatal("protected value leaked to helper stderr")
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(body), protected) {
				t.Error("protected value was submitted as a request credential")
			}
			if code != tc.code {
				t.Errorf("helper exit = %d, want %d", code, tc.code)
			}
			if tc.code != 0 && len(body) != 0 {
				t.Error("unavailable credential produced helper stdout")
			}
			if tc.code == 0 && jsondoc.Get(decodeTestJSON(t, string(body)), "secret") != tc.secret {
				t.Error("readable credential changed")
			}
			if readTestFile(t, store) != before {
				t.Fatal("credential lookup changed the native store")
			}
		})
	}
}

func TestZcodeRuntimeRequestReportsLostLogin(t *testing.T) {
	for _, tc := range []struct {
		name, credential, message string
		standalone                bool
	}{
		{name: "protected", credential: "enc:v2:os:synthetic-protected-key", message: "ZCODE_LOGIN_REQUIRED: 登录已失效，重新执行时会自动打开登录页"},
		{name: "missing", message: "ZCODE_LOGIN_REQUIRED: 登录已失效，重新执行时会自动打开登录页"},
		{name: "missing in the standalone program", standalone: true, message: "ZCODE_LOGIN_REQUIRED: 登录已失效，请运行 zcode login 重新登录"},
		{name: "readable", credential: "fixture-key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account := zcodeTestAccountClient(t, t.TempDir())
			store := account.environment[zcodeCredentialHelperEnv]
			values := map[string]string{"account-provider:p1:identity": "fixture", "account-provider:coding-plan:p1:account:fixture:api-key": "fixture-key"}
			if err := writeAtomicJSON(store, values); err != nil {
				t.Fatal(err)
			}
			send := map[string]any{"sessionId": "fixture-session", "inputId": "fixture-input", "content": "fixture-prompt"}
			auth := map[string]any{"requestId": "auth-request", "sessionId": "fixture-session", "turnId": "fixture-turn", "providerId": "p1", "accountAccess": map[string]any{"accountType": "zhipu", "mode": "coding-plan"}}
			response := map[string]any{"id": "native-1", "result": map[string]any{"sessionId": "fixture-session", "accepted": true}}
			if tc.message != "" {
				response = map[string]any{"id": "native-1", "error": map[string]any{"code": -32031, "message": tc.message}}
			}
			peer, trace := startPeer(t, peerScript{Steps: []peerStep{
				{On: `"method":"session/send"`, Params: send, Send: mustCanonical(t, map[string]any{"id": "auth-request", "method": zcodeRuntimeHeadersMethod, "params": auth})},
				{On: `"id":"auth-request"`, Send: mustCanonical(t, response)},
			}})
			client, err := newZcodeClient(map[string]any{"executable": peer}, t.TempDir(), account.directory, account.environment)
			if err != nil {
				t.Fatal(err)
			}
			defer client.client.close()
			client.executable, client.signsIn = account.executable, !tc.standalone
			// Seed the original account cache before its saved credential changes.
			if secret, err := client.requestAuth("p1", "zhipu", "coding-plan"); err != nil || secret != "fixture-key" {
				t.Fatal("original credential was unavailable", err)
			}
			values["account-provider:coding-plan:p1:account:fixture:api-key"] = tc.credential
			if err := writeAtomicJSON(store, values); err != nil {
				t.Fatal(err)
			}
			changed := time.Now().Add(time.Second)
			if err := os.Chtimes(store, changed, changed); err != nil {
				t.Fatal(err)
			}
			result, err := client.request("session/send", send)
			if tc.message == "" {
				if err != nil || jsondoc.Get(result, "accepted") != true {
					t.Fatal("native successful acknowledgement was lost", result, err)
				}
			} else {
				var blocked *blockedError
				if !errors.As(err, &blocked) || !blocked.host || !strings.Contains(err.Error(), tc.message) || !strings.Contains(err.Error(), "-32031") {
					t.Fatal("original native authorization error was lost", err)
				}
			}
			if err := client.client.close(); err != nil {
				t.Fatal(err)
			}
			frames := strings.Split(strings.TrimSpace(readTestFile(t, trace)), "\n")
			if len(frames) != 2 {
				t.Fatalf("native request/reply count = %d, want 2", len(frames))
			}
			reply := decodeTestJSON(t, frames[1])
			want := map[string]any{"headersApplied": true, "requestAuth": map[string]any{"apiKey": "fixture-key"}}
			if tc.message != "" {
				message := jsondoc.Text(jsondoc.Get(jsondoc.Get(reply, "result"), "errorMessage"))
				if !strings.HasPrefix(message, tc.message) {
					t.Fatalf("lost login = %q", message)
				}
				want = map[string]any{"headersApplied": false, "errorMessage": message}
			}
			if jsondoc.Get(reply, "id") != "auth-request" || mustCanonical(t, jsondoc.Get(reply, "result")) != mustCanonical(t, want) {
				t.Fatal("native response changed identity or authorization")
			}
			if tc.name == "protected" {
				for _, name := range []string{trace, filepath.Join(account.directory, "protocol.jsonl"), filepath.Join(account.directory, "native-events.jsonl"), filepath.Join(account.directory, "host.stderr")} {
					if strings.Contains(readTestFile(t, name), tc.credential) {
						t.Fatal("protected value escaped into RPC or evidence")
					}
				}
				if secret, _, err := zcodeCredential(account.directory, account.executable, "p1", "zhipu", account.environment); secret != "" || err != nil {
					t.Fatal("recreated credential reader changed the authorization result", err)
				}
			}
		})
	}
}

// The user's ZCode selects p1's individual plan, whose login the system
// protects, and the user abandons the login this program offers.
func TestZcodeMissingAccountLoginKeepsOtherProviders(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	open := openNativeLoginPage
	t.Cleanup(func() { openNativeLoginPage = open })
	openNativeLoginPage = func(string, string) error { return errors.New("no page expected") }
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not available")
	}
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	packageRoot := nativeTestPackage(t)
	for _, tc := range []struct {
		name, available, wanted string
		account                 bool
		blocked                 bool
	}{
		{name: "protected-only", blocked: true},
		{name: "personal-provider", available: "p3"},
		{name: "available-account", available: "p2", account: true},
		{name: "explicit-protected-account", available: "p2", wanted: "p1", account: true, blocked: true},
		{name: "explicit-available-account", available: "p2", wanted: "p2", account: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			directory, workspace := t.TempDir(), resolveNativePath(t.TempDir())
			client := zcodeTestAccountClient(t, t.TempDir())
			store := client.environment[zcodeCredentialHelperEnv]
			values := map[string]string{"account-provider:p1:identity": "enc:v2:os:synthetic-protected-value"}
			if tc.account {
				values["account-provider:p2:identity"] = "fixture"
				values["account-provider:coding-plan:p2:account:fixture:api-key"] = "fixture-key"
			}
			if err := writeAtomicJSON(store, values); err != nil {
				t.Fatal(err)
			}
			plan := map[string]any{"providerFamilyDomain": "zhipu", "providerFamilyConnectionSelections": map[string]any{"zhipu": map[string]any{"kind": zcodeLoginPlan}}}
			if err := writeAtomicJSON(filepath.Join(client.hostData, ".zcode", "v2", zcodeSettingFile), plan); err != nil {
				t.Fatal(err)
			}
			catalogue := zcodeTestCatalogue(t, "7")
			rules := strings.Replace(readTestFile(t, catalogue), `"coding-plan"`, `"`+zcodeLoginPlan+`"`, 1)
			if err := os.WriteFile(catalogue, []byte(rules), 0o600); err != nil {
				t.Fatal(err)
			}
			ref := map[string]any{"providerId": tc.available, "modelId": "fixture-model"}
			model := map[string]any{"current": nil, "available": []any{}}
			if tc.available != "" {
				model = map[string]any{"current": ref, "available": []any{map[string]any{"ref": ref, "name": "Fixture model"}}}
			}
			steps := []peerStep{{On: `"method":"runtime/capabilities"`, Params: map[string]any{}, Send: `{"id":"@ID@","result":{}}`}}
			if tc.account && !tc.blocked {
				base, err := zcodeBuiltinProviderRevision(catalogue)
				if err != nil {
					t.Fatal(err)
				}
				steps = append(steps, peerStep{On: `"method":"provider/updateAccountConfig"`, Params: map[string]any{
					"revision": "account-config:" + base + ":p2", "basedOnZCodeBuiltinRevision": base,
					"providers": map[string]any{"p2": map[string]any{"access": map[string]any{"type": zcodeAccountAccessType, "entitled": true}}},
					"states":    map[string]any{"p2": map[string]any{"availability": "available", "entitled": true, "current": true}},
				}, Send: `{"id":"@ID@","result":{"status":"received","providerCount":1}}`})
			}
			if !(tc.blocked && tc.wanted != "") {
				snapshot := map[string]any{"protocol": map[string]any{"name": zcodeProtocolName, "version": zcodeProtocolVersion}, "session": map[string]any{"sessionId": "fixture-session"}, "settings": map[string]any{"model": model}}
				steps = append(steps,
					peerStep{On: `"method":"session/create"`, Params: map[string]any{"workspace": map[string]any{"workspacePath": workspace, "workspaceKey": workspace}, "persistence": "immediate", "titleGenerationEnabled": false}, Send: `{"id":"@ID@","result":` + mustCanonical(t, snapshot) + `}`},
					peerStep{On: `"method":"session/close"`, Params: map[string]any{"sessionId": "fixture-session"}, Send: `{"id":"@ID@","result":{}}`})
			}
			peer, trace := startPeer(t, peerScript{Workspace: workspace, Args: []string{"--cwd", workspace, "app-server"}, Steps: steps})
			bridge := filepath.Join(directory, "app-server.cjs")
			body := `if (process.argv[2] === 'login') process.exit(1);
const { spawn } = require('node:child_process');
const child = spawn(` + mustCanonical(t, binary) + `, ['-test.run=^TestScriptedPeer$', '--', ...process.argv.slice(2)], {
  stdio: 'inherit',
  env: { ...process.env, FORMAL_GATES_NATIVE_PEER_SCRIPT: ` + mustCanonical(t, filepath.Join(filepath.Dir(peer), "peer.json")) + ` },
});
child.on('exit', code => process.exit(code ?? 1));
`
			if err := os.WriteFile(bridge, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			client.environment[zcodeBuiltinCatalogueEnv] = catalogue
			environment := map[string]any{}
			for key, value := range client.environment {
				environment[key] = value
			}
			request := map[string]any{"provider": host.ZCode, "package_root": packageRoot, "binding": map[string]any{"launch": map[string]any{"executable": node, "script": bridge}, "cataloguePinned": true, "environment": environment}, "workspace": workspace, "read_only": true, "selection_options": tc.wanted == ""}
			if tc.wanted != "" {
				request["model"] = mustCanonical(t, map[string]any{"providerId": tc.wanted, "modelId": "fixture-model"})
			}
			if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
				t.Fatal(err)
			}
			result, err := executeNative(registeredNativeImplementation(t, host.ZCode), request, directory, true, ExecutionServices{})
			if tc.blocked {
				var blocked *blockedError
				if !errors.As(err, &blocked) || blocked.host || err.Error() != "ZCode 没有登录：授权没有完成，已取消或失败" {
					t.Fatalf("missing login was not reported: %v", err)
				}
			} else {
				if err != nil {
					t.Fatal(err, readTestFile(t, filepath.Join(directory, "host.stderr")))
				}
				if tc.wanted == "" {
					catalogue := result["selection_options"].(host.SelectionCatalogue)
					if len(catalogue.Models) != 1 || catalogue.Models[0].Value != mustCanonical(t, ref) {
						t.Fatal("native available provider changed", catalogue)
					}
				} else if jsondoc.Get(jsondoc.Get(result, "selection"), "model") != request["model"] {
					t.Fatal("explicit provider changed", result)
				}
			}
			if tc.blocked && tc.wanted != "" {
				if _, err := os.Stat(trace); !os.IsNotExist(err) {
					t.Fatal("an account without a login started a session", err)
				}
				return
			}
			frames := readTestFile(t, trace)
			if strings.Contains(frames, "enc:v2:") || strings.Contains(frames, "fixture-key") || strings.Contains(frames, `"method":"session/send"`) {
				t.Fatal("catalogue probe submitted a credential or user turn")
			}
			if tc.account && !tc.blocked {
				overlay, err := readJSONFile(filepath.Join(directory, "account-provider.json"))
				if err != nil || mustCanonical(t, jsondoc.Get(overlay, "providers")) != `["p2"]` || jsondoc.Get(overlay, "current") != "p2" {
					t.Fatal("available account overlay changed", overlay, err)
				}
			}
		})
	}
}
