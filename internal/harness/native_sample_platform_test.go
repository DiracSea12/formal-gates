package harness

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
	"formal-gates/internal/settings"
)

// The sample platform is what a new platform brings: a host descriptor, one
// declaration and the functions that speak its protocol. Its host keeps each
// session as a file and answers create, resume and turn.

var sampleDescriptor = host.Descriptor{ID: "sample", InstallName: "sample", Installable: true,
	Configuration: []host.ConfigField{host.ExecutableConfig("sampleExecutable", ""), host.StringConfig("sampleHome", "")}}

var sampleNative = nativeImplementation{
	nativePaths: samplePaths,
	options:     []nativeOptionRule{{name: "tone", words: []string{"plain", "formal"}}},
	commands: []platformCommand{
		{name: "sample-tool-permission", arguments: 1, usage: "harness sample-tool-permission requires the original job directory", run: sampleToolPermission},
	},
	execute:      sampleExecute,
	observe:      sampleObserve,
	verifyStart:  acpVerifyStart,
	continuation: sampleContinuation,
	cleanup:      sampleCleanup,
}

var samplePaths = nativePaths{
	provider: "sample", program: sampleProgram,
	settings: []nativeSetting{{name: "sampleSessions", variable: "SAMPLE_SESSIONS", directory: ".sample"}},
}

func sampleProgram(native map[string]string) (nativeFound, error) {
	path, source, err := nativeExecutablePath(native["sampleExecutable"])
	return nativeFound{"sampleExecutable": {path, source}}, err
}

func sampleToolPermission(args []string, _ io.Reader, out, _ io.Writer, _ ExecutionServices) int {
	fmt.Fprintln(out, args[0])
	return 0
}

func sampleExecute(request any, directory string, probe bool, services ExecutionServices) (map[string]any, error) {
	dispatch, err := newNativeDispatch(request, directory, samplePaths.capture)
	if err != nil {
		return nil, err
	}
	if probe {
		return map[string]any{"provider": "sample", "executable": dispatch.executable, "model_calls": 0}, nil
	}
	dispatch.environment[sampleRole] = "host"
	client, err := newNativeClientWithEnv(nativeHooks{transportPrefix: "SAMPLE", requestPrefix: "SAMPLE"},
		[]string{dispatch.executable}, dispatch.workspace, directory, dispatch.environment)
	if err != nil {
		return nil, err
	}
	defer client.close()
	open, session := "session/create", map[string]any{}
	if continued := jsondoc.Get(jsondoc.Get(request, "continuation"), "payload"); continued != nil {
		open, session = "session/resume", jsondoc.Object(continued)
	}
	acknowledgement, err := client.request(open, session)
	if err != nil {
		return nil, err
	}
	identity := jsondoc.Get(acknowledgement, "sessionId")
	for name, value := range map[string]any{
		"identity.json":      map[string]any{"identity": identity, "workspace": dispatch.workspace, "acknowledgement": acknowledgement},
		"native-source.json": map[string]any{"sessionId": identity, "scratch": jsondoc.Get(acknowledgement, "scratch")},
	} {
		if err := writeAtomicJSON(filepath.Join(directory, name), value); err != nil {
			return nil, err
		}
	}
	_, err = client.request("session/turn", map[string]any{"sessionId": identity, "prompt": jsondoc.Get(request, "prompt"), "tone": requestOption(request, "tone"), "job": directory})
	return nil, err
}

