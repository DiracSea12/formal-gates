package harness

import (
	"encoding/json"
	"fmt"
	"formal-gates/internal/coordination"
	"formal-gates/internal/engine/authoring"
	"formal-gates/internal/settings"
	"io"
	"os"
	"os/exec"
	"path/filepath"
)

// nativeExecutionBinding uses a captured binding with entries as issued.
func nativeExecutionBinding(request any, capture func() (map[string]any, error)) (map[string]any, error) {
	binding := objectOrEmpty(getOf(request, "binding"))
	if len(binding) == 0 {
		return capture()
	}
	return binding, nil
}

func nativeBindingEnvironment(binding any) map[string]string {
	environment := map[string]string{}
	for key, value := range objectOrEmpty(getOf(binding, "environment")) {
		environment[key] = textOf(value)
	}
	return environment
}

// nativeDispatch is an execute request's shared front: the evidence
// directory, the captured (or fresh) binding and its launch executable, the
// issued workspace, read_only and the bound environment.
type nativeDispatch struct {
	request     any
	directory   string
	binding     map[string]any
	executable  string
	workspace   string
	readOnly    bool
	environment map[string]string
}

// newNativeDispatch reads an execute request's shared inputs: the evidence
// directory exists, the captured (or fresh) binding names the launch
// executable, and the request's workspace and read_only decode.
func newNativeDispatch(request any, directory string, capture func() (map[string]any, error)) (*nativeDispatch, error) {
	if err := os.MkdirAll(directory, 0o755); err != nil {
		return nil, err
	}
	binding, err := nativeExecutionBinding(request, capture)
	if err != nil {
		return nil, err
	}
	launch, err := mustEntry(binding, "launch")
	if err != nil {
		return nil, err
	}
	executableValue, err := mustEntry(launch, "executable")
	if err != nil {
		return nil, err
	}
	workspaceValue, err := mustEntry(request, "workspace")
	if err != nil {
		return nil, err
	}
	readOnlyValue, err := mustEntry(request, "read_only")
	if err != nil {
		return nil, err
	}
	readOnly, isBool := readOnlyValue.(bool)
	if !isBool {
		return nil, fmt.Errorf("read_only must be a boolean")
	}
	return &nativeDispatch{
		request:     request,
		directory:   directory,
		binding:     binding,
		executable:  textOf(executableValue),
		workspace:   resolveNativePath(textOf(workspaceValue)),
		readOnly:    readOnly,
		environment: nativeBindingEnvironment(binding),
	}, nil
}

// StopNativeJob uses the original supervisor observation/cancellation path.
func StopNativeJob(directory string) error {
	request, err := readJSONFile(filepath.Join(directory, "request.json"))
	if err != nil {
		return err
	}
	digest, err := CanonicalDigest(request)
	if err != nil {
		return err
	}
	if _, err := observeSupervisor(directory, digest, true); err != nil {
		return fmt.Errorf("native cancellation: %w", err)
	}
	if request, err := readJSONFile(filepath.Join(directory, "native-request.json")); err == nil {
		if impl, err := nativeImplementationFor(textOf(getOf(request, "provider"))); err == nil && impl.cleanup != nil {
			return impl.cleanup(directory)
		}
	}
	return nil
}

// NativeJobSource observes the original completion, including a lost response.
// Its provider verifier remains the source of truth for the native evidence.
func NativeJobSource(provider, directory string, services ...ExecutionServices) (map[string]any, error) {
	impl, err := nativeImplementationFor(provider)
	if err != nil {
		return nil, err
	}
	source, err := readJSONFile(filepath.Join(directory, "source.json"))
	if err != nil && os.IsNotExist(err) {
		process, processErr := readJSONFile(filepath.Join(directory, "exit.json"))
		if processErr != nil {
			return nil, processErr
		}
		source, err = impl.reconcile(directory, process, services...)
	}
	if err != nil {
		return nil, err
	}
	if err := impl.verifySource(directory, source); err != nil {
		return nil, err
	}
	if len(services) > 0 {
		request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
		if err != nil {
			return nil, err
		}
		if err := settleQueuedMessages(directory, request, nil, services); err != nil {
			return nil, err
		}
	}
	return source.(map[string]any), nil
}

