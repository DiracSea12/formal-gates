package harness

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	proofcodec "formal-gates/internal/harness/proof"
	"formal-gates/internal/jsondoc"
)

// The process peer exits on EOF. Its real claim, streams and exit receipt
// distinguish a stopped resource owner from a live or unobservable owner.
func nativeResourceOwner(t *testing.T, directory string, exitCode int) func() {
	t.Helper()
	request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := writeAtomicJSON(filepath.Join(directory, "request.json"), request); err != nil {
		t.Fatal(err)
	}
	digest, err := jsondoc.CanonicalDigest(request)
	if err != nil {
		t.Fatal(err)
	}
	child := exec.Command(os.Args[0], "-test.run=^TestNativeResourceProcessPeer$")
	child.Env = append(os.Environ(), "FORMAL_GATES_NATIVE_RESOURCE_EXIT="+strconv.Itoa(exitCode))
	input, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	streams := map[string]*os.File{}
	for _, name := range []string{"stdout.log", "stderr.log"} {
		file, err := os.Create(filepath.Join(directory, name))
		if err != nil {
			t.Fatal(err)
		}
		streams[name] = file
	}
	child.Stdout, child.Stderr = streams["stdout.log"], streams["stderr.log"]
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	finish := func() {
		once.Do(func() {
			input.Close()
			waitErr := child.Wait()
			if child.ProcessState.ExitCode() != exitCode {
				t.Errorf("resource owner exit=%d want=%d error=%v", child.ProcessState.ExitCode(), exitCode, waitErr)
			}
			proofs := map[string]any{}
			for name, file := range streams {
				file.Close()
				proof, err := fileProofOf(filepath.Join(directory, name))
				if err != nil {
					t.Error(err)
				}
				proofs[name] = proof
			}
			errorText := ""
			if waitErr != nil {
				errorText = waitErr.Error()
			}
			if err := writeAtomicJSON(filepath.Join(directory, "exit.json"), map[string]any{"exit_code": child.ProcessState.ExitCode(), "error": errorText, "request_digest": digest, "streams": proofs}); err != nil {
				t.Error(err)
			}
		})
	}
	t.Cleanup(finish)
	created, ok := proofcodec.ProcessCreationTime(child.Process.Pid)
	if !ok {
		t.Fatal("original resource owner creation time is unavailable")
	}
	if err := writeAtomicJSON(filepath.Join(directory, "process.json"), map[string]any{"pid": child.Process.Pid, "pgid": child.Process.Pid, "started_at": float64(created.UnixNano()) / 1e9, "request_digest": digest, "child_start_attempted": true}); err != nil {
		t.Fatal(err)
	}
	return finish
}

func TestNativeResourceProcessPeer(t *testing.T) {
	value := os.Getenv("FORMAL_GATES_NATIVE_RESOURCE_EXIT")
	if value == "" {
		return
	}
	code, err := strconv.Atoi(value)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, os.Stdin)
	if code != 0 {
		os.Exit(code)
	}
}

func nativeResourceFixture(t *testing.T, provider string) (string, string) {
	t.Helper()
	directory := nativeSemanticToolFixture(t)
	request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	jsondoc.Object(request)["provider"] = provider
	workspace := resolveNativePath(jsondoc.Text(jsondoc.Get(request, "workspace")))
	jsondoc.Object(request)["workspace"] = workspace
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	binding, err := buildCaptureBinding(provider, map[string]any{"executable": executable})
	if err != nil {
		t.Fatal(err)
	}
	jsondoc.Object(request)["binding"] = binding
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
		t.Fatal(err)
	}
	identity := "548b40a6-ef02-4a32-b9fb-ff40c196553d"
	process := map[string]any{"exit_code": 0, "error": ""}
	source := map[string]any{"sessionId": identity, "workspace": workspace, "process": process}
	init := map[string]any{"type": "system", "subtype": "init", "session_id": identity}
	result := map[string]any{"type": "result", "subtype": "success", "is_error": false, "session_id": identity}
	var resource string
	if provider == "cursor" {
		resource, err = os.MkdirTemp("", "formal-gates-cursor-")
		snapshot := map[string]any{"model": map[string]any{"modelId": "native-model", "displayName": "Native model"}, "selectedModel": map[string]any{"modelId": "native-model", "parameters": []any{}}}
		selection, selectionErr := cursorCheckSelection(request, snapshot)
		if selectionErr != nil {
			t.Fatal(selectionErr)
		}
		config := resolveNativePath(t.TempDir())
		source["native_config"], source["native_store"] = config, cursorStore(config, workspace, identity)
		source["native_selection"], source["selection"], source["pluginRoot"] = snapshot, selection, resource
		init["cwd"], init["model"] = workspace, "Native model"
		result["request_id"] = "native-" + identity
	} else {
		base := filepath.Join(os.TempDir(), "formal-gates-workbuddy")
		if err := os.MkdirAll(base, 0700); err != nil {
			t.Fatal(err)
		}
		resource, err = os.MkdirTemp(base, "invocation-")
		source["nativeWorkspace"] = resource
		source["selection"] = map[string]any{"model": nil, "reasoning_effort": nil}
		init["cwd"], result["uuid"] = resource, "native-"+identity
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(resource) })
	if err := writeAtomicJSON(filepath.Join(directory, "native-source.json"), source); err != nil {
		t.Fatal(err)
	}
	var events bytes.Buffer
	for _, event := range []any{init, result} {
		if err := json.NewEncoder(&events).Encode(event); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(directory, "native-events.jsonl"), events.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeAtomicJSON(filepath.Join(directory, "identity.json"), map[string]any{"provider": provider, "identity": identity, "workspace": workspace, "acknowledgement": init}); err != nil {
		t.Fatal(err)
	}
	if provider == "cursor" {
		if _, err := cursorSource(directory); err != nil {
			t.Fatalf("invalid native fixture: %v; source=%v", err, source)
		}
	}
	return directory, resource
}