func sampleObserve(directory string, services ExecutionServices) (map[string]any, error) {
	source, err := readJSONFile(filepath.Join(directory, "native-source.json"))
	if err != nil {
		return nil, err
	}
	var turn any
	if err := forEachNativeEvent(directory, func(frame any) error {
		if id := jsondoc.Get(jsondoc.Get(frame, "result"), "turnId"); id != nil {
			turn = id
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if turn == nil {
		return nil, &blockedError{message: "SAMPLE_RESULT: the completed turn is missing"}
	}
	submission, err := writeSubmittedAnswer(directory, "", services)
	if err != nil {
		return nil, err
	}
	return submission.evidenceSource(directory, "sample", jsondoc.Get(source, "sessionId"), map[string]any{"native_turn": turn}, services)
}

func sampleContinuation(_, identity string) (workflow.NativeHandle, error) {
	payload, err := json.Marshal(map[string]any{"sessionId": identity})
	return workflow.NativeHandle{Provider: "sample", Payload: payload}, err
}

func sampleCleanup(directory string) error {
	source, err := readJSONFile(filepath.Join(directory, "native-source.json"))
	if err != nil {
		return err
	}
	return os.RemoveAll(jsondoc.Text(jsondoc.Get(source, "scratch")))
}

// sampleRole names the part this test binary plays when it is started as one
// of the sample platform's processes.
const sampleRole = "FORMAL_GATES_SAMPLE_ROLE"

func registerSamplePlatform() {
	if err := registerNativePlatform(&sampleDescriptor, sampleNative); err != nil {
		panic(err)
	}
}

// sampleProcess is one process of the platform: its host, or the program that
// supervises and runs its jobs.
func sampleProcess(role string) int {
	registerSamplePlatform()
	if role == "host" {
		return sampleHost()
	}
	return RunCommand(os.Args[2:], os.Stdin, os.Stdout, os.Stderr, sampleServices)
}

var sampleServices = ExecutionServices{AdmitWorkspace: nativeToolAdmission}

func sampleHost() int {
	sessions := os.Getenv("SAMPLE_SESSIONS")
	input := bufio.NewScanner(os.Stdin)
	for input.Scan() {
		frame, err := jsondoc.Decode(input.Bytes())
		if err != nil {
			panic(err)
		}
		params := jsondoc.Get(frame, "params")
		session := nativeSelectionString(jsondoc.Get(params, "sessionId"))
		result := map[string]any{"sessionId": session}
		switch jsondoc.Get(frame, "method") {
		case "session/create", "session/resume":
			if session == "" {
				file, err := os.CreateTemp(sessions, "session-")
				if err != nil {
					panic(err)
				}
				file.Close()
				result["sessionId"] = filepath.Base(file.Name())
			} else if _, err := os.Stat(filepath.Join(sessions, session)); err != nil {
				panic(err)
			}
			if result["scratch"], err = os.MkdirTemp(sessions, "scratch-"); err != nil {
				panic(err)
			}
		case "session/turn":
			history, err := os.OpenFile(filepath.Join(sessions, session), os.O_APPEND|os.O_WRONLY, 0600)
			if err != nil {
				panic(err)
			}
			fmt.Fprintln(history, jsondoc.Get(params, "tone"), jsondoc.Get(params, "prompt"))
			history.Close()
			call := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"submit_semantics","arguments":{"findings":[]}}}`
			if code := NativeTools(jsondoc.Text(jsondoc.Get(params, "job")), strings.NewReader(call), io.Discard, os.Stderr, sampleServices); code != 0 {
				return code
			}
			result["turnId"] = "turn-" + jsondoc.Text(jsondoc.Get(params, "prompt"))
		}
		body, err := json.Marshal(map[string]any{"id": jsondoc.Get(frame, "id"), "result": result})
		if err != nil {
			panic(err)
		}
		fmt.Println(string(body))
	}
	return 0
}

// One declaration and one registration carry a new platform through dispatch,
// continuation, recovery and cleanup.
func TestSamplePlatform(t *testing.T) {
	const inner = "FORMAL_GATES_SAMPLE_TEST"
	if os.Getenv(inner) == "" {
		command := exec.Command(os.Args[0], "-test.run=^TestSamplePlatform$", "-test.timeout=0", "-test.v")
		command.Env = append(os.Environ(), inner+"=1")
		if out, err := command.CombinedOutput(); err != nil {
			t.Fatalf("sample platform: %s %v", out, err)
		}
		return
	}
	registerSamplePlatform()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	workspace, home := resolveNativePath(t.TempDir()), resolveNativePath(t.TempDir())
	sessions := filepath.Join(home, ".sample")
	if err := os.Mkdir(sessions, 0700); err != nil {
		t.Fatal(err)
	}
	frozen, err := settings.Freeze("sample", settings.Effective{Values: settings.Values{Native: map[string]string{"sampleExecutable": executable, "sampleHome": home}}})
	if err != nil {
		t.Fatal(err)
	}
	binding, err := NativeBinding("sample", frozen.Values)
	if err != nil {
		t.Fatal(err)
	}

	dispatch := func(prompt string, options map[string]any, continuation any) (directory string, code int) {
		t.Helper()
		directory = resolveNativePath(t.TempDir())
		pending := workflow.PendingAction{ActionID: "original-action", AttemptID: "original-attempt"}
		input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: "engine.review.worker.v3", Provider: "sample", Pending: pending,
			Review: &workflow.WorkerReviewInput{Action: review.ProductReview, RequirementRevision: "confirmed"}}
		material := filepath.Join(directory, "material.json")
		if err := writeAtomicJSON(material, worker.Material{Input: input, ReadOnly: true}); err != nil {
			t.Fatal(err)
		}
		engine := map[string]any{"execution": sourceExecutionFixture(directory), "workerMaterial": map[string]any{"path": material, "actionId": pending.ActionID, "attemptId": pending.AttemptID}}
		request := map[string]any{"provider": "sample", "binding": binding, "workspace": workspace, "read_only": true, "prompt": prompt, "options": options, "engine": engine}
		if continuation != nil {
			request["continuation"] = continuation
		}
		if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
			t.Fatal(err)
		}
		writeRequest(t, directory, map[string]any{"kind": "native", "argv": []any{executable, "harness", "native", directory}, "cwd": workspace, "engine": engine})
		supervisor := exec.Command(executable, "harness", "supervise", directory)
		supervisor.Env = append(os.Environ(), sampleRole+"=harness")
		if out, err := supervisor.CombinedOutput(); err != nil {
			t.Fatalf("supervise: %s %v", out, err)
		}
		exit, err := readJSONFile(filepath.Join(directory, "exit.json"))
		if err != nil {
			t.Fatal(err)
		}
		return directory, intOf(jsondoc.Get(exit, "exit_code"))
	}
	source := func(directory string) map[string]any {
		t.Helper()
		value, err := NativeJobSource("sample", directory, ExecutionServices{})
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	history := func(session any) string {
		t.Helper()
		return readTestFile(t, filepath.Join(sessions, jsondoc.Text(session)))
	}

	first, code := dispatch("first", map[string]any{"tone": "formal"}, nil)
	if code != 0 {
		t.Fatal("dispatch failed", readTestFile(t, filepath.Join(first, "stderr.log")))
	}
	native, err := readJSONFile(filepath.Join(first, "native-source.json"))
	if err != nil {
		t.Fatal(err)
	}
	scratch := jsondoc.Text(jsondoc.Get(native, "scratch"))
	if _, err := os.Stat(scratch); err != nil {
		t.Fatal("the running job lost its scratch directory", err)
	}
	original := source(first)
	identity, err := NativeStartEvidence("sample", first, ExecutionServices{})
	if err != nil || original["identity"] != identity || original["native_turn"] != "turn-first" || history(identity) != "formal first\n" {
		t.Fatal("dispatch lost its session, turn or option", original, identity, err)
	}
	if _, err := os.Stat(scratch); !os.IsNotExist(err) {
		t.Fatal("the finished job kept its scratch directory", err)
	}

	if err := os.Remove(filepath.Join(first, "source.json")); err != nil {
		t.Fatal(err)
	}
	if recovered := source(first); !jsondoc.ValuesEqual(recovered, original) || history(identity) != "formal first\n" {
		t.Fatal("recovery changed the result or ran the turn again", recovered)
	}

	result, err := NativeWorkerResultEvidence("sample", first, original, ExecutionServices{})
	if err != nil || result.Continuation == nil {
		t.Fatal("the result offers no continuation", err)
	}
	continuation, err := result.Continuation()
	if err != nil {
		t.Fatal(err)
	}
	next, code := dispatch("second", nil, map[string]any{"provider": continuation.Provider, "payload": json.RawMessage(continuation.Payload)})
	if code != 0 {
		t.Fatal("continuation failed", readTestFile(t, filepath.Join(next, "stderr.log")))
	}
	if continued := source(next); continued["identity"] != identity || continued["native_turn"] != "turn-second" || history(identity) != "formal first\n second\n" {
		t.Fatal("continuation left its original session", continued, history(identity))
	}

	refused, code := dispatch("refused", map[string]any{"tone": "loud"}, nil)
	if failure := readTestFile(t, filepath.Join(refused, "native-error.json")); code == 0 || !strings.Contains(failure, "SAMPLE_CONFIG: unsupported native option tone=loud; accepted: [tone (plain, formal)]") {
		t.Fatal("an undeclared option value was accepted", failure)
	}
	var out strings.Builder
	if code := RunCommand([]string{"sample-tool-permission", first}, strings.NewReader(""), &out, io.Discard, ExecutionServices{}); code != 0 || strings.TrimSpace(out.String()) != first {
		t.Fatal("the platform's own command was not found", code, out.String())
	}
}