func NativeJobAlive(directory string) bool { return supervisorAlive(directory) }

// NativeJobStopped requires the original supervisor claim and a stopped
// process tree. Missing or unreadable evidence remains unresolved.
func NativeJobStopped(directory string) bool {
	process, err := readJSONFile(filepath.Join(directory, "process.json"))
	if err != nil {
		return false
	}
	pid, pgid := intOf(getOf(process, "pid")), intOf(getOf(process, "pgid"))
	started := floatOf(getOf(process, "started_at"))
	if pid <= 0 || pgid <= 0 || started <= 0 {
		return false
	}
	request, err := readJSONFile(filepath.Join(directory, "request.json"))
	if err != nil {
		return false
	}
	digest, err := CanonicalDigest(request)
	if err != nil || digest != textOf(getOf(process, "request_digest")) {
		return false
	}
	if coordination.ProcessAlive(pid) {
		created, ok := processCreationTime(pid)
		if !ok {
			return false
		}
		delta := created.Unix() - int64(started)
		if delta >= -2 && delta <= 2 {
			return false
		}
	}
	return nativeProcessTreeStopped(directory, pgid)
}

// NativeStartEvidence consumes the original source's actual identity facts.
func NativeStartEvidence(provider, directory string) (string, error) {
	impl, err := nativeImplementationFor(provider)
	if err != nil {
		return "", err
	}
	request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		return "", err
	}
	if getOf(request, "provider") != provider {
		return "", fmt.Errorf("native start provider differs from original request")
	}
	if getOf(request, "host") != nil {
		ref, _, err := hostWorkerInvocation(directory)
		return ref.Session, err
	}
	if err := impl.validateBinding(getOf(request, "binding")); err != nil {
		return "", err
	}
	start, err := readJSONFile(filepath.Join(directory, "identity.json"))
	if err != nil {
		return "", err
	}
	identity, _ := getOf(start, "identity").(string)
	if identity == "" || resolveNativePath(textOf(getOf(start, "workspace"))) != resolveNativePath(textOf(getOf(request, "workspace"))) {
		return "", fmt.Errorf("native start identity/workspace proof is missing or different")
	}
	if previous, _ := getOf(request, "identity").(string); previous != "" && previous != identity {
		return "", fmt.Errorf("native start resumed another identity")
	}
	if err := impl.verifyStart(request, getOf(start, "acknowledgement"), identity); err != nil {
		return "", err
	}
	return identity, nil
}