func TestStoppedNativeResourcesRetireAfterRejectedResult(t *testing.T) {
	for _, provider := range []string{"cursor", "workbuddy"} {
		for _, exitCode := range []int{0, 7} {
			t.Run(provider+"/exit="+strconv.Itoa(exitCode), func(t *testing.T) {
				directory, resource := nativeResourceFixture(t, provider)
				finish := nativeResourceOwner(t, directory, exitCode)
				finish()
				if !NativeJobStopped(directory) {
					t.Fatal("original process boundary was not proved stopped")
				}
				original := readTestFileBytes(t, filepath.Join(directory, "native-source.json"))
				for range 2 {
					_, err := NativeJobSource(provider, directory, ExecutionServices{})
					if !errors.Is(err, ErrSemanticSubmissionMissing) {
						t.Fatalf("semantic rejection was not retained: %v", err)
					}
					if _, err := os.Stat(resource); !os.IsNotExist(err) {
						t.Fatalf("stopped rejected invocation retained its resource: %v", err)
					}
					if !bytes.Equal(original, readTestFileBytes(t, filepath.Join(directory, "native-source.json"))) {
						t.Fatal("resource retirement changed the original native payload")
					}
				}
			})
		}
	}
}

func TestNativeResourcesRequireStoppedOwner(t *testing.T) {
	for _, provider := range []string{"cursor", "workbuddy"} {
		for _, ownership := range []string{"unobserved", "active", "unproved-exit"} {
			t.Run(provider+"/"+ownership, func(t *testing.T) {
				directory, resource := nativeResourceFixture(t, provider)
				if ownership != "unobserved" {
					finish := nativeResourceOwner(t, directory, 0)
					if ownership == "unproved-exit" {
						finish()
						if err := os.Remove(filepath.Join(directory, "exit.json")); err != nil {
							t.Fatal(err)
						}
					}
				}
				if NativeJobStopped(directory) {
					t.Fatal("fixture incorrectly proves a stopped invocation")
				}
				if _, err := NativeJobSource(provider, directory, ExecutionServices{}); err == nil {
					t.Fatal("unproved semantic result was accepted")
				}
				if ownership == "unproved-exit" {
					if err := StopNativeJob(directory); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := os.Stat(resource); err != nil {
					t.Fatalf("unresolved invocation resource was removed: %v", err)
				}
			})
		}
	}
}

func TestStoppedCursorResourcesRetireAfterAcceptedResult(t *testing.T) {
	directory, resource := nativeResourceFixture(t, "cursor")
	peerSubmitSemantics(directory, map[string]any{"submitted": true})
	nativeResourceOwner(t, directory, 0)()
	var original map[string]any
	for range 2 {
		source, err := NativeJobSource("cursor", directory, ExecutionServices{})
		if err != nil {
			t.Fatal(err)
		}
		if original != nil && !jsondoc.ValuesEqual(source, original) {
			t.Fatal("resource retirement changed the original accepted result")
		}
		original = source
		if _, err := os.Stat(resource); !os.IsNotExist(err) {
			t.Fatalf("accepted stopped invocation retained its resource: %v", err)
		}
		answer, _, identity, err := NativeResultEvidence("cursor", directory, source, ExecutionServices{})
		if err != nil || string(answer) != `{"submitted":true}` || identity != source["identity"] {
			t.Fatalf("retirement invalidated original semantic evidence: %s %s %v", answer, identity, err)
		}
	}
}

func TestStoppedNativeCancellationRetiresOnlyItsResources(t *testing.T) {
	for _, provider := range []string{"cursor", "workbuddy"} {
		t.Run(provider, func(t *testing.T) {
			directory, resource := nativeResourceFixture(t, provider)
			_, other := nativeResourceFixture(t, provider)
			nativeResourceOwner(t, directory, 0)()
			for range 2 {
				if err := StopNativeJob(directory); err != nil {
					t.Fatal(err)
				}
				if _, err := os.Stat(resource); !os.IsNotExist(err) {
					t.Fatalf("stopped invocation retained its resource: %v", err)
				}
				if _, err := os.Stat(other); err != nil {
					t.Fatalf("another invocation lost its resource: %v", err)
				}
			}
		})
	}
}

func TestNativeResourceCleanupPreservesSemanticFailure(t *testing.T) {
	directory, _ := nativeResourceFixture(t, "cursor")
	source, err := readJSONFile(filepath.Join(directory, "native-source.json"))
	if err != nil {
		t.Fatal(err)
	}
	workspace := jsondoc.Text(jsondoc.Get(source, "workspace"))
	jsondoc.Object(source)["pluginRoot"] = workspace
	if err := writeAtomicJSON(filepath.Join(directory, "native-source.json"), source); err != nil {
		t.Fatal(err)
	}
	nativeResourceOwner(t, directory, 0)()
	_, err = NativeJobSource("cursor", directory, ExecutionServices{})
	if !errors.Is(err, ErrSemanticSubmissionMissing) || !strings.Contains(err.Error(), "CURSOR_CLEANUP") {
		t.Fatalf("cleanup replaced the original semantic failure: %v", err)
	}
	if _, err := os.Stat(workspace); err != nil {
		t.Fatalf("cleanup removed the business workspace: %v", err)
	}
}
