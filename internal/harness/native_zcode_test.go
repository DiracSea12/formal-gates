package harness

// ZCode adapter tests with scripted peers: the selection mechanism's
// refusal branches, the account overlay construction, the respond table, the
// error classification, the notification filter, materialize's event
// contract, reconcile eligibility and the routing dispatch. The app-server
// execute sequence over a scripted peer lives in native_zcode_unix_test.go.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"

	"formal-gates/internal/engine/worker"
)

func TestZcodeSelectionProbeWaitsForOptions(t *testing.T) {
	directory, workspace := resolveNativePath(t.TempDir()), resolveNativePath(t.TempDir())
	executable, echo := startPeer(t, peerScript{Workspace: workspace, Steps: []peerStep{
		{On: `"method":"session/create"`, Params: map[string]any{"workspace": map[string]any{"workspacePath": workspace, "workspaceKey": workspace}, "persistence": "immediate", "titleGenerationEnabled": false}, Send: `{"id":"@ID@","result":{"protocol":{"name":"ZCode Protocol","version":1},"session":{"sessionId":"probe-session"},"settings":{"model":{"available":[{"ref":{"providerId":"provider","modelId":"native-model"},"name":"Native model"}]}}}}`},
		{On: `"method":"session/read"`, Params: map[string]any{"sessionId": "probe-session"}, Send: `{"id":"@ID@","result":{"session":{"sessionId":"probe-session"},"settings":{"model":{"available":[]}}}}`},
		{On: `"method":"session/read"`, SleepSecs: 0.01, Send: `{"method":"state.updated","params":{"scope":"session","sessionId":"probe-session","patch":{"model":{"current":{"providerId":"provider","modelId":"native-model"},"available":[{"ref":{"providerId":"provider","modelId":"native-model"},"name":"Native model"}]}}}}`},
		{On: `"method":"session/close"`, Params: map[string]any{"sessionId": "probe-session"}, Send: `{"id":"@ID@","result":{}}`},
	}})
	request := map[string]any{"binding": map[string]any{"launch": map[string]any{"executable": executable}}, "workspace": workspace, "read_only": true, "selection_options": true}
	result, err := zcodeExecute(request, directory, true, ExecutionServices{})
	if err != nil {
		t.Fatal(err)
	}
	catalogue := result["selection_options"].(host.SelectionCatalogue)
	if catalogue.Current.Model != `{"modelId":"native-model","providerId":"provider"}` || len(catalogue.Models) != 1 || catalogue.Models[0].Value != catalogue.Current.Model {
		t.Fatalf("probe returned unready selection: %+v", catalogue)
	}
	if frames := readTestFile(t, echo); strings.Contains(frames, `"method":"session/setModel"`) || strings.Contains(frames, `"method":"session/prompt"`) {
		t.Fatalf("probe admitted execution: %s", frames)
	}
}

// zcodePathHash is the sha256 of a path string, the revision's path hash.
func zcodePathHash(t *testing.T, path string) string {
	t.Helper()
	sum := sha256.Sum256([]byte(path))
	return hex.EncodeToString(sum[:])
}

// TestZcodeReference checks provider/model selection shapes:
// empty is nil, malformed JSON, a non-object, a wrong key set, and the exact
// two-key object.
func TestZcodeReference(t *testing.T) {
	if ref, err := zcodeReference(""); err != nil || ref != nil {
		t.Fatalf("empty: %v %v", ref, err)
	}
	cases := []struct {
		value string
		want  string
	}{
		{"not json", "ZCODE_CONFIG: a bound selection must name a provider and a model"},
		{"[1]", "ZCODE_CONFIG: a bound selection must name exactly one provider and model"},
		{`{"providerId": "p"}`, "ZCODE_CONFIG: a bound selection must name exactly one provider and model"},
		{`{"providerId": "p", "modelId": "m", "extra": 1}`, "ZCODE_CONFIG: a bound selection must name exactly one provider and model"},
	}
	for _, tc := range cases {
		_, err := zcodeReference(tc.value)
		if err == nil || err.Error() != tc.want {
			t.Fatalf("%s: err = %v, want %q", tc.value, err, tc.want)
		}
	}
	ref, err := zcodeReference(`{"modelId":"m","providerId":"p"}`)
	if err != nil {
		t.Fatal(err)
	}
	if got := mustCanonical(t, ref); got != `{"modelId":"m","providerId":"p"}` {
		t.Fatalf("ref = %s", got)
	}
}

// zcodeTestSnapshot is one host snapshot with a current selection, an
// advertised list carrying reasoning levels, a thought level and a mode.
const zcodeTestSnapshot = `{
	"protocol": {"name": "ZCode Protocol", "version": 1},
	"session": {"sessionId": "s-1"},
	"settings": {
		"model": {
			"current": {"providerId": "p1", "modelId": "m1"},
			"available": [
				{"ref": {"providerId": "p1", "modelId": "m1"},
				 "reasoning": {"levels": [{"value": "high"}, {"value": "low"}], "defaultLevel": "low"}},
				{"ref": {"providerId": "p1", "modelId": "m2"}},
				{"ref": "not-a-ref"},
				"not-an-entry"
			]
		},
		"thoughtLevel": {"current": "low"},
		"mode": {"current": "default"}
	}
}`

// TestZcodeSelectionMechanism pins selected_model, selection,
// advertised_models, advertised_reasoning and bound_model (合同选型机制).
func TestZcodeSelectionMechanism(t *testing.T) {
	snapshot := decodeTestJSON(t, zcodeTestSnapshot)

	if got := mustCanonical(t, zcodeSelection(snapshot)); got !=
		`{"model":"{\"modelId\":\"m1\",\"providerId\":\"p1\"}","reasoning_effort":"low"}` {
		t.Fatalf("selection = %s", got)
	}
	// A host that reports no current selection stays absent, not filled in.
	empty := decodeTestJSON(t, `{"settings": {"model": {"current": null}, "thoughtLevel": {}}}`)
	if got := mustCanonical(t, zcodeSelection(empty)); got != `{"model":"","reasoning_effort":""}` {
		t.Fatalf("empty selection = %s", got)
	}
	// The reasoning effort is a level name or nothing: a current value that is
	// not a level name (here a number) expresses no preference, exactly like
	// an absent one.
	numeric := decodeTestJSON(t, `{"settings": {"thoughtLevel": {"current": 5}}}`)
	if got := mustCanonical(t, zcodeSelection(numeric)); got != `{"model":"","reasoning_effort":""}` {
		t.Fatalf("non-string level = %s", got)
	}
	// An incomplete current selection (no modelId) is no selection either.
	incomplete := decodeTestJSON(t, `{"settings": {"model": {"current": {"providerId": "p1"}}}}`)
	if ref := zcodeSelectedModel(incomplete); ref != nil {
		t.Fatalf("incomplete current = %v", ref)
	}

	advertised := zcodeAdvertisedModels(snapshot)
	want := []string{`{"modelId":"m1","providerId":"p1"}`, `{"modelId":"m2","providerId":"p1"}`}
	if len(advertised) != len(want) {
		t.Fatalf("advertised = %v", advertised)
	}
	for index, value := range want {
		if advertised[index] != value {
			t.Fatalf("advertised[%d] = %q, want %q", index, advertised[index], value)
		}
	}

	ref, err := zcodeReference(`{"providerId": "p1", "modelId": "m1"}`)
	if err != nil {
		t.Fatal(err)
	}
	if got := mustCanonical(t, zcodeAdvertisedReasoning(snapshot, ref)); got !=
		`{"default":"low","levels":["high","low"]}` {
		t.Fatalf("reasoning = %s", got)
	}
	// A default the levels do not contain falls back to the first level.
	staleDefault := decodeTestJSON(t, `{"settings": {"model": {"available": [
		{"ref": {"providerId": "p1", "modelId": "m1"},
		 "reasoning": {"levels": [{"value": "high"}, {"value": 5}, "not-a-level"], "defaultLevel": "gone"}}]}}}`)
	if got := mustCanonical(t, zcodeAdvertisedReasoning(staleDefault, ref)); got !=
		`{"default":"high","levels":["high"]}` {
		t.Fatalf("stale default = %s", got)
	}
	unknown, err := zcodeReference(`{"providerId": "p9", "modelId": "m9"}`)
	if err != nil {
		t.Fatal(err)
	}
	if got := mustCanonical(t, zcodeAdvertisedReasoning(snapshot, unknown)); got != `{"default":"","levels":[]}` {
		t.Fatalf("unknown ref reasoning = %s", got)
	}

	// bound_model: the effort wins, else the advertised default; a model with
	// no levels is left exactly as bound.
	if got := mustCanonical(t, zcodeBoundModel(snapshot, ref, "")); got !=
		`{"modelId":"m1","options":{"reasoningLevel":"low"},"providerId":"p1"}` {
		t.Fatalf("bound default = %s", got)
	}
	if got := mustCanonical(t, zcodeBoundModel(snapshot, ref, "high")); got !=
		`{"modelId":"m1","options":{"reasoningLevel":"high"},"providerId":"p1"}` {
		t.Fatalf("bound effort = %s", got)
	}
	plain, err := zcodeReference(`{"providerId": "p1", "modelId": "m2"}`)
	if err != nil {
		t.Fatal(err)
	}
	if got := mustCanonical(t, zcodeBoundModel(snapshot, plain, "")); got !=
		`{"modelId":"m2","providerId":"p1"}` {
		t.Fatalf("level-less bound = %s", got)
	}
	if zcodeBoundModel(snapshot, nil, "high") != nil {
		t.Fatal("no wanted model must stay nil")
	}
}

