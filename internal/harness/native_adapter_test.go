package harness

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"

	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
	"formal-gates/internal/mcp"
	"formal-gates/internal/settings"
)

func registeredNativeImplementation(t *testing.T, provider string) nativeImplementation {
	t.Helper()
	implementation, err := nativeImplementationFor(provider)
	if err != nil {
		t.Fatal(err)
	}
	return implementation
}

func TestNativeAdapterEntriesImplementWholeBoundary(t *testing.T) {
	seen := make(map[string]bool)
	for _, entry := range host.RegisteredAdapters() {
		capability, ok := entry.(nativeCapability)
		if !ok {
			continue
		}
		provider := capability.HostDescriptor().InstallName
		if seen[provider] {
			t.Fatalf("duplicate provider %s", provider)
		}
		seen[provider] = true
		adapter := capability.nativeBoundary()
		if adapter.provider != provider || adapter.program == nil || adapter.verifySource == nil || adapter.verifyStart == nil || adapter.observe == nil || adapter.execute == nil {
			t.Fatalf("incomplete provider %s", provider)
		}
	}

}

func TestNativeAdapterRegistrationRoutesExecutionAndRecovery(t *testing.T) {
	if os.Getenv("FORMAL_GATES_NATIVE_PEER") == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestNativeAdapterRegistrationRoutesExecutionAndRecovery$", "-test.timeout=0", "-test.v")
		cmd.Env = append(os.Environ(), "FORMAL_GATES_NATIVE_PEER=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("registered platform: %s %v", out, err)
		}
		return
	}
	directory := t.TempDir()
	calls := []string{}
	entry := nativePlatform{Descriptor: &host.Descriptor{ID: "native-peer", Installable: true, InstallName: "native-peer", Aliases: []string{"native-peer-alias"}, Configuration: []host.ConfigField{host.StringConfig("native-peerExecutable", "x")}}}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	source := map[string]any{"session": "session-identity"}
	process := map[string]any{"exit_code": 0, "error": ""}
	interactions := nativeInteractionSpecs{{
		method:  "peer/input",
		project: nativeElicitationProjection,
		requestID: func(_ map[string]any, id any) (string, error) {
			return jsondoc.Text(id), nil
		},
		summary: func(params map[string]any) string { return jsondoc.Text(params["message"]) },
		options: func(map[string]any) any { return nativeDecisionOptions([]any{"accept", "cancel"}) },
		body:    func(params map[string]any) map[string]any { return params },
		reply:   nativeElicitationReply,
	}}
	entry.implementation = nativeImplementation{
		interactionSpec: interactions.lookup,
		nativePaths: nativePaths{
			provider: "native-peer",
			program: func(native map[string]string) (nativeFound, error) {
				if !reflect.DeepEqual(native, map[string]string{"native-peerExecutable": "selected-input", "unselectedExecutable": "unselected-input"}) {
					t.Fatal("resolver input differs", native)
				}
				calls = append(calls, "resolve")
				return nativeFound{"native-peerExecutable": {executable, "source-output"}}, nil
			},
			bind: func(_ map[string]string, binding map[string]any) error {
				calls = append(calls, "bind")
				binding["identity"] = "binary-identity"
				return nil
			},
		},
		verifySource: func(dir string, got any, _ ExecutionServices) (*nativeSubmission, error) {
			if dir != directory || !reflect.DeepEqual(got, source) {
				t.Fatalf("source = %s %#v", dir, got)
			}
			calls = append(calls, "verify")
			return nil, nil
		},
		verifyStart: func(request, acknowledgement any, identity string) error {
			if jsondoc.Get(request, "prompt") != "exact prompt" || acknowledgement != "native-ack" || identity != "session-identity" {
				t.Fatalf("start = %#v %#v %s", request, acknowledgement, identity)
			}
			calls = append(calls, "start")
			return nil
		},
		observe: func(dir string, services ExecutionServices) (map[string]any, error) {
			if dir != directory {
				t.Fatalf("observed directory = %s", dir)
			}
			calls = append(calls, "observe")
			return source, nil
		},
		execute: func(got any, dir string, probe bool, services ExecutionServices) (map[string]any, error) {
			if dir != directory || !probe || jsondoc.Get(got, "prompt") != "exact prompt" {
				t.Fatalf("execute input = %#v %s %v", got, dir, probe)
			}
			calls = append(calls, "execute")
			return source, nil
		},
	}
	if err := registerNativePlatform(entry.Descriptor, entry.implementation); err != nil {
		t.Fatal(err)
	}
	frozen, err := settings.Freeze("native-peer-alias", settings.Effective{Values: settings.Values{Native: map[string]string{"native-peerExecutable": "selected-input", "unselectedExecutable": "unselected-input"}}, Sources: map[string]string{"native-peerExecutable": "default"}})
	if err != nil || frozen.Values.Native["native-peerExecutable"] != executable || frozen.Values.Native["unselectedExecutable"] != "unselected-input" || frozen.Sources["native-peerExecutable"] != "source-output" {
		t.Fatal("registered resolver differs", frozen, err)
	}
	adapter, err := nativeImplementationFor("native-peer")
	if err != nil {
		t.Fatal(err)
	}
	binding, err := adapter.binding(frozen.Values)
	if err != nil || binding["identity"] != "binary-identity" || jsondoc.Get(binding["launch"], "executable") != executable {
		t.Fatalf("binding = %#v %v", binding, err)
	}
	raw := func(v any) json.RawMessage {
		data, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	if err := adapter.validateBinding(binding); err != nil {
		t.Fatal(err)
	}
	if _, err := adapter.verifySource(directory, source, ExecutionServices{}); err != nil {
		t.Fatal(err)
	}
	request := map[string]any{"provider": "native-peer", "binding": binding, "prompt": "exact prompt", "probe": true}
	if err := adapter.verifyStart(request, "native-ack", "session-identity"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "native-request.json"), raw(request), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := runNativeJob(directory, ExecutionServices{})
	if err != nil || !reflect.DeepEqual(got, source) {
		t.Fatalf("execute = %#v %v", got, err)
	}
	got, err = adapter.reconcile(directory, process, ExecutionServices{})
	if err != nil || !reflect.DeepEqual(got, source) {
		t.Fatalf("reconcile = %#v %v", got, err)
	}
	if !reflect.DeepEqual(calls, []string{"resolve", "bind", "verify", "start", "execute", "observe"}) {
		t.Fatalf("boundary calls = %v", calls)
	}
	f := newAnswerReceiptFixture(t, entry.InstallName)
	f.client.hooks.interactions = interactions
	params := jsondoc.Object(decodeTestJSON(t, `{"message":"Original input?","requestedSchema":{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"]}}`))
	if err := f.client.answerReverse(map[string]any{"id": "original-frame", "method": "peer/input", "params": params}); err != nil {
		t.Fatal(err)
	}
	changed, err := RelayNativeInteractions(f.run, "original-host", nil, func(value any) error {
		form := value.(*mcp.Form)
		if form.Message != "Original input?" || jsondoc.Get(jsondoc.Get(form.RequestedSchema["properties"], "answer"), "type") != "string" {
			t.Fatal("original peer form changed", form)
		}
		form.Action, form.Content = "accept", json.RawMessage(`{"answer":"exact peer answer"}`)
		return nil
	}, nil)
	if err != nil || !changed || !f.client.deliverOneAnswer() {
		t.Fatal("registered peer interaction did not reach its original sender", changed, err)
	}
	if got := mustCanonical(t, decodeTestJSON(t, f.sent.String())); got != `{"id":"original-frame","result":{"action":"accept","content":{"answer":"exact peer answer"}}}` {
		t.Fatal("original peer reply changed", got)
	}
}
