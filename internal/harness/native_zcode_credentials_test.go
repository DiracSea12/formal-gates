package harness

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/jsondoc"
	"formal-gates/internal/settings"
)

// zcodeTestEncrypt seals a value with the host's local cipher (see
// zcode_credential.mjs) under the given secret.
func zcodeTestEncrypt(t *testing.T, secret, value string) string {
	t.Helper()
	key := sha256.Sum256([]byte(secret))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		t.Fatal(err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, aead.NonceSize())
	sealed := aead.Seal(nil, nonce, []byte(value), nil)
	tag, body := sealed[len(sealed)-aead.Overhead():], sealed[:len(sealed)-aead.Overhead()]
	encode := base64.RawURLEncoding.EncodeToString
	return "enc:v1:" + encode(nonce) + "." + encode(tag) + "." + encode(body)
}

// zcodeTestEncryptEnvironment seals a value the way the host does under a key a
// launcher supplies in ZCODE_CREDENTIAL_SECRET.
func zcodeTestEncryptEnvironment(t *testing.T, secret, value string) string {
	t.Helper()
	key := sha256.Sum256([]byte(secret))
	id := sha256.Sum256(key[:])
	return "enc:v2:env:" + hex.EncodeToString(id[:])[:24] + ":" + strings.TrimPrefix(zcodeTestEncrypt(t, secret, value), "enc:v1:")
}

func zcodeTestFallbackSecret(t *testing.T, node, home string) string {
	t.Helper()
	command := exec.Command(node, "-p", `JSON.stringify([process.platform, require('node:os').userInfo().username])`)
	body, err := command.Output()
	if err != nil {
		t.Fatal(err)
	}
	var identity []string
	if err := json.Unmarshal(body, &identity); err != nil || len(identity) != 2 {
		t.Fatal("native credential identity", string(body), err)
	}
	return strings.Join([]string{"zcode-credential-fallback", identity[0], home, identity[1]}, ":")
}