// TestZcodeSelectionWaitsForRuntimeSettings exercises the native preference
// negotiation before settings arrive and stops on explicit empty catalogues.
func TestZcodeSelectionWaitsForRuntimeSettings(t *testing.T) {
	for _, tc := range []struct {
		name, initial, reported, wanted, failure string
	}{
		{"current arrives after preferences", `{}`, `{"model":{"current":{"providerId":"p1","modelId":"m1"},"available":[{"ref":{"providerId":"p1","modelId":"m1"}}]}}`, "", ""},
		{"empty advertised stops before later update", `{"model":{"current":{"providerId":"p1","modelId":"m0"},"available":[]}}`, `{"model":{"current":{"providerId":"p1","modelId":"m0"},"available":[{"ref":{"providerId":"p1","modelId":"m1"}}]}}`, `{"providerId":"p1","modelId":"m1"}`, "NATIVE_MODEL_UNAVAILABLE: native platform reported an empty model catalogue"},
		{"empty advertised without current stops before later update", `{"model":{"available":[]}}`, `{}`, "", "NATIVE_MODEL_UNAVAILABLE: native platform reported an empty model catalogue"},
		{"default arrives with current-only readback", `{"model":{"available":[{"ref":{"providerId":"p1","modelId":"m0"}},{"ref":{"providerId":"p1","modelId":"m1"}}]}}`, `{"model":{"current":{"providerId":"p1","modelId":"m0"},"available":[{"ref":{"providerId":"p1","modelId":"m0"}}]}}`, `{"providerId":"p1","modelId":"m1"}`, ""},
		{"advertised arrives after preferences", `{"model":{"current":{"providerId":"p1","modelId":"m0"}}}`, `{"model":{"current":{"providerId":"p1","modelId":"m0"},"available":[{"ref":{"providerId":"p1","modelId":"m1"}}]}}`, `{"providerId":"p1","modelId":"m1"}`, ""},
		{"explicit no current", `{}`, `{"model":{"current":null,"available":[{"ref":{"providerId":"p1","modelId":"m1"}}]}}`, "", "ZCODE_CONFIG: native selected model missing"},
		{"explicit empty advertised stops", `{}`, `{"model":{"current":null,"available":[]}}`, `{"providerId":"p1","modelId":"m1"}`, "NATIVE_MODEL_UNAVAILABLE: native platform reported an empty model catalogue"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			readback := tc.initial
			if tc.name == "default arrives with current-only readback" {
				readback = `{"model":{"available":[]}}`
			}
			executable, echo := startPeer(t, peerScript{Steps: []peerStep{
				{On: `"method":"session/read"`, Params: map[string]any{"sessionId": "s-1"}, Send: `{"id":"server-1","method":"session/requestRuntimePreferences","params":{"sessionId":"s-1"}}`},
				{On: `"method":"session/read"`, Send: `{"id":"@ID@","result":{"session":{"sessionId":"s-1"},"settings":` + readback + `}}`},
				{On: `"code":-32601`, Send: `{"method":"state.updated","params":{"scope":"session","sessionId":"child","patch":{"model":{"current":null,"available":[]}}}}`},
				{On: `"code":-32601`, Send: `{"method":"state.updated","params":{"scope":"server","sessionId":"s-1","patch":{"model":{"current":null,"available":[]}}}}`},
				{On: `"code":-32601`, Send: `{"method":"state.updated","params":{"scope":"session","sessionId":"s-1","patch":{"status":"idle"}}}`},
				{On: `"code":-32601`, SleepSecs: 0.01, Send: `{"method":"state.updated","params":{"scope":"session","sessionId":"s-1","patch":` + tc.reported + `}}`},
				{On: `"method":"session/setModel"`, Send: `{"id":"@ID@","result":{"settings":{"model":{"current":{"providerId":"p1","modelId":"m1"}}}}}`},
			}})
			directory := t.TempDir()
			z, err := newZcodeClient(map[string]any{"executable": executable}, directory, directory, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer z.client.close()
			z.identity = "s-1"
			snapshot := decodeTestJSON(t, `{"protocol":{"name":"ZCode Protocol","version":1},"session":{"sessionId":"s-1"},"settings":`+tc.initial+`}`)
			wanted, err := zcodeReference(tc.wanted)
			if err != nil {
				t.Fatal(err)
			}
			err = z.awaitSelection(snapshot)
			var selection map[string]any
			if err == nil {
				selection, err = z.applySelection(snapshot, wanted, "")
			}
			if tc.failure != "" {
				if err == nil || blockedText(t, err) != tc.failure {
					t.Fatalf("error = %v, want %s", err, tc.failure)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				if selection["model"] != `{"modelId":"m1","providerId":"p1"}` {
					t.Fatalf("selection = %v", selection)
				}
			}
			if strings.Contains(tc.name, "stops before later update") {
				if err := z.client.close(); err != nil {
					t.Fatal(err)
				}
				if frames := readTestFile(t, echo); frames != "" {
					t.Fatalf("completed empty report sent another request: %s", frames)
				}
				return
			}
			frames := readTestFile(t, echo)
			if !strings.Contains(frames, `"method":"session/read"`) || !strings.Contains(frames, "native runtime preferences fallback") {
				t.Fatalf("missing preference negotiation/readback: %s", frames)
			}
			if tc.failure != "" && strings.Contains(frames, `"method":"session/setModel"`) {
				t.Fatalf("empty model report must not select: %s", frames)
			}
		})
	}
}

func TestZcodeSelectionReadsSessionSettings(t *testing.T) {
	for _, beforeReply := range []bool{false, true} {
		t.Run(strconv.FormatBool(beforeReply), func(t *testing.T) {
			settings := `{"model":{"current":{"providerId":"p1","modelId":"m1"},"available":[{"ref":{"providerId":"p1","modelId":"m1"}}]}}`
			steps := []peerStep{}
			if beforeReply {
				steps = append(steps, peerStep{On: `"method":"session/read"`, Send: `{"method":"state.updated","params":{"scope":"session","sessionId":"s-1","patch":` + settings + `}}`})
				settings = `{}`
			}
			steps = append(steps, peerStep{On: `"method":"session/read"`, Send: `{"id":"@ID@","result":{"session":{"sessionId":"s-1"},"settings":` + settings + `}}`})
			executable, _ := startPeer(t, peerScript{Steps: steps})
			directory := t.TempDir()
			z, err := newZcodeClient(map[string]any{"executable": executable}, directory, directory, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer z.client.close()
			z.identity = "s-1"
			snapshot := decodeTestJSON(t, `{"protocol":{"name":"ZCode Protocol","version":1},"session":{"sessionId":"s-1"}}`)
			err = z.awaitSelection(snapshot)
			if err != nil {
				t.Fatal(err)
			}
			selection, err := z.applySelection(snapshot, nil, "")
			if err != nil || selection["model"] != `{"modelId":"m1","providerId":"p1"}` {
				t.Fatalf("selection = %v, error = %v", selection, err)
			}
		})
	}
}

// TestZcodeBundledCatalogueAndEnvironment pins the catalogue candidates and
// the environment pair: a host that resolves its own catalogue keeps its
// behaviour, and a host that cannot gets both variables named together.
func TestZcodeBundledCatalogueAndEnvironment(t *testing.T) {
	t.Setenv("ZCODE_DATA_BASE_DIR", t.TempDir())
	// The script sits deep enough that the source-tree-relative candidate (five
	// directories up) still lands inside this test's own temp tree, so nothing
	// leaks into the shared temp area.
	base := t.TempDir()
	root := filepath.Join(base, "a", "b", "c", "app")
	script := filepath.Join(root, "glm", "zcode.cjs")
	if err := os.MkdirAll(filepath.Dir(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(script, []byte("// app-server\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// No candidate anywhere and no Resources file: the host keeps its own
	// (failing) behaviour, so nothing is named.
	if got := zcodeBundledProviderCatalogue(script); got != "" {
		t.Fatalf("no candidate = %q", got)
	}
	if env := zcodeProviderEnvironment(script, os.Getenv("ZCODE_DATA_BASE_DIR")); env != nil {
		t.Fatalf("environment must be nil, got %v", env)
	}

	// The Resources layout the 3.12.3 bundle ships: named, and both provider
	// variables are set together.
	resources := filepath.Join(root, "config", "provider", "zcode-builtin.json")
	if err := os.MkdirAll(filepath.Dir(resources), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(resources, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := zcodeBundledProviderCatalogue(script); got != resources {
		t.Fatalf("resources candidate = %q, want %q", got, resources)
	}
	env := zcodeProviderEnvironment(script, os.Getenv("ZCODE_DATA_BASE_DIR"))
	if env == nil || env[zcodeBuiltinCatalogueEnv] != resources || env[zcodePersonalConfigEnv] == "" {
		t.Fatalf("environment pair = %v", env)
	}

	// The host's own first candidate exists: keep the host's behaviour.
	hostCandidate := filepath.Join(root, "glm", "provider", "zcode-builtin.json")
	if err := os.MkdirAll(filepath.Dir(hostCandidate), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hostCandidate, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := zcodeBundledProviderCatalogue(script); got != "" {
		t.Fatalf("host candidate must win, got %q", got)
	}
	if env := zcodeProviderEnvironment(script, os.Getenv("ZCODE_DATA_BASE_DIR")); env != nil {
		t.Fatalf("environment must be nil, got %v", env)
	}

	// The source-tree-relative candidate wins as well.
	if err := os.Remove(hostCandidate); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(resources); err != nil {
		t.Fatal(err)
	}
	sourceCandidate := filepath.Join(base, "config", "provider", "zcode-builtin.json")
	if err := os.MkdirAll(filepath.Dir(sourceCandidate), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sourceCandidate, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := zcodeBundledProviderCatalogue(script); got != "" {
		t.Fatalf("source-tree candidate must win, got %q", got)
	}

	// The pinned catalogue is read back from the binding environment.
	if got := zcodePinnedCatalogue(map[string]any{"cataloguePinned": true, "environment": map[string]any{
		zcodeBuiltinCatalogueEnv: "/tmp/elsewhere.json"}}); got != "/tmp/elsewhere.json" {
		t.Fatalf("pinned = %q", got)
	}
	if got := zcodePinnedCatalogue(map[string]any{}); got != "" {
		t.Fatalf("unpinned = %q", got)
	}
}

// zcodeTestCatalogue writes one catalogue fixture and returns its path.
func zcodeTestCatalogue(t *testing.T, revision string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "zcode-builtin.json")
	body := `{"revision": ` + revision + `, "config": {"providerConfigRules": {"providerRules": [
		{"providerId": "p1", "config": {"access": {"type": "zhipu-account", "accountType": "zhipu", "mode": "coding-plan"}}},
		{"providerId": "p2", "config": {"access": {"type": "zhipu-account", "accountType": "zhipu", "mode": "solo"}}},
		{"providerId": "p3", "config": {"access": {"type": "api-key"}}},
		"not-a-rule"
	]}}}`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// zcodeTestStore writes the host credential store with the given key order.
// Each API-key entry names an active account; unrelated keys remain unchanged.
func zcodeTestStore(t *testing.T, keys []string) string {
	t.Helper()
	data := t.TempDir()
	if err := os.MkdirAll(filepath.Join(data, ".zcode", "v2"), 0o755); err != nil {
		t.Fatal(err)
	}
	body := &strings.Builder{}
	body.WriteString("{")
	for index, key := range keys {
		if index > 0 {
			body.WriteString(",")
		}
		if strings.HasPrefix(key, "account-provider:coding-plan:") && strings.HasSuffix(key, ":api-key") {
			provider, account, found := strings.Cut(strings.TrimSuffix(strings.TrimPrefix(key, "account-provider:coding-plan:"), ":api-key"), ":account:")
			if !found {
				t.Fatal("account fixture key has no identity", key)
			}
			identity, err := json.Marshal(account)
			if err != nil {
				t.Fatal(err)
			}
			body.WriteString(`"account-provider:` + provider + `:identity":` + string(identity) + `,`)
		}
		body.WriteString(`"` + key + `":"cipher-text"`)
	}
	body.WriteString("}")
	if err := os.WriteFile(filepath.Join(data, ".zcode", "v2", "credentials.json"),
		[]byte(body.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	return data
}

// zcodeTestDeniedTools is the official parameter value that keeps a turn from
// creating scheduled tasks and makes the host wait for every tool server.
var zcodeTestDeniedTools = []any{"CronCreate", "CronUpdate", "CronDelete"}

func zcodeTestCredentialHelper(t *testing.T) string {
	t.Helper()
	directory := t.TempDir()
	nativeTestPackageRequest(t, directory)
	return directory
}

// zcodeTestAccountClient uses the bound Node executable and the package's real
// credential reader. Its store uses the same native path as request auth.
func zcodeTestAccountClient(t *testing.T, data string) *zcodeClient {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not available")
	}
	directory := zcodeTestCredentialHelper(t)
	return &zcodeClient{directory: directory, executable: resolveNativePath(node), hostData: data, environment: map[string]string{"HOME": data, "USERPROFILE": data, "ZCODE_DATA_BASE_DIR": data, zcodeCredentialHelperEnv: filepath.Join(data, ".zcode", "v2", zcodeCredentialsFile)}}
}

// TestZcodeBuiltinProviderRevision pins the revision format: the catalogue's
// own revision plus the sha256 of the resolved path, never of the contents.
func TestZcodeBuiltinProviderRevision(t *testing.T) {
	catalogue := zcodeTestCatalogue(t, "7")
	resolved, err := filepath.Abs(catalogue)
	if err != nil {
		t.Fatal(err)
	}
	revision, err := zcodeBuiltinProviderRevision(catalogue)
	if err != nil {
		t.Fatal(err)
	}
	want := "zcode-builtin:7:" + zcodePathHash(t, resolved)
	if revision != want {
		t.Fatalf("revision = %q, want %q", revision, want)
	}
	// A string revision is kept verbatim.
	textCatalogue := zcodeTestCatalogue(t, `"r-nine"`)
	if revision, err = zcodeBuiltinProviderRevision(textCatalogue); err != nil ||
		!strings.HasPrefix(revision, "zcode-builtin:r-nine:") {
		t.Fatalf("string revision = %q %v", revision, err)
	}
	// The same contents at another path are another revision.
	other := filepath.Join(t.TempDir(), "copy.json")
	if err := os.WriteFile(other, readTestFileBytes(t, catalogue), 0o644); err != nil {
		t.Fatal(err)
	}
	otherRevision, err := zcodeBuiltinProviderRevision(other)
	if err != nil {
		t.Fatal(err)
	}
	if otherRevision == want {
		t.Fatal("the path hash must distinguish equal contents")
	}

	if _, err := zcodeBuiltinProviderRevision(filepath.Join(t.TempDir(), "absent.json")); err == nil ||
		!strings.HasPrefix(err.Error(), "ZCODE_ACCOUNT_CONFIG: cannot read the named provider catalogue ") {
		t.Fatalf("absent catalogue: %v", err)
	}
	noRevision := filepath.Join(t.TempDir(), "no-revision.json")
	if err := os.WriteFile(noRevision, []byte(`{"config": {}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := zcodeBuiltinProviderRevision(noRevision); err == nil ||
		!strings.HasPrefix(err.Error(), "ZCODE_ACCOUNT_CONFIG: the named provider catalogue has no revision: ") {
		t.Fatalf("no revision: %v", err)
	}
}

// TestZcodeAccountRulesAndProvisioning pins the catalogue rules, the store's
// key order (the overlay's provider order and its revision join both depend
// on it), the identity separator, and the refusal texts.
func TestZcodeAccountRulesAndProvisioning(t *testing.T) {
	catalogue := zcodeTestCatalogue(t, "7")
	rules, err := zcodeCatalogueAccountRules(catalogue)
	if err != nil {
		t.Fatal(err)
	}
	if len(rules) != 2 {
		t.Fatalf("rules = %v", rules)
	}
	if _, ok := rules["p1"]; !ok {
		t.Fatalf("p1 must be declared: %v", rules)
	}

	data := zcodeTestStore(t, []string{
		"account-provider:coding-plan:p2:account:u2:api-key",
		"unrelated-key",
		"account-provider:coding-plan:p1:account:u1:api-key",
		"account-provider:coding-plan:p1:account:u1:refresh-token",
		"account-provider:coding-plan:p9:account:u9:api-key",
	})
	t.Setenv("ZCODE_DATA_BASE_DIR", data)
	provisioned, err := zcodeProvisionedAccountProviders(zcodeTestAccountRules(t, catalogue), zcodeTestAccountClient(t, os.Getenv("ZCODE_DATA_BASE_DIR")), "")
	if err != nil {
		t.Fatal(err)
	}
	// Active identities in document order, each with its exact declared credential.
	if len(provisioned) != 2 || provisioned[0] != "p2" || provisioned[1] != "p1" {
		t.Fatalf("provisioned = %v", provisioned)
	}

	// No store at all: empty, never a refusal.
	t.Setenv("ZCODE_DATA_BASE_DIR", t.TempDir())
	if provisioned, err = zcodeProvisionedAccountProviders(zcodeTestAccountRules(t, catalogue), zcodeTestAccountClient(t, os.Getenv("ZCODE_DATA_BASE_DIR")), ""); err != nil || len(provisioned) != 0 {
		t.Fatalf("absent store = %v %v", provisioned, err)
	}

	// An unreadable store is a typed refusal.
	broken := t.TempDir()
	if err := os.MkdirAll(filepath.Join(broken, ".zcode", "v2"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(broken, ".zcode", "v2", "credentials.json"),
		[]byte("not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ZCODE_DATA_BASE_DIR", broken)
	_, err = zcodeProvisionedAccountProviders(zcodeTestAccountRules(t, catalogue), zcodeTestAccountClient(t, os.Getenv("ZCODE_DATA_BASE_DIR")), "")
	if err == nil || err.Error() != "ZCODE_ACCOUNT_CONFIG: cannot read the host credential store "+
		filepath.Join(broken, ".zcode", "v2", "credentials.json") {
		t.Fatalf("broken store: %v", err)
	}
	if err := os.WriteFile(filepath.Join(broken, ".zcode", "v2", "credentials.json"),
		[]byte("[1]"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = zcodeProvisionedAccountProviders(zcodeTestAccountRules(t, catalogue), zcodeTestAccountClient(t, os.Getenv("ZCODE_DATA_BASE_DIR")), "")
	if err == nil || err.Error() != "ZCODE_ACCOUNT_CONFIG: the host credential store is not an index: "+
		filepath.Join(broken, ".zcode", "v2", "credentials.json") {
		t.Fatalf("non-index store: %v", err)
	}
}

// TestZcodeAccountProviderConfiguration pins the overlay: the three ways a
// current provider is chosen and the exact configuration shape.
func TestZcodeAccountProviderConfiguration(t *testing.T) {
	catalogue := zcodeTestCatalogue(t, "7")
	data := zcodeTestStore(t, []string{
		"account-provider:coding-plan:p2:account:u2:api-key",
		"account-provider:coding-plan:p1:account:u1:api-key",
	})
	t.Setenv("ZCODE_DATA_BASE_DIR", data)
	resolved, err := filepath.Abs(catalogue)
	if err != nil {
		t.Fatal(err)
	}
	base := "zcode-builtin:7:" + zcodePathHash(t, resolved)

	// No request, no host plan: the store's own order.
	overlay, err := zcodeAccountProviderConfiguration(catalogue, nil, zcodeTestAccountClient(t, os.Getenv("ZCODE_DATA_BASE_DIR")))
	if err != nil {
		t.Fatal(err)
	}
	if jsondoc.Get(overlay, "current") != "p2" || jsondoc.Get(overlay, "current_source") != "provisioning-order" {
		t.Fatalf("provisioning-order = %v", overlay)
	}
	want := `{"based_on":"` + base + `","configuration":{"basedOnZCodeBuiltinRevision":"` + base +
		`","providers":{"p1":{"access":{"entitled":true,"type":"zhipu-account"}},"p2":{"access":{"entitled":true,"type":"zhipu-account"}}},` +
		`"revision":"account-config:` + base + `:p2,p1","states":{"p1":{"availability":"available","current":false,"entitled":true},` +
		`"p2":{"availability":"available","current":true,"entitled":true}}},"current":"p2","current_source":"provisioning-order",` +
		`"providers":["p2","p1"]}`
	if got := mustCanonical(t, overlay); got != want {
		t.Fatalf("overlay:\n got %s\nwant %s", got, want)
	}

	// The requested provider wins when it is provisioned.
	wanted, err := zcodeReference(`{"providerId": "p1", "modelId": "m1"}`)
	if err != nil {
		t.Fatal(err)
	}
	overlay, err = zcodeAccountProviderConfiguration(catalogue, wanted, zcodeTestAccountClient(t, os.Getenv("ZCODE_DATA_BASE_DIR")))
	if err != nil {
		t.Fatal(err)
	}
	if jsondoc.Get(overlay, "current") != "p1" || jsondoc.Get(overlay, "current_source") != "requested" {
		t.Fatalf("requested = %v", overlay)
	}
	// A provider the host has not provisioned is not chosen.
	other, err := zcodeReference(`{"providerId": "p3", "modelId": "m1"}`)
	if err != nil {
		t.Fatal(err)
	}
	overlay, err = zcodeAccountProviderConfiguration(catalogue, other, zcodeTestAccountClient(t, os.Getenv("ZCODE_DATA_BASE_DIR")))
	if err != nil {
		t.Fatal(err)
	}
	if jsondoc.Get(overlay, "current") != "p2" {
		t.Fatalf("unprovisioned request = %v", overlay)
	}

	// The host's own plan selection: family and kind, never the id spelling.
	if err := os.WriteFile(filepath.Join(data, ".zcode", "v2", "setting.json"),
		[]byte(`{"providerFamilyDomain": "zhipu", "providerFamilyConnectionSelections": {"zhipu": {"kind": "coding-plan"}}}`),
		0o644); err != nil {
		t.Fatal(err)
	}
	overlay, err = zcodeAccountProviderConfiguration(catalogue, nil, zcodeTestAccountClient(t, os.Getenv("ZCODE_DATA_BASE_DIR")))
	if err != nil {
		t.Fatal(err)
	}
	if jsondoc.Get(overlay, "current") != "p1" || jsondoc.Get(overlay, "current_source") != "host-selected-plan" {
		t.Fatalf("host-selected-plan = %v", overlay)
	}

	// A host with nothing provisioned stays empty.
	t.Setenv("ZCODE_DATA_BASE_DIR", t.TempDir())
	overlay, err = zcodeAccountProviderConfiguration(catalogue, nil, zcodeTestAccountClient(t, os.Getenv("ZCODE_DATA_BASE_DIR")))
	if err != nil || overlay != nil {
		t.Fatalf("empty host = %v %v", overlay, err)
	}
}

func TestZcodeAccountProvisioningFollowsActiveIdentity(t *testing.T) {
	catalogue := zcodeTestCatalogue(t, "7")
	data := t.TempDir()
	client := zcodeTestAccountClient(t, data)
	store := client.environment[zcodeCredentialHelperEnv]
	if err := os.MkdirAll(filepath.Dir(store), 0700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, document, credential string
	}{
		{"login", `{"account-provider:p1:identity":"old@example.test","account-provider:coding-plan:p1:account:old%40example.test:api-key":"old-credential"}`, "old-credential"},
		{"account-switch", `{"account-provider:p1:identity":"current@example.test","account-provider:coding-plan:p1:account:old%40example.test:api-key":"old-credential","account-provider:coding-plan:p1:account:current%40example.test:api-key":"current-credential"}`, "current-credential"},
		{"logout", `{"account-provider:coding-plan:p1:account:old%40example.test:api-key":"old-credential"}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(store, []byte(tc.document), 0600); err != nil {
				t.Fatal(err)
			}
			if got, _, _ := zcodeCredential(client.directory, client.executable, "p1", "", client.environment); got != tc.credential {
				t.Fatalf("native current-account credential = %q, want %q", got, tc.credential)
			}
			configuration, err := zcodeAccountProviderConfiguration(catalogue, nil, client)
			if err != nil {
				t.Fatal(err)
			}
			if tc.credential == "" {
				if configuration != nil {
					t.Fatalf("logged-out retained key granted account availability: %v", configuration)
				}
			} else if !jsondoc.ValuesEqual(jsondoc.Get(configuration, "providers"), []any{"p1"}) || !jsondoc.ValuesEqual(jsondoc.Get(jsondoc.Get(jsondoc.Get(jsondoc.Get(configuration, "configuration"), "providers"), "p1"), "access"), map[string]any{"type": zcodeAccountAccessType, "entitled": true}) {
				t.Fatalf("current account is missing from the overlay: %v", configuration)
			}
		})
	}
}

// TestZcodeAccountProvisioningFollowsDesktopLogin pins the OAuth account
// source a desktop login leaves behind: no identity entry exists, the current
// account is the active family's user_info id -- one exact retained key, never
// the first or last one -- and the overlay and the runtime-headers answer
// spend that one account's credential. Skipped when node is absent.
func TestZcodeAccountProvisioningFollowsDesktopLogin(t *testing.T) {
	catalogue := zcodeTestCatalogue(t, "7")
	nativeHome := t.TempDir()
	t.Setenv("ZCODE_CREDENTIAL_SECRET", "")
	t.Setenv(zcodeCredentialHelperEnv, "")
	client := zcodeTestAccountClient(t, nativeHome)
	store := client.environment[zcodeCredentialHelperEnv]
	if err := os.MkdirAll(filepath.Dir(store), 0o700); err != nil {
		t.Fatal(err)
	}
	secret := zcodeTestFallbackSecret(t, client.executable, nativeHome)
	login := func(current string) map[string]string {
		return map[string]string{
			"oauth:active_provider": zcodeTestEncrypt(t, secret, "zhipu"),
			"oauth:zhipu:user_info": zcodeTestEncrypt(t, secret,
				`{"id": "`+current+`", "username": "someone", "displayName": "Someone"}`),
			"account-provider:coding-plan:p1:account:u-a:api-key": zcodeTestEncrypt(t, secret, "credential-a"),
			"account-provider:coding-plan:p1:account:u-b:api-key": zcodeTestEncrypt(t, secret, "credential-b"),
			"account-provider:coding-plan:p1:account:u-c:api-key": zcodeTestEncrypt(t, secret, "credential-c"),
		}
	}
	write := func(entries map[string]string) {
		t.Helper()
		raw, err := json.Marshal(entries)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(store, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// The current id addresses its own retained key; the id sits between two
	// other retained accounts, so neither the first nor the last key is taken.
	write(login("u-b"))
	if got, _, _ := zcodeCredential(client.directory, client.executable, "p1", "zhipu", client.environment); got != "credential-b" {
		t.Fatalf("desktop current-account credential = %q", got)
	}
	configuration, err := zcodeAccountProviderConfiguration(catalogue, nil, client)
	if err != nil {
		t.Fatal(err)
	}
	if configuration == nil || !jsondoc.ValuesEqual(jsondoc.Get(configuration, "providers"), []any{"p1"}) {
		t.Fatalf("desktop login is missing from the overlay: %v", configuration)
	}
	// The runtime-headers answer spends the same account's credential, from
	// the family the request itself carries.
	reply, err := client.respond(zcodeRuntimeHeadersMethod, map[string]any{
		"providerId":    "p1",
		"accountAccess": map[string]any{"type": "zhipu-account", "accountType": "zhipu", "mode": "coding-plan", "entitled": true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if reply.status != "provider-runtime-headers-applied" ||
		jsondoc.Get(jsondoc.Get(jsondoc.Get(reply.payload, "result"), "requestAuth"), "apiKey") != "credential-b" {
		t.Fatalf("runtime headers = %v %v", reply, err)
	}
	// The request carries no family and no identity entry names the account:
	// no credential is spent.
	reply, err = client.respond(zcodeRuntimeHeadersMethod, map[string]any{"providerId": "p1"})
	if err != nil || reply.status != "provider-runtime-headers-unavailable" {
		t.Fatalf("an uncarried family spent a credential: %v %v", reply, err)
	}

	// A current id without its own retained key borrows no other account's.
	write(login("u-d"))
	if got, _, _ := zcodeCredential(client.directory, client.executable, "p1", "zhipu", client.environment); got != "" {
		t.Fatalf("a keyless account id spent another account's credential: %q", got)
	}

	// A login switch moves the current account to another retained key.
	write(login("u-a"))
	if got, _, _ := zcodeCredential(client.directory, client.executable, "p1", "zhipu", client.environment); got != "credential-a" {
		t.Fatalf("desktop switched-account credential = %q", got)
	}

	// The active login belongs to another account system: this provider keeps
	// no credential and the retained keys grant nothing.
	other := login("u-b")
	other["oauth:active_provider"] = zcodeTestEncrypt(t, secret, "zai")
	write(other)
	if got, _, _ := zcodeCredential(client.directory, client.executable, "p1", "zhipu", client.environment); got != "" {
		t.Fatalf("another family's login spent a credential: %q", got)
	}
	if configuration, err = zcodeAccountProviderConfiguration(catalogue, nil, client); err != nil || configuration != nil {
		t.Fatalf("another family's login granted account availability: %v %v", configuration, err)
	}

	// The login records are gone: retained keys alone grant nothing.
	write(map[string]string{
		"account-provider:coding-plan:p1:account:u-a:api-key": zcodeTestEncrypt(t, secret, "credential-a"),
		"account-provider:coding-plan:p1:account:u-b:api-key": zcodeTestEncrypt(t, secret, "credential-b"),
		"account-provider:coding-plan:p1:account:u-c:api-key": zcodeTestEncrypt(t, secret, "credential-c"),
	})
	if got, _, _ := zcodeCredential(client.directory, client.executable, "p1", "zhipu", client.environment); got != "" {
		t.Fatalf("a logged-out store spent a credential: %q", got)
	}
	if configuration, err = zcodeAccountProviderConfiguration(catalogue, nil, client); err != nil || configuration != nil {
		t.Fatalf("a logged-out store granted account availability: %v %v", configuration, err)
	}

	// Only the bound environment can read the login's records.
	write(login("u-b"))
	unbound := map[string]string{"ZCODE_DATA_BASE_DIR": nativeHome, zcodeCredentialHelperEnv: store}
	if got, _, _ := zcodeCredential(client.directory, client.executable, "p1", "zhipu", unbound); got != "" {
		t.Fatal("parent environment silently decrypted another native environment")
	}
}

// zcodeTestResponse is the native answer text of a completed turn.
const zcodeTestResponse = `{"status": "PASS", "summary": "observed"}`

// zcodeTestResponseJSON is zcodeTestResponse as a JSON string value.
const zcodeTestResponseJSON = `"{\"status\": \"PASS\", \"summary\": \"observed\"}"`

// zcodeSuccessEvents is one completed turn's evidence for inputId in-1.
func zcodeSuccessEvents() []string {
	return []string{
		`{"sessionId": "s-1", "seq": 1, "type": "turn.started", "turnId": "t-1", "payload": {"inputId": "in-1"}}`,
		`{"sessionId": "s-1", "seq": 2, "type": "assistant/message", "payload": {"inputId": "other"}}`,
		`{"sessionId": "s-1", "seq": 3, "type": "turn.completed", "turnId": "t-1", "payload": {"inputId": "in-1", "resultType": "success", "response": ` + zcodeTestResponseJSON + `, "usage": {"inputTokens": 9, "outputTokens": 2}}}`,
		// A replayed sequence number is skipped, not an error.
		`{"sessionId": "s-1", "seq": 3, "type": "turn.failed", "turnId": "t-1", "payload": {"inputId": "in-1"}}`,
	}
}

// zcodeInputFrames are the recorded input that opens a turn and its acceptance.
func zcodeInputFrames(identity, input any) []any {
	return []any{
		map[string]any{"request": map[string]any{"id": "send", "method": "session/send", "params": map[string]any{"sessionId": identity, "inputId": input, "content": "Original task"}}},
		map[string]any{"id": "send", "result": map[string]any{"sessionId": identity, "accepted": true}},
	}
}

// zcodeWriteEvidence lands the source binding and the event lines.
func zcodeWriteEvidence(t *testing.T, directory, source string, events []string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(directory, "native-source.json"), []byte(source), 0o644); err != nil {
		t.Fatal(err)
	}
	body := ""
	if len(events) != 0 {
		binding := decodeTestJSON(t, source)
		for _, frame := range zcodeInputFrames(jsondoc.Get(binding, "sessionId"), jsondoc.Get(binding, "inputId")) {
			body += mustCanonical(t, frame) + "\n"
		}
	}
	for _, event := range events {
		body += mustCanonical(t, map[string]any{"method": "session/event", "params": decodeTestJSON(t, event)}) + "\n"
	}
	if err := os.WriteFile(filepath.Join(directory, "native-events.jsonl"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestZcodeMaterializeSource pins the event contract (合同 materialize 事件
// 合同): inputId/turnId association, monotonic seq, success-only completion,
// the original semantic submission and the receipt shape.
func TestZcodeMaterializeSource(t *testing.T) {
	directory := nativeSemanticToolFixture(t)
	peerSubmitSemantics(directory, map[string]any{"status": "PASS", "summary": "observed"})
	zcodeWriteEvidence(t, directory,
		`{"sessionId": "s-1", "inputId": "in-1", "selection": {"model": "ref", "reasoning_effort": "low"}}`,
		zcodeSuccessEvents())
	receipt, err := zcodeObserve(directory, ExecutionServices{})
	if err != nil {
		t.Fatal(err)
	}
	if jsondoc.Text(receipt["provider"]) != "zcode" || jsondoc.Text(receipt["identity"]) != "s-1" ||
		jsondoc.Text(receipt["native_turn"]) != "t-1" || jsondoc.Text(receipt["input_id"]) != "in-1" {
		t.Fatalf("receipt = %v", receipt)
	}
	if !jsondoc.ValuesEqual(receipt["selection"], map[string]any{"model": "ref", "reasoning_effort": "low"}) {
		t.Fatalf("selection = %v", receipt["selection"])
	}
	if !jsondoc.ValuesEqual(receipt["usage_evidence"], map[string]any{"inputTokens": jsonNumber("9"), "outputTokens": jsonNumber("2")}) {
		t.Fatalf("usage = %v", receipt["usage_evidence"])
	}
	if !jsondoc.ValuesEqual(receipt["files"], proofsOf(t, directory, append(append([]string{}, nativeSourceFiles...), worker.ToolCallsFile, nativeToolContextFile))) {
		t.Fatalf("files = %v", receipt["files"])
	}
	if _, err := os.Stat(filepath.Join(directory, "answer.raw.txt")); !os.IsNotExist(err) {
		t.Fatal("terminal prose became semantic evidence")
	}
	if body := readTestFileBytes(t, filepath.Join(directory, "answer.json")); string(body) != `{"status":"PASS","summary":"observed"}` {
		t.Fatalf("answer.json = %s", body)
	}
}

// TestZcodeMaterializeSourceRefusals pins the refusal texts of the evidence
// scan (成功/失败/缺完成/重复 start/terminal mismatch/序列).
func TestZcodeMaterializeSourceRefusals(t *testing.T) {
	const source = `{"sessionId": "s-1", "inputId": "in-1", "selection": {}}`
	start := `{"sessionId": "s-1", "seq": 1, "type": "turn.started", "turnId": "t-1", "payload": {"inputId": "in-1"}}`
	failed := `{"sessionId": "s-1", "seq": 2, "type": "turn.failed", "turnId": "t-1", "payload": {"inputId": "in-1"}}`
	completed := `{"sessionId": "s-1", "seq": 2, "type": "turn.completed", "turnId": "t-1", "payload": {"inputId": "in-1", "resultType": "success", "response": " {} "}}`
	errored := `{"sessionId": "s-1", "seq": 2, "type": "turn.completed", "turnId": "t-1", "payload": {"inputId": "in-1", "resultType": "error"}}`
	cases := []struct {
		name   string
		events []string
		want   string
	}{
		{"turn failed", []string{start, failed}, `ZCODE_EXECUTION: turn failed: {"inputId":"in-1"}`},
		{"result not success", []string{start, errored}, `ZCODE_EXECUTION: turn failed: {"inputId":"in-1","resultType":"error"}`},
		{"completion missing", []string{start}, "ZCODE_RESULT: matching native completion is missing"},
		{"no events at all", nil, "ZCODE_BINDING: original input request is missing"},
		{"duplicate start", []string{start,
			`{"sessionId": "s-1", "seq": 2, "type": "turn.started", "turnId": "t-2", "payload": {"inputId": "in-1"}}`},
			"ZCODE_BINDING: duplicate/missing start"},
		{"start without turnId",
			[]string{`{"sessionId": "s-1", "seq": 1, "type": "turn.started", "payload": {"inputId": "in-1"}}`},
			"ZCODE_BINDING: duplicate/missing start"},
		{"terminal without start", []string{completed}, "ZCODE_BINDING: terminal mismatch"},
		{"terminal turn differs",
			[]string{start, `{"sessionId": "s-1", "seq": 2, "type": "turn.completed", "turnId": "t-9", "payload": {"inputId": "in-1", "resultType": "success"}}`},
			"ZCODE_BINDING: terminal mismatch"},
		{"second terminal", []string{start, completed,
			`{"sessionId": "s-1", "seq": 3, "type": "turn.completed", "turnId": "t-1", "payload": {"inputId": "in-1", "resultType": "success"}}`},
			"ZCODE_BINDING: terminal mismatch"},
		{"invalid sequence text",
			[]string{`{"sessionId": "s-1", "seq": "1", "type": "turn.started", "turnId": "t-1", "payload": {"inputId": "in-1"}}`},
			"ZCODE_BINDING: invalid sequence"},
		{"negative sequence",
			[]string{`{"sessionId": "s-1", "seq": -1, "type": "turn.started", "turnId": "t-1", "payload": {"inputId": "in-1"}}`},
			"ZCODE_BINDING: invalid sequence"},
		{"float sequence",
			[]string{`{"sessionId": "s-1", "seq": 1.5, "type": "turn.started", "turnId": "t-1", "payload": {"inputId": "in-1"}}`},
			"ZCODE_BINDING: invalid sequence"},
		{"another session cannot complete root",
			[]string{start, `{"sessionId": "s-2", "seq": 2, "type": "turn.completed", "turnId": "t-1", "payload": {"inputId": "in-1", "resultType": "success"}}`},
			"ZCODE_RESULT: matching native completion is missing"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			directory := t.TempDir()
			zcodeWriteEvidence(t, directory, source, tc.events)
			_, err := zcodeObserve(directory, ExecutionServices{})
			if blocked, ok := err.(*blockedError); !ok || blocked.message != tc.want {
				t.Fatalf("err = %v (%T), want %q", err, err, tc.want)
			}
			class := (&nativeInvocationError{err}).failureClass()
			// An unexplained native terminal cannot debit the business budget.
			wantClass := "USER_ACTION_REQUIRED"
			if string(class) != wantClass {
				t.Fatalf("failure class = %s, want %s", class, wantClass)
			}
		})
	}
}

// TestZcodeMaterializeSourceRejectsChangedSavedSemantics verifies the materialized
// payload against the original successful semantic submission.
func TestZcodeMaterializeSourceRejectsChangedSavedSemantics(t *testing.T) {
	directory := nativeSemanticToolFixture(t)
	peerSubmitSemantics(directory, map[string]any{"status": "PASS", "summary": "observed"})
	zcodeWriteEvidence(t, directory,
		`{"sessionId": "s-1", "inputId": "in-1", "selection": {}}`, zcodeSuccessEvents())
	if err := os.WriteFile(filepath.Join(directory, "answer.json"), []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := zcodeObserve(directory, ExecutionServices{})
	if err == nil || err.Error() != "NATIVE_RESULT: saved semantics differ from original tool submission" {
		t.Fatalf("err = %v", err)
	}
}

// TestZcodeReconcileEligibility recovers only original successful process and
// source evidence, without submitting another semantic result.
func TestZcodeReconcileEligibility(t *testing.T) {
	fixture := func() string {
		directory := nativeSemanticToolFixture(t)
		peerSubmitSemantics(directory, map[string]any{"status": "PASS", "summary": "observed"})
		zcodeWriteEvidence(t, directory,
			`{"sessionId": "s-1", "inputId": "in-1", "selection": {"model": "ref", "reasoning_effort": "low"}}`,
			zcodeSuccessEvents())
		return directory
	}
	directory := fixture()
	names := []string{"native-source.json", "native-events.jsonl", worker.ToolCallsFile, nativeToolContextFile}
	originalProofs := proofsOf(t, directory, names)
	source, err := zcodeNative.reconcile(directory, map[string]any{"exit_code": 0, "error": ""}, ExecutionServices{})
	if err != nil || source["identity"] != "s-1" || source["native_turn"] != "t-1" || source["input_id"] != "in-1" {
		t.Fatalf("recovered source = %v %v", source, err)
	}
	if !jsondoc.ValuesEqual(source["selection"], map[string]any{"model": "ref", "reasoning_effort": "low"}) || !jsondoc.ValuesEqual(originalProofs, proofsOf(t, directory, names)) {
		t.Fatal("recovery changed original selection or semantic evidence")
	}
	if string(readTestFileBytes(t, filepath.Join(directory, "answer.json"))) != `{"status":"PASS","summary":"observed"}` {
		t.Fatal("recovery changed canonical semantic bytes")
	}
	for _, process := range []map[string]any{{"exit_code": 1, "error": ""}, {"exit_code": 0, "error": "interrupted"}} {
		other := fixture()
		_, err := zcodeNative.reconcile(other, process, ExecutionServices{})
		if err == nil || err.Error() != "ZCODE_RECONCILE: original native process did not complete successfully" {
			t.Fatalf("failed original process: %v", err)
		}
		if _, err := os.Stat(filepath.Join(other, "source.json")); !os.IsNotExist(err) {
			t.Fatal("failed original process became a recovered success")
		}
	}
}

// TestZcodeRespondTable pins the four client-directed replies (合同 respond
// 四路): the preferences fallback, the unavailable official auth, the runtime
// headers answer from the host's own credential helper, and the never-answered
// user decisions.
func TestZcodeRespondTable(t *testing.T) {
	z := &zcodeClient{directory: t.TempDir()}

	reply, err := z.respond("session/requestRuntimePreferences", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if got := mustCanonical(t, reply.payload); got != `{"error":{"code":-32601,"message":"Use native runtime preferences fallback"}}` ||
		reply.status != "native-default-fallback" {
		t.Fatalf("preferences = %s %s", got, reply.status)
	}

	reply, err = z.respond("interaction/requestOfficialMcpAuthHeaders", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if got := mustCanonical(t, reply.payload); got != `{"result":{"ok":false,"reason":"official_auth_unavailable"}}` ||
		reply.status != "official_auth_unavailable" {
		t.Fatalf("official auth = %s %s", got, reply.status)
	}

	// Without a package-owned helper, the credential remains unavailable.
	reply, err = z.respond(zcodeRuntimeHeadersMethod, map[string]any{"providerId": "p1"})
	if err != nil {
		t.Fatal(err)
	}
	if got := mustCanonical(t, reply.payload); got != `{"result":{"errorMessage":"ZCODE_LOGIN_REQUIRED: 登录已失效，请运行 zcode login 重新登录，或把 zcodeExecutable 设为 ZCode 桌面程序来使用套餐","headersApplied":false}}` ||
		reply.status != "provider-runtime-headers-unavailable" {
		t.Fatalf("missing credential = %s %s", got, reply.status)
	}
	reply, err = z.respond(zcodeRuntimeHeadersMethod, map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if reply.status != "provider-runtime-headers-unavailable" {
		t.Fatalf("no provider = %s", reply.status)
	}

	// The two user decisions never reach respond any more: the transport's
	// interaction specs hold them, so respond has no branch for them
	// and answers nothing.
	for _, method := range []string{"interaction/requestPermission", "interaction/requestUserInput"} {
		if reply, err := z.respond(method, map[string]any{}); err != nil || reply != nil {
			t.Fatalf("%s: held interactions must not be answered inline: %v %v", method, reply, err)
		}
	}

	if reply, err := z.respond("session/unknown", map[string]any{}); err != nil || reply != nil {
		t.Fatalf("unknown method = %v %v", reply, err)
	}
}

// TestZcodeRespondRuntimeHeadersWithCredential pins the credential answer
// through the host-side helper: the apiKey reaches the protocol reply only.
// Skipped when node is absent (the zcode host itself requires node).
func TestZcodeRespondRuntimeHeadersWithCredential(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not available")
	}
	if testkit.RunNativePackageTest(t) {
		return
	}
	directory := t.TempDir()
	root := nativeTestPackageRequest(t, directory)
	packageDir := filepath.Join(root, "internal", "harness")
	if err := os.MkdirAll(packageDir, 0o755); err != nil {
		t.Fatal(err)
	}
	helper := filepath.Join(packageDir, zcodeCredentialHelper)
	if err := os.WriteFile(helper, []byte("process.stdout.write(JSON.stringify({secret: 'key-for-' + process.argv[2], expiresAt: 0}));\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	store := filepath.Join(t.TempDir(), "credentials.json")
	if err := os.WriteFile(store, []byte(`{"anything": "ignored"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv(zcodeCredentialHelperEnv, store)

	for _, name := range []string{"protocol.jsonl", "host.stderr", "interaction-status.json", "native-events.jsonl"} {
		if err := os.WriteFile(filepath.Join(directory, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	z := &zcodeClient{executable: node, directory: directory, environment: map[string]string{zcodeCredentialHelperEnv: store}}
	reply, err := z.respond(zcodeRuntimeHeadersMethod, map[string]any{"providerId": "p1"})
	if err != nil {
		t.Fatal(err)
	}
	if got := mustCanonical(t, reply.payload); got != `{"result":{"headersApplied":true,"requestAuth":{"apiKey":"key-for-p1"}}}` ||
		reply.status != "provider-runtime-headers-applied" {
		t.Fatalf("credential reply = %s %s", got, reply.status)
	}
	// The secret appears nowhere in the evidence directory.
	for _, name := range []string{"protocol.jsonl", "host.stderr", "interaction-status.json", "native-events.jsonl"} {
		if body := readTestFileBytes(t, filepath.Join(directory, name)); strings.Contains(string(body), "key-for-p1") {
			t.Fatalf("the credential leaked into %s", name)
		}
	}
}

// TestZcodeClassify pins the resume classification: -32004 plus the host's
// "Session not found:" prefix, and nothing else.
func TestZcodeNotificationFilter(t *testing.T) {
	directory := t.TempDir()
	z := &zcodeClient{directory: directory}

	messages := []string{
		`{"id": 1, "result": {}}`,
		`{"method": "session/event", "params": {"sessionId": "s-1", "seq": 1, "type": "turn.started", "turnId": "t-1", "payload": {"inputId": "in-1"}}}`,
		`{"method": "session/event", "params": {"sessionId": "child-1", "seq": 1, "type": "turn.started"}}`,
		`{"method": "session/event", "params": "not-a-dict"}`,
		`{"method": "other/notification", "params": {"sessionId": "s-1"}}`,
	}
	for _, message := range messages {
		z.notification(decodeTestJSON(t, message))
	}
	if len(z.events) != 0 {
		t.Fatalf("unbound identity must record nothing: %v", z.events)
	}
	if _, statErr := os.Stat(filepath.Join(directory, "native-events.jsonl")); !os.IsNotExist(statErr) {
		t.Fatal("no evidence may exist before the identity is bound")
	}

	z.identity = "s-1"
	for _, message := range messages {
		z.notification(decodeTestJSON(t, message))
	}
	if len(z.events) != 1 || jsondoc.Text(z.events[0]["turnId"]) != "t-1" {
		t.Fatalf("events = %v", z.events)
	}
	want := decodeTestJSON(t, messages[1]).(map[string]any)["params"]
	if !jsondoc.ValuesEqual(z.events[0], want) {
		t.Fatalf("buffered event=%v, want %v", z.events[0], want)
	}
	if _, err := os.Stat(filepath.Join(directory, "native-events.jsonl")); !os.IsNotExist(err) {
		t.Fatalf("notification hook wrote the transport-owned log: %v", err)
	}

}

// zcodeStreamEvent renders one streamed assistant/message notification whose
// payload is unique per sequence (the retention measurements count payloads).
func zcodeStreamEvent(seq int) map[string]any {
	return map[string]any{"method": "session/event", "params": map[string]any{
		"sessionId": "s-1",
		"seq":       jsonNumber(strconv.Itoa(seq)),
		"type":      "assistant/message",
		"payload": map[string]any{
			"inputId": "other-input",
			"text":    strconv.Itoa(seq) + "-" + strings.Repeat("x", 16<<10),
		},
	}}
}

// zcodeDrainEvents is the execution loop's consume pattern: each event's
// retained slot is cleared as the cursor advances, and the fully drained
// buffer is reset together with the cursor -- the same inline reset execute
// performs before waiting for more events.
func zcodeDrainEvents(z *zcodeClient, position int) int {
	for position < len(z.events) {
		z.events[position] = nil
		position++
	}
	z.events = z.events[:0]
	return 0
}

// TestZcodeEventsReleasedUnderLongStream pins the receive buffer's retention
// bound: 1536 events (16KB payloads, ~24MB in total) delivered through the
// shared transport never let the retained slice grow
// past one batch; every event still reaches native-events.jsonl; and the
// coarse heap contrast against an append-only negative control (cursor
// advanced, nothing released) shows the consumed events are collectable, not
// merely hidden behind the cursor.
func TestZcodeEventsReleasedUnderLongStream(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	const batches = 48
	const batch = 32
	const events = batches * batch // 1536
	directory := t.TempDir()
	z := &zcodeClient{directory: directory, identity: "s-1"}
	feed := func(z *zcodeClient, seq int) {
		t.Helper()
		z.client.messages.put(zcodeStreamEvent(seq))
		if _, err := z.client.receive(nil); err != nil {
			t.Fatal(err)
		}
	}
	connect := func(z *zcodeClient) {
		t.Helper()
		file, err := os.OpenFile(filepath.Join(z.directory, "native-events.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { file.Close() })
		z.client = &nativeClient{directory: z.directory, messages: newNativeQueue(), eventsFile: file, hooks: nativeHooks{notification: z.notification}}
	}
	connect(z)

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	position := 0
	peak := 0
	for seq := 1; seq <= events; seq++ {
		feed(z, seq)
		if len(z.events) > peak {
			peak = len(z.events)
		}
		if len(z.events) == batch {
			position = zcodeDrainEvents(z, position)
			if len(z.events) != 0 {
				t.Fatalf("a drained buffer must compact to empty, got %d", len(z.events))
			}
		}
	}
	position = zcodeDrainEvents(z, position)
	if position != 0 || len(z.events) != 0 {
		t.Fatalf("final drain: position %d, len %d", position, len(z.events))
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	released := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	// z stays live through the measurement above (its emptiness is asserted
	// here), so the small growth measures the released stream, not a dead
	// client.
	if live := len(z.events); live != 0 {
		t.Fatalf("the released buffer must end empty, got %d", live)
	}
	if peak > batch {
		t.Fatalf("retained events peaked at %d, want <= %d", peak, batch)
	}
	if body := readTestFileBytes(t, filepath.Join(directory, "native-events.jsonl")); strings.Count(string(body), "\n") != events {
		t.Fatalf("native-events.jsonl lines = %d, want %d", strings.Count(string(body), "\n"), events)
	}

	// The append-only negative control advances the cursor without releasing
	// consumed slots, keeping the whole transcript reachable.
	retained := &zcodeClient{directory: t.TempDir(), identity: "s-1"}
	connect(retained)
	runtime.GC()
	runtime.ReadMemStats(&before)
	cursor := 0
	for seq := 1; seq <= events; seq++ {
		feed(retained, events+seq)
		if cursor < len(retained.events) {
			_ = jsondoc.Text(jsondoc.Get(retained.events[cursor], "sessionId"))
			cursor++
		}
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	kept := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	// The liveness twin of the released side: retained is read after the
	// measurement, so the growth really is the retained transcript.
	if got := len(retained.events); got != events {
		t.Fatalf("the retained pattern must keep every event, got %d", got)
	}
	if kept < 16<<20 {
		t.Fatalf("the retained pattern must hold the ~24MB transcript, heap grew %d bytes", kept)
	}
	if released > kept/2 {
		t.Fatalf("released growth %d bytes is not clearly below the retained %d bytes", released, kept)
	}
	t.Logf("1536 events x 16KB payloads: released pattern net heap change %d bytes, retained pattern %d",
		released, kept)
}

// TestZcodeValidateBindingAndVerifySource pins zcode's registry operations:
// the provider check and the complete original native and tool proof set.
func TestZcodeValidateBindingAndVerifySource(t *testing.T) {
	root := t.TempDir()
	node := filepath.Join(root, "node")
	script := filepath.Join(root, "zcode.cjs")
	for _, path := range []string{node, script} {
		if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	nodeProof, err := fileProofOf(node)
	if err != nil {
		t.Fatal(err)
	}
	scriptProof, err := fileProofOf(script)
	if err != nil {
		t.Fatal(err)
	}

	if err := registeredNativeImplementation(t, "zcode").validateBinding(decodeTestJSON(t, `{"provider": "dsh", "files": {}}`)); err == nil ||
		err.Error() != "HOST_BINDING: provider differs" {
		t.Fatalf("foreign provider: %v", err)
	}
	changed := map[string]any{"provider": "zcode", "files": map[string]any{
		node: map[string]any{"sha256": strings.Repeat("0", 64), "size": 1}}}
	if err := registeredNativeImplementation(t, "zcode").validateBinding(changed); err == nil ||
		err.Error() != "HOST_CHANGED: bound native executable/script changed: "+node {
		t.Fatalf("changed proof: %v", err)
	}
	valid := map[string]any{"provider": "zcode", "files": map[string]any{
		node: nodeProof, script: scriptProof}}
	if err := registeredNativeImplementation(t, "zcode").validateBinding(valid); err != nil {
		t.Fatalf("valid binding: %v", err)
	}

	directory := nativeSemanticToolFixture(t)
	peerSubmitSemantics(directory, map[string]any{"status": "PASS", "summary": "observed"})
	zcodeWriteEvidence(t, directory, `{"sessionId":"s-1","inputId":"in-1","selection":{}}`, zcodeSuccessEvents())
	receipt, err := zcodeObserve(directory, ExecutionServices{})
	if err != nil {
		t.Fatal(err)
	}
	proofs := jsondoc.Object(receipt["files"])
	if _, err := verifyNativeSource(directory, map[string]any{"provider": "zcode", "identity": "s-1", "files": proofs}, "zcode", ExecutionServices{}); err != nil {
		t.Fatalf("valid source: %v", err)
	}
	if _, err := verifyNativeSource(directory, map[string]any{"provider": "dsh", "identity": "s-1", "files": proofs}, "zcode", ExecutionServices{}); err == nil ||
		err.Error() != "NATIVE_BINDING: missing or different provider/identity" {
		t.Fatalf("foreign source: %v", err)
	}
	if _, err := verifyNativeSource(directory, map[string]any{"provider": "zcode", "identity": "s-1",
		"files": map[string]any{worker.ToolCallsFile: proofs[worker.ToolCallsFile]}}, "zcode", ExecutionServices{}); err == nil ||
		err.Error() != "EVIDENCE_MISSING: native source proofs absent" {
		t.Fatalf("short proof set: %v", err)
	}
}

// TestZcodeImplementationRouting pins the dispatch: zcode routes to its own
// adapter, an unknown provider reports the registered adapters.
func TestZcodeImplementationRouting(t *testing.T) {
	impl, err := nativeImplementationFor("zcode")
	if err != nil {
		t.Fatal(err)
	}
	if impl.program == nil || impl.execute == nil {
		t.Fatalf("zcode implementation = %+v", impl)
	}
	if _, err := nativeImplementationFor("ghost"); err == nil ||
		err.Error() != "UNSUPPORTED_NATIVE_HOST: ghost; execution adapters: dsh, zcode, claude, codex, workbuddy, cursor, devin" {
		t.Fatalf("unknown provider: %v", err)
	}
}

func TestZcodeSelectionEstablishmentTimesOut(t *testing.T) {
	for _, readback := range []bool{false, true} {
		t.Run(strconv.FormatBool(readback), func(t *testing.T) {
			steps := []peerStep{}
			if readback {
				steps = append(steps, peerStep{On: `"method":"session/read"`, Params: map[string]any{"sessionId": "s-1"}, Send: `{"id":"@ID@","result":{"session":{"sessionId":"s-1"},"settings":{}}}`})
			}
			executable, _ := startPeer(t, peerScript{Steps: steps})
			directory := t.TempDir()
			z, err := newZcodeClient(map[string]any{"executable": executable}, directory, directory, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer z.client.close()
			z.identity = "s-1"
			z.client.hooks.defaultTimeout = 200 * time.Millisecond
			started := time.Now()
			err = z.awaitSelection(map[string]any{})
			var blocked *blockedError
			if !errors.As(err, &blocked) || !blocked.host || blocked.model || !strings.Contains(err.Error(), "model readiness") || time.Since(started) > 2*time.Second {
				t.Fatalf("readback=%v elapsed=%v error=%v", readback, time.Since(started), err)
			}
		})
	}
}

func zcodeTestAccountRules(t *testing.T, catalogue string) map[string]any {
	t.Helper()
	rules, err := zcodeCatalogueAccountRules(catalogue)
	if err != nil {
		t.Fatal(err)
	}
	return rules
}
