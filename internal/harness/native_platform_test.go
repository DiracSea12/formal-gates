package harness

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
	"formal-gates/internal/settings"
)

// The local platform binds real subprocess output and creation identity through
// the same registered object used by configuration, lifecycle and metering.
func TestNativePlatformRegistrationCarriesAllPublicCapabilities(t *testing.T) {
	if os.Getenv("FORMAL_GATES_PLATFORM_PEER") == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestNativePlatformRegistrationCarriesAllPublicCapabilities$", "-test.timeout=0", "-test.v")
		cmd.Env = append(os.Environ(), "FORMAL_GATES_PLATFORM_PEER=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("public platform: %s %v", out, err)
		}
		t.Logf("registered public capability facts:\n%s", out)
		return
	}
	root, home := resolveNativePath(t.TempDir()), t.TempDir()
	binary := filepath.Join(root, "peer")
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	version := 1
	valueKey := func() string {
		if version == 2 {
			return "answer"
		}
		return "value"
	}
	writePeer := func() {
		t.Helper()
		build := exec.Command("go", "build", "-ldflags", fmt.Sprintf("-X main.valueKey=%s -X main.version=%d", valueKey(), version), "-o", binary, filepath.Join("testdata", "native_platform_peer.go"))
		if output, err := build.CombinedOutput(); err != nil {
			t.Fatalf("build native platform peer: %v %s", err, output)
		}
	}
	writePeer()
	decode := func(directory string) (map[string]any, error) {
		value, err := readJSONFile(filepath.Join(directory, "stdout.log"))
		if err != nil {
			return nil, err
		}
		return value.(map[string]any), nil
	}
	descriptor := &host.Descriptor{ID: "native-platform-peer", InstallName: "native-platform-peer", Aliases: []string{"peer-alias"}, Installable: true, Configuration: []host.ConfigField{host.StringConfig("native-platform-peerExecutable", binary)}}
	descriptor.ReadUsage = func(reader io.Reader) (host.Usage, error) {
		var value map[string]any
		if err := json.NewDecoder(reader).Decode(&value); err != nil {
			return host.Usage{}, err
		}
		if value[valueKey()] == nil {
			return host.Usage{}, fmt.Errorf("peer output format differs")
		}
		return host.Usage{InputCacheMissTokens: int64(value["input"].(float64)), OutputTokens: int64(value["output"].(float64))}, nil
	}
	implementation := nativeImplementation{
		nativePaths: nativePaths{provider: "native-platform-peer", program: func(native map[string]string) (nativeFound, error) {
			path, err := exec.LookPath(native["native-platform-peerExecutable"])
			return nativeFound{"native-platform-peerExecutable": {resolveNativePath(path), "configured"}}, err
		}},
		verifyStart: func(request, ack any, identity string) error {
			if jsondoc.Get(ack, "identity") != identity || jsondoc.Get(ack, valueKey()) != jsondoc.Get(request, "prompt") {
				return fmt.Errorf("peer acknowledgement differs")
			}
			return nil
		},
		verifySource: func(directory string, source any, _ ExecutionServices) (*nativeSubmission, error) {
			actual, err := decode(directory)
			if err != nil {
				return nil, err
			}
			if !reflect.DeepEqual(actual, source) {
				return nil, fmt.Errorf("peer source differs from original output")
			}
			return nil, nil
		},
		observe: func(directory string, _ ExecutionServices) (map[string]any, error) { return decode(directory) },
		execute: func(request any, directory string, probe bool, services ExecutionServices) (map[string]any, error) {
			if probe {
				return map[string]any{"protocol": version}, nil
			}
			command := exec.Command(jsondoc.Text(jsondoc.Get(jsondoc.Get(jsondoc.Get(request, "binding"), "launch"), "executable")), jsondoc.Text(jsondoc.Get(request, "prompt")))
			command.Dir = root
			var stdout, stderr bytes.Buffer
			command.Stdout = &stdout
			command.Stderr = &stderr
			if err := command.Run(); err != nil {
				return nil, err
			}
			for name, body := range map[string][]byte{"stdout.log": stdout.Bytes(), "stderr.log": stderr.Bytes()} {
				if err := os.WriteFile(filepath.Join(directory, name), body, 0600); err != nil {
					return nil, err
				}
			}
			if err := writeAtomicJSON(filepath.Join(directory, "exit.json"), map[string]any{"exit_code": 0}); err != nil {
				return nil, err
			}
			source, err := decode(directory)
			if err != nil {
				return nil, err
			}
			if err := writeAtomicJSON(filepath.Join(directory, "identity.json"), map[string]any{"identity": source["identity"], "workspace": root, "acknowledgement": source}); err != nil {
				return nil, err
			}
			return nil, nil
		},
	}
	// No other registry or core file needs an entry for this platform.
	if err := registerNativePlatform(descriptor, implementation); err != nil {
		t.Fatal(err)
	}
	original, err := host.LookupAdapter("peer-alias")
	if err != nil || original.HostDescriptor() != descriptor {
		t.Fatal("registration copied descriptor", err)
	}
	if err := os.MkdirAll(filepath.Join(root, ".gates"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := writeAtomicJSON(filepath.Join(root, ".gates", "config.json"), map[string]any{"native-platform-peerExecutable": binary}); err != nil {
		t.Fatal(err)
	}
	effective, err := settings.Load(root, home)
	if err != nil || effective.Values.Native["native-platform-peerExecutable"] != binary {
		t.Fatal("public configuration", effective, err)
	}
	frozen, err := settings.Freeze(descriptor.InstallName, effective)
	if err != nil {
		t.Fatal("selected native path freeze", err)
	}
	binding, err := NativeBinding(descriptor.InstallName, frozen.Values)
	if err != nil || jsondoc.Get(binding["launch"], "executable") != binary {
		t.Fatal("configured native capture", binding, err)
	}
	run := func(prompt string, probe bool) (string, map[string]any) {
		t.Helper()
		directory := t.TempDir()
		request := map[string]any{"provider": descriptor.InstallName, "binding": binding, "prompt": prompt, "workspace": root, "probe": probe}
		if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
			t.Fatal(err)
		}
		var errors bytes.Buffer
		if code := RunNative(directory, &errors, ExecutionServices{}); code != 0 {
			t.Fatalf("native public run %d: %s", code, &errors)
		}
		if probe {
			return directory, nil
		}
		source, err := NativeJobSource(descriptor.InstallName, directory, ExecutionServices{})
		if err != nil {
			t.Fatal(err)
		}
		actualIdentity, err := NativeStartEvidence(descriptor.InstallName, directory, ExecutionServices{})
		if err != nil || !strings.HasPrefix(actualIdentity, "peer-session-") {
			t.Fatal("original creation identity", actualIdentity, err)
		}
		if source[valueKey()] != prompt || source["identity"] != actualIdentity {
			t.Fatal("different request lost its original output", source)
		}
		stderr, err := os.ReadFile(filepath.Join(directory, "stderr.log"))
		if err != nil || string(stderr) != "stderr-"+prompt+"\n" {
			t.Fatal("original stderr", string(stderr), err)
		}
		usage, err := parseUsageFiles("peer-alias", filepath.Join(directory, "stdout.log"))
		if err != nil || usage.InputCacheMissTokens != int64(len(prompt)) || usage.OutputTokens != int64(version) {
			t.Fatal("original metering", usage, err)
		}
		if err := os.Remove(filepath.Join(directory, "source.json")); err != nil {
			t.Fatal(err)
		}
		recovered, err := NativeJobSource(descriptor.InstallName, directory, ExecutionServices{})
		if err != nil || !reflect.DeepEqual(source, recovered) {
			t.Fatal("lost response changed source", recovered, err)
		}
		return directory, source
	}
	run("capability-probe", true)
	first, one := run("alpha", false)
	_, two := run("different-output", false)
	if reflect.DeepEqual(one, two) {
		t.Fatal("fixture hides different native requests")
	}
	if _, err := NativeBinding("unknown-platform", settings.Values{}); err == nil {
		t.Fatal("unknown execution capability accepted")
	}
	if _, err := parseUsageFiles("cursor", filepath.Join(first, "stdout.log")); err == nil {
		t.Fatal("missing usage capability fabricated")
	}
	// A format update modifies this adapter and its native protocol only.
	version = 2
	writePeer()
	if binding, err = NativeBinding(descriptor.InstallName, frozen.Values); err != nil {
		t.Fatal(err)
	}
	_, updated := run("updated-format", false)
	if updated["value"] != nil || updated["answer"] != "updated-format" {
		t.Fatal("updated protocol not used", updated)
	}
	if current, err := host.LookupAdapter(descriptor.ID); err != nil || current != original {
		t.Fatal("update requires another registration", current, err)
	}
}