func TestZcodeCredentialsKeepBoundEnvironmentAndActiveAccount(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not available")
	}
	original, err := os.ReadFile(zcodeCredentialHelper)
	if err != nil {
		t.Fatal(err)
	}
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := nativeTestPackage(t)
	target := filepath.Join(root, "internal", "harness", zcodeCredentialHelper)
	if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, original, 0600); err != nil {
		t.Fatal(err)
	}
	engineHome, nativeHome := t.TempDir(), t.TempDir()
	t.Setenv("HOME", engineHome)
	t.Setenv("USERPROFILE", engineHome)
	t.Setenv("ZCODE_CREDENTIAL_SECRET", "")
	t.Setenv(zcodeCredentialHelperEnv, "")
	fallbackSecret := zcodeTestFallbackSecret(t, node, nativeHome)
	encrypt := func(secret, value string) string { return zcodeTestEncrypt(t, secret, value) }
	store := filepath.Join(nativeHome, ".zcode", "v2", zcodeCredentialsFile)
	if err := os.MkdirAll(filepath.Dir(store), 0755); err != nil {
		t.Fatal(err)
	}
	for _, configuredSecret := range []string{"", "bound-fixture-secret"} {
		secret := configuredSecret
		if secret == "" {
			secret = fallbackSecret
		}
		value := map[string]string{
			"account-provider:p1:identity":                            encrypt(secret, "fixture"),
			"account-provider:p2:identity":                            encrypt(secret, "fixture"),
			"account-provider:coding-plan:p1:account:fixture:api-key": encrypt(secret, "local-native-credential"),
			"account-provider:coding-plan:p2:account:fixture:api-key": encrypt(secret, "other-native-credential"),
		}
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(store, raw, 0600); err != nil {
			t.Fatal(err)
		}
		unbound := map[string]string{"ZCODE_DATA_BASE_DIR": nativeHome, zcodeCredentialHelperEnv: store}
		if secret, _, _ := zcodeCredential(zcodeTestCredentialHelper(t), node, "p1", "", unbound); secret != "" {
			t.Fatal("parent environment silently decrypted another native environment")
		}
		environment := map[string]string{"HOME": nativeHome, "USERPROFILE": nativeHome, "ZCODE_DATA_BASE_DIR": nativeHome, "ZCODE_CREDENTIAL_SECRET": configuredSecret, zcodeCredentialHelperEnv: store}
		directory := t.TempDir()
		if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), map[string]any{"package_root": root}); err != nil {
			t.Fatal(err)
		}
		client := &zcodeClient{executable: node, hostData: nativeHome, environment: environment, directory: directory}
		for _, name := range []string{"protocol.jsonl", "host.stderr", "interaction-status.json", "native-events.jsonl"} {
			if err := os.WriteFile(filepath.Join(directory, name), nil, 0600); err != nil {
				t.Fatal(err)
			}
		}
		for provider, wanted := range map[string]string{"p1": "local-native-credential", "p2": "other-native-credential"} {
			reply, err := client.respond(zcodeRuntimeHeadersMethod, map[string]any{"providerId": provider})
			if err != nil {
				t.Fatal(err)
			}
			result := jsondoc.Get(reply.payload, "result")
			if reply.status != "provider-runtime-headers-applied" || jsondoc.Get(jsondoc.Get(result, "requestAuth"), "apiKey") != wanted {
				t.Fatal("bound environment or selected account was lost")
			}
		}
		reopened := &zcodeClient{executable: node, hostData: nativeHome, environment: environment, directory: directory}
		reply, err := reopened.respond(zcodeRuntimeHeadersMethod, map[string]any{"providerId": "p1"})
		if err != nil || jsondoc.Get(jsondoc.Get(jsondoc.Get(reply.payload, "result"), "requestAuth"), "apiKey") != "local-native-credential" {
			t.Fatal("recreated client changed its native environment")
		}
		value["account-provider:p1:identity"] = encrypt(secret, "new@example.test")
		value["account-provider:coding-plan:p1:account:new%40example.test:api-key"] = encrypt(secret, "current-native-credential")
		raw, err = json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(store, raw, 0600); err != nil {
			t.Fatal(err)
		}
		reply, err = reopened.respond(zcodeRuntimeHeadersMethod, map[string]any{"providerId": "p1"})
		if err != nil || jsondoc.Get(jsondoc.Get(jsondoc.Get(reply.payload, "result"), "requestAuth"), "apiKey") != "current-native-credential" {
			t.Fatal("native account switch reused a historical credential", err)
		}
		delete(value, "account-provider:p1:identity")
		delete(value, "account-provider:coding-plan:p1:account:new%40example.test:api-key")
		raw, err = json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(store, raw, 0600); err != nil {
			t.Fatal(err)
		}
		reply, err = reopened.respond(zcodeRuntimeHeadersMethod, map[string]any{"providerId": "p1"})
		if err != nil || reply.status != "provider-runtime-headers-unavailable" {
			t.Fatal("native logout reused a historical credential", err)
		}
		reply, err = client.respond(zcodeRuntimeHeadersMethod, map[string]any{"providerId": "unprovisioned"})
		if err != nil || reply.status != "provider-runtime-headers-unavailable" {
			t.Fatal("missing native account was fabricated")
		}
		for _, name := range []string{"protocol.jsonl", "host.stderr", "interaction-status.json", "native-events.jsonl"} {
			body, err := os.ReadFile(filepath.Join(directory, name))
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(body), "native-credential") {
				t.Fatal("account material leaked into evidence", name)
			}
		}
		if os.Getenv("HOME") != engineHome || os.Getenv("USERPROFILE") != engineHome {
			t.Fatal("native binding changed parent process environment")
		}
	}
}