// NativeFailureEvidence observes the original invocation's proved failure.
// It does not require or manufacture a successful model answer.
func NativeFailureEvidence(provider, directory string) ([]byte, string, string, error) {
	request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		return nil, "", "", err
	}
	if getOf(request, "host") != nil {
		return hostWorkerFailureEvidence(provider, directory)
	}
	impl, err := nativeImplementationFor(provider)
	if err != nil {
		return nil, "", "", err
	}
	if getOf(request, "provider") != provider {
		return nil, "", "", fmt.Errorf("native failure provider differs")
	}
	if err := impl.validateBinding(getOf(request, "binding")); err != nil {
		return nil, "", "", err
	}
	outer, err := readJSONFile(filepath.Join(directory, "request.json"))
	if err != nil {
		return nil, "", "", err
	}
	if !valuesEqual(getOf(outer, "engine"), getOf(request, "engine")) {
		return nil, "", "", fmt.Errorf("native failure request differs from original supervisor")
	}
	receipt, err := readJSONFile(filepath.Join(directory, "exit.json"))
	if err != nil {
		return nil, "", "", err
	}
	process, err := readJSONFile(filepath.Join(directory, "process.json"))
	if err != nil {
		return nil, "", "", err
	}
	if getOf(process, "request_digest") != getOf(receipt, "request_digest") {
		return nil, "", "", fmt.Errorf("native failure process differs from original request")
	}
	streams := objectOrEmpty(getOf(receipt, "streams"))
	proofs := []Proof{}
	for _, name := range []string{"stdout.log", "stderr.log"} {
		proofs = append(proofs, Proof{Name: name, Expected: objectOrEmpty(streams[name])})
	}
	if _, refusal := VerifyProcess(directory, objectOrEmpty(receipt), objectOrEmpty(receipt), objectOrEmpty(outer), proofs); refusal != "" {
		return nil, "", "", fmt.Errorf("%s", refusal)
	}
	if intOf(getOf(receipt, "exit_code")) == 0 {
		return nil, "", "", fmt.Errorf("native invocation did not terminate as a failure")
	}
	path := filepath.Join(directory, "native-error.json")
	failure, err := readJSONFile(path)
	if err != nil {
		return nil, "", "", err
	}
	class := authoring.FailureClass(textOf(getOf(failure, "failure_class")))
	if getOf(failure, "invoked") != true || !class.Valid() {
		return nil, "", "", fmt.Errorf("native invocation failure was not observed")
	}
	identity := ""
	if _, err := os.Stat(filepath.Join(directory, "identity.json")); err == nil {
		identity, err = NativeStartEvidence(provider, directory)
		if err != nil {
			return nil, "", "", err
		}
	} else if !os.IsNotExist(err) {
		return nil, "", "", err
	}
	body, err := os.ReadFile(path)
	if err != nil {
		return nil, "", "", err
	}
	proof, refusal := FileProof(path)
	if refusal != "" {
		return nil, "", "", fmt.Errorf("%s", refusal)
	}
	digest, err := CanonicalDigest(map[string]any{"request_digest": getOf(receipt, "request_digest"), "failure_digest": proof.SHA256})
	if err != nil {
		return nil, "", "", err
	}
	return body, "sha256:" + digest, identity, nil
}

// DetachSupervisor keeps an admitted native job independent of its foreground
// consumer. Cancellation still follows the original supervisor protocol.
func DetachSupervisor(cmd *exec.Cmd) { cmd.SysProcAttr = supervisorSysProcAttr() }

// prepareNativeInvocation claims the original job while engine admission still
// holds its native window. Recovery reads these same native evidence files.
func prepareNativeInvocation(directory string, request map[string]any, impl nativeImplementation) error {
	supervised := false
	if _, err := os.Stat(filepath.Join(directory, "owner")); err == nil {
		process, err := readJSONFile(filepath.Join(directory, "process.json"))
		if err != nil {
			return fmt.Errorf("native invocation is UNKNOWN without process evidence: %w", err)
		}
		// The original supervisor starts exactly this native command as its child.
		outer, err := readJSONFile(filepath.Join(directory, "request.json"))
		argv := extractArgs(getOf(outer, "argv"))
		if err == nil && intOf(getOf(process, "pid")) == os.Getppid() && supervisorAlive(directory) && len(argv) == 4 && argv[1] == "harness" && argv[2] == "native" && resolveNativePath(argv[3]) == resolveNativePath(directory) {
			supervised = true
		} else {
			return &blockedError{message: "native invocation already has an owner; observe its original result or UNKNOWN effect"}
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := inheritNativeIdentity(directory, request, impl); err != nil {
		return err
	}
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
		return err
	}
	if supervised {
		return nil
	}
	return claimJob(directory, request)
}

// inheritNativeIdentity only searches this original action's invocation facts.
// Every completed call must prove the same native identity; live or unknown
// calls cannot be replaced by another model request.
func inheritNativeIdentity(directory string, request map[string]any, impl nativeImplementation) error {
	entries, err := os.ReadDir(filepath.Dir(directory))
	if err != nil {
		return err
	}
	engine := getOf(request, "engine")
	material := getOf(engine, "workerMaterial")
	identity := ""
	for _, entry := range entries {
		if !entry.IsDir() || entry.Name() == filepath.Base(directory) {
			continue
		}
		prior := filepath.Join(filepath.Dir(directory), entry.Name())
		if _, err := os.Stat(filepath.Join(prior, "owner")); os.IsNotExist(err) {
			continue
		} else if err != nil {
			return err
		}
		original, err := readJSONFile(filepath.Join(prior, "native-request.json"))
		if err != nil {
			return err
		}
		oldMaterial := getOf(getOf(original, "engine"), "workerMaterial")
		if !valuesEqual(getOf(oldMaterial, "actionId"), getOf(material, "actionId")) || !valuesEqual(getOf(oldMaterial, "attemptId"), getOf(material, "attemptId")) {
			return &blockedError{message: "native invocation evidence belongs to a different action/attempt"}
		}
		source, err := readJSONFile(filepath.Join(prior, "source.json"))
		observed := ""
		if err != nil {
			if supervisorAlive(prior) {
				return &blockedError{message: "original native invocation is still executing"}
			}
			_, _, observed, err = NativeFailureEvidence(textOf(getOf(request, "provider")), prior)
			if err != nil {
				return &blockedError{message: "original native invocation is UNKNOWN; reconcile before resume"}
			}
		} else {
			if err := impl.verifySource(prior, source); err != nil {
				return err
			}
			observed = textOf(getOf(source, "identity"))
		}
		if observed == "" || identity != "" && observed != identity {
			return &blockedError{message: "native invocation identities conflict"}
		}
		identity = observed
		if impl.inheritInvocation != nil {
			if err := impl.inheritInvocation(prior, request, source); err != nil {
				return err
			}
		}
	}
	requested, _ := request["identity"].(string)
	if identity == "" && requested != "" {
		return &blockedError{message: "native resume lacks original source evidence"}
	}
	if identity != "" {
		if requested != "" && requested != identity {
			return &blockedError{message: "native resume differs from original source identity"}
		}
		request["identity"] = identity
	}
	return nil
}

// RunNative is `formal-gates harness native <job-directory>`: one native
// job, one process. It reads
// native-request.json, dispatches by provider, prints the result JSON to
// stdout as one canonical line, and on ANY execution error writes
// native-error.json (canonical), echoes the same text to stderr and returns 1.
func RunNative(directory string, errout io.Writer, services ...ExecutionServices) int {
	resolved := resolveNativePath(directory)
	result, err := runNativeJob(resolved, services...)
	if err != nil {
		writeNativeError(resolved, err, errout)
		return 1
	}
	encoded, err := canonicalBody(result)
	if err != nil {
		writeNativeError(resolved, err, errout)
		return 1
	}
	fmt.Fprintln(os.Stdout, string(encoded))
	return 0
}

func runNativeJob(directory string, services ...ExecutionServices) (map[string]any, error) {
	request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		return nil, err
	}
	object, isObject := request.(map[string]any)
	if !isObject {
		return nil, fmt.Errorf("native-request.json must contain a JSON object")
	}
	if _, managed := object["engine"]; managed {
		if source, err := readJSONFile(filepath.Join(directory, "source.json")); err == nil {
			provider, ok := getOf(source, "provider").(string)
			if !ok {
				return nil, fmt.Errorf("native source provider is missing")
			}
			return NativeJobSource(provider, directory, services...)
		} else if !os.IsNotExist(err) {
			return nil, err
		}
		if _, err := os.Stat(filepath.Join(directory, "exit.json")); err == nil {
			provider, _ := object["provider"].(string)
			return NativeJobSource(provider, directory, services...)
		} else if !os.IsNotExist(err) {
			return nil, err
		}
	}
	release, err := admitExecution(directory, object, services)
	if err != nil {
		return nil, err
	}
	if release != nil {
		defer func() {
			if release != nil {
				release()
			}
		}()
	}
	providerValue, present := entryOf(request, "provider")
	if !present {
		return nil, fmt.Errorf("missing JSON field %q", "provider")
	}
	provider, isString := providerValue.(string)
	if !isString {
		return nil, fmt.Errorf("provider must be a string")
	}
	impl, err := nativeImplementationFor(provider)
	if err != nil {
		return nil, err
	}
	// Selection candidates resolve and capture inside the owned runtime, including
	// platform binding preconditions that invoke the native CLI.
	if getOf(request, "probe") == true && getOf(request, "selection_options") == true && object["native"] != nil {
		encoded, err := json.Marshal(object["native"])
		if err != nil {
			return nil, err
		}
		var values map[string]string
		if err := json.Unmarshal(encoded, &values); err != nil {
			return nil, err
		}
		if err := impl.resolvePaths(values, map[string]string{}); err != nil {
			return nil, err
		}
		binding, err := NativeBinding(provider, settings.Values{Native: values})
		if err != nil {
			return nil, err
		}
		object["binding"] = binding
	}
	if err := impl.checkOptions(request); err != nil {
		return nil, err
	}
	// The registry's execute wrapper: a captured binding is validated before
	// the implementation runs (NativeAdapter.execute). An empty binding
	// object is nothing captured, so there is nothing to validate.
	if binding := getOf(request, "binding"); binding != nil {
		object, isObject := binding.(map[string]any)
		if !isObject {
			return nil, fmt.Errorf("binding must be a JSON object")
		}
		if len(object) > 0 {
			if err := impl.validateBinding(object); err != nil {
				return nil, err
			}
		}
	}
	if release != nil {
		if err := prepareNativeInvocation(directory, object, impl); err != nil {
			return nil, err
		}
		release()
		release = nil
	}
	if object["engine"] != nil && (len(services) == 0 || services[0].ClaimMessage == nil || services[0].ReceiptMessage == nil) {
		return nil, fmt.Errorf("UNSUPPORTED_EXECUTION: current engine message services are unavailable")
	}
	prepared, err := queueNativeMessages(directory, object, services)
	if err != nil {
		return nil, err
	}
	source, err := impl.execute(prepared, directory, getOf(request, "probe") == true, services...)
	if err == nil && object["native"] != nil && getOf(request, "probe") == true && getOf(request, "selection_options") == true {
		source["selection_native"] = object["native"]
	}

	if messageErr := settleQueuedMessages(directory, object, err, services); messageErr != nil {
		return nil, messageErr
	}

	if _, managed := object["engine"]; managed && getOf(request, "probe") != true && err != nil {
		return nil, &nativeInvocationError{err}
	}
	return source, err
}