func TestZcodeConfiguredExecutableOwnsCredentialHelper(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not available")
	}
	node = resolveNativePath(node)
	original, err := os.ReadFile(zcodeCredentialHelper)
	if err != nil {
		t.Fatal(err)
	}
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := nativeTestPackage(t)
	helper := filepath.Join(root, "internal", "harness", zcodeCredentialHelper)
	if err := os.MkdirAll(filepath.Dir(helper), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(helper, original, 0600); err != nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), map[string]any{"package_root": root}); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(directory, "zcode.cjs")
	if err := os.WriteFile(script, []byte("process.stdin.resume(); process.stdin.on('end', () => process.exit(0));\n"), 0600); err != nil {
		t.Fatal(err)
	}
	store := filepath.Join(directory, "credentials.json")
	if err := os.WriteFile(store, []byte(`{"account-provider:provider:identity":"fixture","account-provider:coding-plan:provider:account:fixture:api-key":"offline-dummy"}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(zcodeCredentialHelperEnv, store)
	t.Setenv("PATH", t.TempDir())
	native := map[string]string{"zcodeExecutable": node, "zcodeScript": script}
	if err := zcodePaths.resolve(native, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	binding, err := zcodePaths.binding(settings.Values{Native: native})
	if err != nil {
		t.Fatal(err)
	}
	client, err := newZcodeClient(jsondoc.Object(binding["launch"]), directory, directory, zcodeLaunchEnvironment(binding))
	if err != nil {
		t.Fatal(err)
	}
	defer client.client.close()
	otherStore := filepath.Join(t.TempDir(), "credentials.json")
	if err := os.WriteFile(otherStore, []byte(`{"account-provider:provider:identity":"fixture","account-provider:coding-plan:provider:account:fixture:api-key":"other-dummy"}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(zcodeCredentialHelperEnv, otherStore)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZCODE_DATA_BASE_DIR", t.TempDir())
	for range 2 {
		reply, err := client.respond(zcodeRuntimeHeadersMethod, map[string]any{"providerId": "provider"})
		if err != nil || reply.status != "provider-runtime-headers-applied" || jsondoc.Get(jsondoc.Get(jsondoc.Get(reply.payload, "result"), "requestAuth"), "apiKey") != "offline-dummy" {
			t.Fatal("configured executable or provider lost in credential helper", err, reply)
		}
		t.Log("PATH has no node; original configured launch and credential helper both succeeded")
	}
}

func TestZcodePathFreezeKeepsIndependentPathsAndFreshProofs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture requires Unix")
	}
	type paths struct{ home, data, executable, script, catalogue, credentials, marker string }
	makePaths := func() paths {
		t.Helper()
		root := resolveNativePath(t.TempDir())
		p := paths{home: filepath.Join(root, "home"), data: filepath.Join(root, "data"), executable: filepath.Join(root, "bin", "node"), credentials: filepath.Join(root, "account", "credentials.json"), marker: filepath.Join(root, "executed")}
		p.script = filepath.Join(p.home, "app", "glm", "zcode.cjs")
		p.catalogue = filepath.Join(p.home, "app", "config", "provider", "zcode-builtin.json")
		for _, path := range []string{p.executable, p.script, p.catalogue, p.credentials} {
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			body := "not a protocol or credentials document"
			if path == p.executable {
				body = "#!/bin/sh\nprintf executed > '" + p.marker + "'\nexit 91\n"
			}
			if err := os.WriteFile(path, []byte(body), 0700); err != nil {
				t.Fatal(err)
			}
		}
		return p
	}
	a, b := makePaths(), makePaths()
	setPaths := func(p paths) {
		t.Helper()
		t.Setenv("HOME", p.home)
		t.Setenv("USERPROFILE", p.home)
		t.Setenv("PATH", filepath.Dir(p.executable))
		t.Setenv("FORMAL_GATES_ZCODE_SCRIPT", "~/app/glm/zcode.cjs")
		t.Setenv("ZCODE_DATA_BASE_DIR", p.data)
		t.Setenv(zcodeCredentialHelperEnv, p.credentials)
	}
	setPaths(a)
	frozen := settings.Effective{Values: settings.Values{Model: "exact-native-model", ReasoningEffort: "high", Capacity: 3, QACapacity: 2, Native: map[string]string{"zcodeExecutable": "node"}}, Sources: map[string]string{"zcodeExecutable": "default", "zcodeScript": "default", "zcodeHome": "default"}, Files: []string{"original-settings.json"}}
	if err := zcodePaths.resolve(frozen.Values.Native, frozen.Sources); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"zcodeExecutable": a.executable, "zcodeScript": a.script, "zcodeHome": a.home, "zcodeDataBaseDir": a.data, "zcodeBuiltinCatalogue": a.catalogue, "zcodePersonalConfig": filepath.Join(a.data, ".zcode", "v2", zcodePersonalConfig), "zcodeCredentialStore": a.credentials, "zcodeCataloguePinned": "true"}
	if !reflect.DeepEqual(frozen.Values.Native, want) {
		t.Fatalf("actual resolved paths = %v, want %v", frozen.Values.Native, want)
	}
	wantSources := map[string]string{"zcodeExecutable": "PATH", "zcodeScript": "FORMAL_GATES_ZCODE_SCRIPT", "zcodeHome": "HOME", "zcodeDataBaseDir": "ZCODE_DATA_BASE_DIR", "zcodeBuiltinCatalogue": "zcodeScript", "zcodePersonalConfig": "zcodeDataBaseDir", "zcodeCredentialStore": zcodeCredentialHelperEnv, "zcodeCataloguePinned": "zcodeScript"}
	if !reflect.DeepEqual(frozen.Sources, wantSources) {
		t.Fatalf("resolved sources = %v, want %v", frozen.Sources, wantSources)
	}
	body, err := json.Marshal(frozen)
	if err != nil {
		t.Fatal(err)
	}
	var reopened settings.Effective
	if err := json.Unmarshal(body, &reopened); err != nil || !reflect.DeepEqual(reopened, frozen) {
		t.Fatalf("actual settings JSON readback differs: %s %v", body, err)
	}
	setPaths(b)
	// Host discovery candidates can change while the pinned catalogue remains fixed.
	candidate := filepath.Join(filepath.Dir(a.script), "provider", "zcode-builtin.json")
	if err := os.MkdirAll(filepath.Dir(candidate), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(candidate, []byte("host candidate"), 0600); err != nil {
		t.Fatal(err)
	}
	var original map[string]any
	for range 2 {
		binding, err := zcodePaths.binding(reopened.Values)
		if err != nil {
			t.Fatal(err)
		}
		if err := registeredNativeImplementation(t, "zcode").validateBinding(binding); err != nil {
			t.Fatal(err)
		}
		if jsondoc.Get(jsondoc.Get(binding, "launch"), "executable") != a.executable || jsondoc.Get(jsondoc.Get(binding, "launch"), "script") != a.script {
			t.Fatal("invocation selected current parent paths", binding)
		}
		env := zcodeLaunchEnvironment(binding)
		if env["HOME"] != a.home || env["ZCODE_DATA_BASE_DIR"] != a.data || env[zcodeCredentialHelperEnv] != a.credentials || env[zcodeBuiltinCatalogueEnv] != a.catalogue || env[zcodePersonalConfigEnv] != want["zcodePersonalConfig"] {
			t.Fatal("invocation environment changed frozen independent paths", env)
		}
		for _, path := range []string{a.executable, a.script} {
			proof, err := fileProofOf(path)
			if err != nil || !jsondoc.ValuesEqual(jsondoc.Get(jsondoc.Get(binding, "files"), path), proof) {
				t.Fatal("invocation file proof differs from actual selected file", path, err)
			}
		}
		original = binding
	}
	if err := os.WriteFile(a.script, []byte("changed script"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := registeredNativeImplementation(t, "zcode").validateBinding(original); err == nil {
		t.Fatal("original invocation proof accepted a changed script")
	}
	current, err := zcodePaths.binding(reopened.Values)
	if err != nil || jsondoc.ValuesEqual(current["files"], original["files"]) {
		t.Fatal("new invocation reused old file proof", err)
	}
	fresh, sources := loadedNativeValues(t).Native, map[string]string{}
	if err := zcodePaths.resolve(fresh, sources); err != nil || fresh["zcodeExecutable"] != b.executable || fresh["zcodeHome"] != b.home || fresh["zcodeDataBaseDir"] != b.data || fresh["zcodeCredentialStore"] != b.credentials || fresh["zcodeBuiltinCatalogue"] != b.catalogue {
		t.Fatal("new start did not resolve independent B input", fresh, err)
	}
	if os.Getenv("HOME") != b.home || os.Getenv(zcodeCredentialHelperEnv) != b.credentials {
		t.Fatal("binding mutated parent environment")
	}
	for _, marker := range []string{a.marker, b.marker} {
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatal("path mapping or binding executed the native fixture", marker, err)
		}
	}
	if _, err := zcodePaths.binding(settings.Values{Native: map[string]string{"zcodeExecutable": a.executable, "zcodeScript": a.script, "zcodeHome": a.home}}); err == nil {
		t.Fatal("missing frozen payload triggered discovery")
	}
}

func TestZcodePathFreezePreservesExplicitHomeAndHostCatalogueResolution(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not available")
	}
	parent, explicit, data := resolveNativePath(t.TempDir()), resolveNativePath(t.TempDir()), resolveNativePath(t.TempDir())
	script := filepath.Join(parent, "glm", "zcode.cjs")
	if err := os.MkdirAll(filepath.Dir(script), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(script, []byte("not executable code"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", parent)
	t.Setenv("USERPROFILE", parent)
	t.Setenv("ZCODE_DATA_BASE_DIR", data)
	t.Setenv("FORMAL_GATES_ZCODE_SCRIPT", "/missing/env-script")
	t.Setenv(zcodeCredentialHelperEnv, "")
	t.Setenv(zcodeBuiltinCatalogueEnv, "")
	t.Setenv(zcodePersonalConfigEnv, "")
	for _, home := range []string{"", explicit} {
		name := "inherited-home"
		if home != "" {
			name = "explicit-home"
		}
		t.Run(name, func(t *testing.T) {
			native := map[string]string{"zcodeExecutable": node, "zcodeScript": script, "zcodeHome": home}
			sources := map[string]string{"zcodeExecutable": "settings.json", "zcodeScript": "settings.json"}
			if home != "" {
				sources["zcodeHome"] = "settings.json"
			}
			if err := zcodePaths.resolve(native, sources); err != nil {
				t.Fatal(err)
			}
			wantHome, wantData := parent, data
			if home != "" {
				wantHome, wantData = explicit, explicit
			}
			if native["zcodeScript"] != script || native["zcodeHome"] != wantHome || native["zcodeDataBaseDir"] != wantData || native["zcodeCredentialStore"] != filepath.Join(wantData, ".zcode", "v2", zcodeCredentialsFile) {
				t.Fatal("original explicit home/script precedence changed", native)
			}
			if sources["zcodeExecutable"] != "settings.json" || sources["zcodeScript"] != "settings.json" || home != "" && sources["zcodeHome"] != "settings.json" {
				t.Fatal("explicit settings source was discarded", sources)
			}
			for _, name := range []string{"zcodeBuiltinCatalogue", "zcodePersonalConfig"} {
				value, exists := native[name]
				if !exists || value != "" || sources[name] != "host resolves catalogue" {
					t.Fatal("no catalogue was represented as an adopted file", name, native, sources)
				}
			}
			binding, err := zcodePaths.binding(settings.Values{Native: native})
			if err != nil || zcodePinnedCatalogue(binding) != "" {
				t.Fatal("host catalogue resolution became a launcher pin", err, binding)
			}
			missing := map[string]string{"zcodeExecutable": node, "zcodeScript": "/missing/script"}
			if err := zcodePaths.resolve(missing, map[string]string{}); err == nil {
				t.Fatal("unavailable selected script was frozen")
			}
		})
	}
}

func TestZcodePathFreezeKeepsInheritedCatalogueValues(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not available")
	}
	root := resolveNativePath(t.TempDir())
	script := filepath.Join(root, "glm", "zcode.cjs")
	if err := os.MkdirAll(filepath.Dir(script), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(script, []byte("not a protocol script"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	for _, pair := range [][2]string{{" relative-catalogue.json ", " relative-personal.json "}, {"", "relative-personal.json"}, {"relative-catalogue.json", ""}, {"", ""}} {
		t.Setenv(zcodeBuiltinCatalogueEnv, pair[0])
		t.Setenv(zcodePersonalConfigEnv, pair[1])
		native, sources := map[string]string{"zcodeExecutable": node, "zcodeScript": script}, map[string]string{}
		if err := zcodePaths.resolve(native, sources); err != nil {
			t.Fatal(err)
		}
		wantBuiltin, wantPersonal := strings.TrimSpace(pair[0]), strings.TrimSpace(pair[1])
		if native["zcodeBuiltinCatalogue"] != wantBuiltin || native["zcodePersonalConfig"] != wantPersonal {
			t.Fatal("inherited catalogue values changed host trim/relative path semantics", native)
		}
		t.Setenv(zcodeBuiltinCatalogueEnv, "other-catalogue.json")
		t.Setenv(zcodePersonalConfigEnv, "other-personal.json")
		if err := zcodePaths.resolve(native, sources); err != nil {
			t.Fatal(err)
		}
		binding, err := zcodePaths.binding(settings.Values{Native: native})
		if err != nil {
			t.Fatal(err)
		}
		environment := zcodeLaunchEnvironment(binding)
		if environment[zcodeBuiltinCatalogueEnv] != wantBuiltin || environment[zcodePersonalConfigEnv] != wantPersonal || zcodePinnedCatalogue(binding) != "" {
			t.Fatal("invocation inherited different catalogue paths", environment)
		}
		// Each variable remains independent: a one-sided original setting is
		// left for the host's own protocol validation rather than completed here.
		if wantBuiltin != "" && sources["zcodeBuiltinCatalogue"] != zcodeBuiltinCatalogueEnv || wantPersonal != "" && sources["zcodePersonalConfig"] != zcodePersonalConfigEnv {
			t.Fatal("inherited catalogue source was lost", sources)
		}
	}
	// An incomplete native pair uses the launcher's fallback pair.
	fallback := filepath.Join(root, "config", "provider", "zcode-builtin.json")
	if err := os.MkdirAll(filepath.Dir(fallback), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fallback, []byte("not a catalogue document"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, pair := range [][2]string{{"inherited-catalogue.json", ""}, {"", "inherited-personal.json"}, {"", ""}} {
		t.Setenv(zcodeBuiltinCatalogueEnv, pair[0])
		t.Setenv(zcodePersonalConfigEnv, pair[1])
		native, sources := map[string]string{"zcodeExecutable": node, "zcodeScript": script}, map[string]string{}
		if err := zcodePaths.resolve(native, sources); err != nil || native["zcodeBuiltinCatalogue"] != fallback || native["zcodePersonalConfig"] != filepath.Join(root, ".zcode", "v2", zcodePersonalConfig) || sources["zcodeBuiltinCatalogue"] != "zcodeScript" || sources["zcodePersonalConfig"] != "zcodeDataBaseDir" || native["zcodeCataloguePinned"] != "true" {
			t.Fatal("incomplete native pair did not use launcher fallback", native, sources, err)
		}
	}
}

func TestZcodePathFreezeKeepsNativeProviderPairOverBundledSeed(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not available")
	}
	root := resolveNativePath(t.TempDir())
	script := filepath.Join(root, "glm", "zcode.cjs")
	seed := filepath.Join(root, "config", "provider", "zcode-builtin.json")
	for _, path := range []string{script, seed} {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("{}"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	active := filepath.Join(root, "native-runtime", "zcode-builtin.json")
	personal := filepath.Join(root, "native-personal.json")
	t.Setenv(zcodeBuiltinCatalogueEnv, " "+active+" ")
	t.Setenv(zcodePersonalConfigEnv, " "+personal+" ")
	native, sources := map[string]string{"zcodeExecutable": node, "zcodeScript": script}, map[string]string{}
	if err := zcodePaths.resolve(native, sources); err != nil {
		t.Fatal(err)
	}
	if native["zcodeBuiltinCatalogue"] != active || native["zcodePersonalConfig"] != personal {
		t.Fatalf("native provider pair replaced by bundled seed: %v", native)
	}
	binding, err := zcodePaths.binding(settings.Values{Native: native})
	if err != nil {
		t.Fatal(err)
	}
	environment := zcodeLaunchEnvironment(binding)
	if environment[zcodeBuiltinCatalogueEnv] != active || environment[zcodePersonalConfigEnv] != personal || zcodePinnedCatalogue(binding) != active {
		t.Fatalf("native provider pair lost at launch: %v", binding)
	}
	if sources["zcodeBuiltinCatalogue"] != zcodeBuiltinCatalogueEnv || sources["zcodePersonalConfig"] != zcodePersonalConfigEnv {
		t.Fatalf("native provider pair sources changed: %v", sources)
	}
	t.Setenv(zcodeBuiltinCatalogueEnv, "other-catalogue.json")
	t.Setenv(zcodePersonalConfigEnv, "other-personal.json")
	if err := zcodePaths.resolve(native, sources); err != nil || native["zcodeBuiltinCatalogue"] != active || native["zcodePersonalConfig"] != personal || native["zcodeCataloguePinned"] != "true" {
		t.Fatalf("frozen provider pair followed ambient paths: %v %v", native, err)
	}
}

func TestZcodeLaunchPrefersConfiguredThenStandaloneThenDesktop(t *testing.T) {
	t.Setenv("PATHEXT", ".EXE")
	cliDir := resolveNativePath(t.TempDir())
	desktopDir := resolveNativePath(t.TempDir())
	cliName, desktopName, resources := "zcode", "zcode", "resources"
	switch runtime.GOOS {
	case "windows":
		cliName, desktopName = "zcode.exe", "ZCode.exe"
	case "darwin":
		desktopName, resources = "ZCode", filepath.Join("..", "Resources")
		desktopDir = filepath.Join(desktopDir, "ZCode.app", "Contents", "MacOS")
	}
	cli := filepath.Join(cliDir, cliName)
	desktop := filepath.Join(desktopDir, desktopName)
	bundle := filepath.Join(desktopDir, resources, "glm", "zcode.cjs")
	for _, file := range []string{cli, desktop, bundle} {
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte("route fixture"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	tests := []struct {
		name        string
		path        []string
		executable  string
		registered  bool
		wantDesktop bool
		wantSource  string
		wantMissing bool
	}{
		{name: "standalone only", path: []string{cliDir}, executable: "node", wantSource: "PATH"},
		{name: "configured standalone off PATH", path: []string{t.TempDir()}, executable: cli, wantSource: "configured"},
		{name: "missing configured standalone with ambient CLI", path: []string{cliDir}, executable: filepath.Join(cliDir, "missing-"+cliName), wantMissing: true},
		{name: "registered desktop off PATH", path: []string{cliDir}, registered: true, wantSource: "PATH"},
		{name: "registered desktop only", path: []string{t.TempDir()}, registered: true, wantDesktop: true},
		{name: "desktop only", path: []string{desktopDir}, wantDesktop: true},
		{name: "desktop before standalone", path: []string{desktopDir, cliDir}, wantSource: "PATH"},
		{name: "desktop after standalone", path: []string{cliDir, desktopDir}, wantSource: "PATH"},
		{name: "configured standalone with desktop", path: []string{desktopDir}, registered: true, executable: cli, wantSource: "configured"},
		{name: "missing configured standalone with desktop", path: []string{desktopDir}, registered: true, executable: filepath.Join(cliDir, "missing-"+cliName), wantMissing: true},
		{name: "configured desktop off PATH", path: []string{cliDir}, executable: desktop, wantDesktop: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PATH", strings.Join(tc.path, string(os.PathListSeparator)))
			path, script, source, err := zcodeLaunchPath(tc.executable, func() string {
				if tc.registered {
					return desktop
				}
				return ""
			})
			switch {
			case tc.wantDesktop:
				if err != nil || !vcs.SamePath(path, desktop) || !vcs.SamePath(script, bundle) {
					t.Fatalf("desktop selection returned %q, %q, %v, want %q running %q", path, script, err, desktop, bundle)
				}
			case tc.wantMissing:
				if !strings.HasPrefix(blockedText(t, err), "ZCODE_UNAVAILABLE:") || path != "" || script != "" || source != "" {
					t.Fatalf("missing CLI selection returned %q, %q, %v", path, source, err)
				}
			default:
				if err != nil || resolveNativePath(path) != cli || script != "" || source != tc.wantSource {
					t.Fatalf("standalone selection returned %q, %q, %v, want %q from %s", path, source, err, cli, tc.wantSource)
				}
			}
		})
	}
	t.Run("desktop program runs its bundled script as Node", func(t *testing.T) {
		t.Setenv("PATH", desktopDir)
		t.Setenv("FORMAL_GATES_ZCODE_SCRIPT", "")
		native := map[string]string{"zcodeExecutable": "node"}
		if err := zcodePaths.resolve(native, map[string]string{}); err != nil {
			t.Fatal(err)
		}
		binding, err := zcodePaths.binding(settings.Values{Native: native})
		if err != nil {
			t.Fatal(err)
		}
		launch := jsondoc.Get(binding, "launch")
		if !vcs.SamePath(jsondoc.Text(jsondoc.Get(launch, "executable")), desktop) || !vcs.SamePath(jsondoc.Text(jsondoc.Get(launch, "script")), bundle) ||
			jsondoc.Get(jsondoc.Get(binding, "environment"), "ELECTRON_RUN_AS_NODE") != "1" {
			t.Fatalf("desktop launch = %v", binding)
		}
		t.Setenv("FORMAL_GATES_ZCODE_SCRIPT", filepath.Join(cliDir, "missing.cjs"))
		err = zcodePaths.resolve(map[string]string{"zcodeExecutable": "node"}, map[string]string{})
		if !strings.HasPrefix(blockedText(t, err), "ZCODE_UNAVAILABLE:") {
			t.Fatalf("missing explicit script was replaced by the desktop route: %v", err)
		}
	})
}

func TestZcodeExplicitScriptAndFrozenBindingKeepOriginalLaunch(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not available")
	}
	node = resolveNativePath(node)
	root := resolveNativePath(t.TempDir())
	script := filepath.Join(root, "zcode.cjs")
	if err := os.WriteFile(script, []byte("explicit app-server"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FORMAL_GATES_ZCODE_SCRIPT", script)
	native := loadedNativeValues(t).Native
	native["zcodeExecutable"], native["zcodeHome"] = node, root
	sources := map[string]string{}
	if err := zcodePaths.resolve(native, sources); err != nil {
		t.Fatal(err)
	}
	binding, err := zcodePaths.binding(settings.Values{Native: native})
	if err != nil {
		t.Fatal(err)
	}
	launch := jsondoc.Get(binding, "launch")
	if jsondoc.Get(launch, "executable") != node || jsondoc.Get(launch, "script") != script || sources["zcodeScript"] != "FORMAL_GATES_ZCODE_SCRIPT" {
		t.Fatalf("explicit script launch or source was lost: %v, %v", launch, sources)
	}
	t.Setenv("FORMAL_GATES_ZCODE_SCRIPT", filepath.Join(root, "missing.cjs"))
	t.Setenv("PATH", root)
	if err := zcodePaths.resolve(native, sources); err != nil {
		t.Fatal(err)
	}
	reopened, err := zcodePaths.binding(settings.Values{Native: native})
	if err != nil || !jsondoc.ValuesEqual(reopened, binding) {
		t.Fatalf("frozen binding followed current discovery: %v, %v", reopened, err)
	}
}

func TestZcodeDesktopProjectCredentialsUseExactOAuthScope(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not available")
	}
	helper, err := filepath.Abs(zcodeCredentialHelper)
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	secret := "fixture-desktop-secret"
	versionScript := filepath.Join(home, "native.cjs")
	if err := os.WriteFile(versionScript, []byte(`console.log("zcode 0.17.0")`), 0600); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	var disabled atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/api/biz/v1/organization/org-a/projects/project-a/api_keys/key-a/access_tokens" || r.Header.Get("Authorization") != "Bearer fixture-login" {
			t.Error("native token method, project identity, or OAuth input changed")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || !reflect.DeepEqual(body, map[string]string{"clientType": "zcode", "clientVersion": "0.17.0"}) {
			t.Error("native client identity was lost")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if disabled.Load() {
			json.NewEncoder(w).Encode(map[string]any{"code": 200, "data": map[string]any{"enable": false}})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"code": 200, "data": map[string]any{"enabled": true, "accessToken": "fixture-project-token", "tokenType": "Bearer", "expiresIn": 600, "expiresAt": time.Now().Unix() + 600}})
	}))
	defer server.Close()
	scope, err := json.Marshal([]any{server.URL, "family-a", "account-a", nil, 1, "non-team"})
	if err != nil {
		t.Fatal(err)
	}
	store := map[string]string{
		"oauth:active_provider":                                    zcodeTestEncrypt(t, secret, "family-a"),
		"oauth:family-a:user_info":                                 zcodeTestEncrypt(t, secret, `{"id":"account-a"}`),
		"oauth:family-a:access_token":                              zcodeTestEncrypt(t, secret, "fixture-login"),
		"project-key-location:v1:" + url.PathEscape(string(scope)): zcodeTestEncrypt(t, secret, `{"organizationId":"org-a","projectId":"project-a","apiKeyId":"key-a"}`),
	}
	storeFile := filepath.Join(home, "credentials.json")
	writeStore := func() {
		t.Helper()
		body, err := json.Marshal(store)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(storeFile, body, 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeStore()
	if err := os.WriteFile(filepath.Join(home, "setting.json"), []byte(`{"providerFamilyDomain":"family-a","providerFamilyConnectionSelections":{"family-a":{"kind":"individual-coding-plan"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	query := func(want string, code int) {
		t.Helper()
		before, err := os.ReadFile(storeFile)
		if err != nil {
			t.Fatal(err)
		}
		format, _ := json.Marshal([]string{zcodeAccountKeyPrefix, zcodeAccountKeyInfix, zcodeAccountKeySuffix, zcodeAccountIdentityPrefix, zcodeAccountIdentitySuffix, filepath.Join(filepath.Dir(storeFile), zcodeSettingFile)})
		cmd := exec.Command(node, helper, "provider-a", storeFile, "family-a", versionScript, "individual-coding-plan", string(format))
		cmd.Env = nativeChildEnvironment(map[string]string{"ZCODE_CREDENTIAL_SECRET": secret})
		body, err := cmd.Output()
		got := 0
		if err != nil {
			exit, ok := err.(*exec.ExitError)
			if !ok {
				t.Fatal(err)
			}
			got = exit.ExitCode()
			if strings.Contains(string(exit.Stderr), "fixture-login") || strings.Contains(string(exit.Stderr), "fixture-project-token") {
				t.Fatal("secret leaked to diagnostics")
			}
		}
		var credential struct {
			Secret string `json:"secret"`
		}
		if got == 0 && json.Unmarshal(body, &credential) != nil {
			t.Fatal("invalid credential response")
		}
		if got != code || credential.Secret != want {
			t.Fatalf("credential result: exit=%d bytes=%d, want exit=%d bytes=%d", got, len(body), code, len(want))
		}
		after, err := os.ReadFile(storeFile)
		if err != nil || string(after) != string(before) {
			t.Fatal("credential acquisition changed native account state", err)
		}
	}
	query("fixture-project-token", 0)
	query("fixture-project-token", 0)
	if calls.Load() != 2 {
		t.Fatal("recreated helper did not resolve its own current native token")
	}
	disabled.Store(true)
	query("", 3)
	disabled.Store(false)
	previous := calls.Load()
	store["oauth:family-a:user_info"] = zcodeTestEncrypt(t, secret, `{"id":"account-b"}`)
	writeStore()
	query("", 3)
	store["oauth:active_provider"] = zcodeTestEncrypt(t, secret, "family-b")
	writeStore()
	query("", 3)
	delete(store, "oauth:family-a:access_token")
	writeStore()
	query("", 3)
	if calls.Load() != previous {
		t.Fatal("account switch or logout spent the retained project scope")
	}
}