// writeNativeError lands the failure record and echoes it to stderr.
// SessionUnavailable carries its four extra keys with the host's original
// code value (null included).
func writeNativeError(directory string, err error, errout io.Writer) {
	text := nativeErrorText(err)
	detail := map[string]any{"error": text}
	if invocation, ok := err.(*nativeInvocationError); ok {
		detail["invoked"] = true
		detail["failure_class"] = invocation.failureClass()
		err = invocation.err
	}
	if unavailable, ok := err.(*sessionUnavailableError); ok {
		method := unavailable.method
		if method == "" {
			method = "session/resume"
		}
		detail["error_kind"] = "SESSION_UNAVAILABLE"
		detail["identity"] = unavailable.identity
		detail["method"] = method
		detail["native_code"] = unavailable.code
	}
	if writeErr := writeAtomicJSON(filepath.Join(directory, "native-error.json"), detail); writeErr != nil {
		fmt.Fprintf(errout, "%s\n", text)
		fmt.Fprintf(errout, "cannot write native-error.json: %v\n", writeErr)
		return
	}
	fmt.Fprintln(errout, text)
}

type nativeInvocationError struct{ err error }

func (e *nativeInvocationError) Error() string { return nativeErrorText(e.err) }
func (e *nativeInvocationError) Unwrap() error { return e.err }
func (e *nativeInvocationError) failureClass() authoring.FailureClass {
	switch e.err.(type) {
	case *bindingError:
		return authoring.FailureInvariantViolation
	case *blockedError, *sessionUnavailableError:
		return authoring.FailureUserActionRequired
	default:
		return authoring.FailureTransientEngine
	}
}
