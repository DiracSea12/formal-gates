package harness

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"formal-gates/internal/atomicfile"
	"formal-gates/internal/coordination"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/workflow"
	proofcodec "formal-gates/internal/harness/proof"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
	"formal-gates/internal/processowner"
	"formal-gates/internal/settings"
)

// nativeExecutionBinding uses a captured binding with entries as issued.
func nativeExecutionBinding(request any, capture func() (map[string]any, error)) (map[string]any, error) {
	binding := jsondoc.Object(jsondoc.Get(request, "binding"))
	if len(binding) == 0 {
		return capture()
	}
	return binding, nil
}

func nativeBindingEnvironment(binding any) map[string]string {
	environment := map[string]string{}
	for key, value := range jsondoc.Object(jsondoc.Get(binding, "environment")) {
		environment[key] = jsondoc.Text(value)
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
		executable:  jsondoc.Text(executableValue),
		workspace:   resolveNativePath(jsondoc.Text(workspaceValue)),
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
	digest, err := jsondoc.CanonicalDigest(request)
	if err != nil {
		return err
	}
	if _, err := proofcodec.ObserveSupervisor(directory, digest, true); err != nil {
		return fmt.Errorf("native cancellation: %w", err)
	}
	if request, err := readJSONFile(filepath.Join(directory, "native-request.json")); err == nil && NativeJobStopped(directory) {
		if impl, err := nativeImplementationFor(jsondoc.Text(jsondoc.Get(request, "provider"))); err == nil && impl.cleanup != nil {
			return impl.cleanup(directory)
		}
	}
	return nil
}

// NativeJobSource observes the original completion, including a lost response.
// Its provider verifier remains the source of truth for the native evidence.
func NativeJobSource(provider, directory string, services ExecutionServices) (result map[string]any, resultErr error) {
	impl, err := nativeImplementationFor(provider)
	if err != nil {
		return nil, err
	}
	if impl.cleanup != nil {
		defer func() {
			if NativeJobStopped(directory) {
				if err := impl.cleanup(directory); err != nil {
					result, resultErr = nil, errors.Join(resultErr, err)
				}
			}
		}()
	}
	source, err := readJSONFile(filepath.Join(directory, "source.json"))
	if err != nil && os.IsNotExist(err) {
		process, processErr := readJSONFile(filepath.Join(directory, "exit.json"))
		if os.IsNotExist(processErr) || processErr == nil && intOf(jsondoc.Get(process, "exit_code")) != 0 {
			source, _, err = managedResultSource(provider, directory, true, services)
			if err == nil {
				body, encodeErr := jsondoc.CanonicalBody(source)
				if encodeErr != nil {
					return nil, encodeErr
				}
				err = atomicfile.Publish(filepath.Join(directory, "source.json"), body, 0600, false)
			}
		} else if processErr != nil {
			return nil, processErr
		} else {
			source, err = impl.reconcile(directory, process, services)
		}
	}
	if err != nil {
		return nil, err
	}
	if jsondoc.Get(source, "source") == "managed" {
		if _, _, _, err := NativeResultEvidence(provider, directory, source.(map[string]any), services); err != nil {
			return nil, err
		}
	} else {
		if _, err := impl.verifySource(directory, source, services); err != nil {
			return nil, err
		}
	}
	return source.(map[string]any), nil
}

// processIdentity names one process. Its creation time distinguishes it from a
// later process with the same ID.
type processIdentity struct {
	PID       int   `json:"pid"`
	StartedAt int64 `json:"startedAt"`
}

func identifyProcess(pid int) (processIdentity, bool) {
	started, ok := proofcodec.ProcessCreationTime(pid)
	return processIdentity{PID: pid, StartedAt: started.Unix()}, ok
}

func (process processIdentity) running() bool {
	if !coordination.ProcessAlive(process.PID) {
		return false
	}
	current, ok := identifyProcess(process.PID)
	return ok && current == process
}

func NativeJobAlive(directory string) bool { return proofcodec.SupervisorAlive(directory) }

// NativeJobStopped requires the original supervisor claim and a stopped
// process tree. Missing or unreadable evidence remains unresolved.
func NativeJobStopped(directory string) bool {
	process, err := readJSONFile(filepath.Join(directory, "process.json"))
	if err != nil {
		return false
	}
	pid, pgid := intOf(jsondoc.Get(process, "pid")), intOf(jsondoc.Get(process, "pgid"))
	started := floatOf(jsondoc.Get(process, "started_at"))
	if pid <= 0 || pgid <= 0 || started <= 0 {
		return false
	}
	request, err := readJSONFile(filepath.Join(directory, "request.json"))
	if err != nil {
		return false
	}
	digest, err := jsondoc.CanonicalDigest(request)
	if err != nil || digest != jsondoc.Text(jsondoc.Get(process, "request_digest")) {
		return false
	}
	if coordination.ProcessAlive(pid) {
		created, ok := proofcodec.ProcessCreationTime(pid)
		if !ok {
			return false
		}
		delta := created.Unix() - int64(started)
		if delta >= -2 && delta <= 2 {
			return false
		}
	}
	// Read the invocation boundary after confirming the original owner stopped;
	// a snapshot taken while it was live may precede its child creation.
	current, err := readJSONFile(filepath.Join(directory, "process.json"))
	if err != nil || intOf(jsondoc.Get(current, "pid")) != pid || floatOf(jsondoc.Get(current, "started_at")) != started || jsondoc.Text(jsondoc.Get(current, "request_digest")) != digest {
		return false
	}
	if receipt, err := readJSONFile(filepath.Join(directory, "exit.json")); err == nil {
		return proofcodec.VerifyProcess(directory, jsondoc.Object(receipt), jsondoc.Object(request)) == ""
	} else if !os.IsNotExist(err) {
		return false
	}
	if jsondoc.Get(current, "child_start_attempted") == false {
		return true
	}
	return nativeProcessTreeStopped(directory, pgid)
}

// NativeStartEvidence consumes the original source's actual identity facts.
func NativeStartEvidence(provider, directory string, services ExecutionServices) (string, error) {
	request, _, err := services.nativeRequest(directory)
	if err != nil {
		return "", err
	}
	return nativeStartFromRequest(provider, directory, request, services)
}

func nativeStartFromRequest(provider, directory string, request any, services ExecutionServices) (string, error) {
	read := hostWorkerReadFor(directory, services)
	var handle workflow.NativeHandle
	if read == nil && services.Reference != nil {
		if ref, err := services.Reference(directory); err == nil {
			handle = ref
		}
	}
	return nativeStartIdentity(provider, directory, handle, request, read)
}

// runnerStartEvidence consumes an independent runner's original start
// identity; a runner has no registered child handle or host worker read.
func runnerStartEvidence(provider, directory string) (string, error) {
	request, _, err := readNativeRequest(directory)
	if err != nil {
		return "", err
	}
	return nativeStartIdentity(provider, directory, workflow.NativeHandle{}, request, nil)
}

// VerifyNativeStart checks the native source against the handle and request
// already bound to the same execution by the caller.
func VerifyNativeStart(provider, directory string, handle workflow.NativeHandle, body []byte) (string, error) {
	request, err := jsondoc.Decode(body)
	if err != nil {
		return "", fmt.Errorf("invalid JSON in %s: %w", filepath.Join(directory, "native-request.json"), err)
	}
	return nativeStartIdentity(provider, directory, handle, request, nil)
}

func nativeStartIdentity(provider, directory string, handle workflow.NativeHandle, request any, read *hostWorkerRead) (string, error) {
	impl, err := nativeImplementationFor(provider)
	if err != nil {
		return "", err
	}
	if jsondoc.Get(request, "provider") != provider {
		return "", fmt.Errorf("native start provider differs from original request")
	}
	if read != nil {
		return read.reference.Session, nil
	}
	if ref, err := host.ReadChildInvocation(handle.Provider, handle.Payload); err == nil && ref.Parent != "" {
		_, _, err := observeHostWorker(handle, ref, request, nil)
		return ref.Session, err
	}
	return impl.runnerStartIdentity(directory, request)
}

func (impl nativeImplementation) runnerStartIdentity(directory string, request any) (string, error) {
	if err := impl.validateBinding(jsondoc.Get(request, "binding")); err != nil {
		return "", err
	}
	start, err := readJSONFile(filepath.Join(directory, "identity.json"))
	if err != nil {
		return "", err
	}
	identity, _ := jsondoc.Get(start, "identity").(string)
	if identity == "" || resolveNativePath(jsondoc.Text(jsondoc.Get(start, "workspace"))) != resolveNativePath(jsondoc.Text(jsondoc.Get(request, "workspace"))) {
		return "", fmt.Errorf("native start identity/workspace proof is missing or different")
	}
	if err := impl.verifyStart(request, jsondoc.Get(start, "acknowledgement"), identity); err != nil {
		return "", err
	}
	return identity, nil
}

// DetachSupervisor keeps an admitted native job independent of its foreground
// consumer. Cancellation still follows the original supervisor protocol.
func DetachSupervisor(cmd *exec.Cmd) { cmd.SysProcAttr = processowner.Attributes() }

// prepareNativeInvocation binds a supervisor child to its original request, or
// exclusively records a direct native process before workspace admission.
func prepareNativeInvocation(directory string, request map[string]any) (bool, error) {
	outer, err := readJSONFile(filepath.Join(directory, "request.json"))
	if err == nil {
		process, err := readJSONFile(filepath.Join(directory, "process.json"))
		if err != nil {
			return false, fmt.Errorf("native invocation requires its original supervisor: %w", err)
		}
		digest, err := jsondoc.CanonicalDigest(outer)
		if err != nil {
			return false, err
		}
		alive, err := proofcodec.ObserveSupervisor(directory, digest, false)
		if err != nil {
			return false, err
		}
		argv := extractArgs(jsondoc.Get(outer, "argv"))
		if intOf(jsondoc.Get(process, "pid")) == os.Getppid() && alive && nativeSupervisorCommand(argv, directory) {
			return false, nil
		}
		return false, &blockedError{message: "native invocation requires its original supervisor child; observe its original result or UNKNOWN effect"}
	}
	if !os.IsNotExist(err) {
		return false, err
	}
	claimed, err := proofcodec.JobClaimed(directory)
	if err != nil {
		return false, err
	}
	if claimed {
		return false, &blockedError{message: "native invocation already has an owner; observe its original result or UNKNOWN effect"}
	}
	return true, claimJob(directory, request)
}

// RunNative is `formal-gates harness native <job-directory>`: one native
// job, one process. It reads
// native-request.json, dispatches by provider, and prints one canonical result
// line. Execution owners record failures in native-error.json; rejected calls
// and result observers report errors only to their own stderr.
func RunNative(directory string, errout io.Writer, services ExecutionServices) int {
	resolved := resolveNativePath(directory)
	result, err := runNativeJob(resolved, services)
	if err != nil {
		var invocation *os.PathError
		if errors.As(err, &invocation) && invocation.Op == "native" {
			fmt.Fprintln(errout, err)
			return 1
		}
		writeNativeError(resolved, err, errout)
		return 1
	}
	encoded, err := jsondoc.CanonicalBody(result)
	if err != nil {
		writeNativeError(resolved, err, errout)
		return 1
	}
	fmt.Fprintln(os.Stdout, string(encoded))
	return 0
}

func runNativeJob(directory string, services ExecutionServices) (result map[string]any, err error) {
	_, outerErr := os.Stat(filepath.Join(directory, "request.json"))
	recordFailure := os.IsNotExist(outerErr)
	defer func() {
		if err != nil && !recordFailure {
			err = &os.PathError{Op: "native", Path: directory, Err: err}
		}
	}()
	if outerErr != nil && !os.IsNotExist(outerErr) {
		return nil, outerErr
	}
	request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		return nil, err
	}
	object, isObject := request.(map[string]any)
	if !isObject {
		return nil, fmt.Errorf("native-request.json must contain a JSON object")
	}
	if _, managed := object["engine"]; managed {
		recordFailure = false
		if source, err := readJSONFile(filepath.Join(directory, "source.json")); err == nil {
			provider, ok := jsondoc.Get(source, "provider").(string)
			if !ok {
				return nil, fmt.Errorf("native source provider is missing")
			}
			return NativeJobSource(provider, directory, services)
		} else if !os.IsNotExist(err) {
			return nil, err
		}
		if _, err := os.Stat(filepath.Join(directory, "exit.json")); err == nil {
			provider, _ := object["provider"].(string)
			return NativeJobSource(provider, directory, services)
		} else if !os.IsNotExist(err) {
			return nil, err
		}
	}
	owned := false
	if _, managed := object["engine"]; managed || outerErr == nil {
		recordFailure = false
		owned, err = prepareNativeInvocation(directory, object)
		if err != nil {
			return nil, err
		}
	}
	recordFailure = true
	var release func()
	if jsondoc.Get(request, "probe") != true {
		release, err = admitExecution(directory, object, services)
		if err != nil {
			return nil, err
		}
	}
	if release != nil {
		defer func() {
			if release != nil {
				release()
			}
		}()
	}
	if owned {
		if err := enterChildCall(directory); err != nil {
			return nil, err
		}
	}
	providerValue, present := jsondoc.Entry(request, "provider")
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
	// Selection candidates resolve and bind inside the owned runtime.
	if jsondoc.Get(request, "probe") == true && jsondoc.Get(request, "selection_options") == true && object["native"] != nil {
		encoded, err := json.Marshal(object["native"])
		if err != nil {
			return nil, err
		}
		var values map[string]string
		if err := json.Unmarshal(encoded, &values); err != nil {
			return nil, err
		}
		if err := impl.resolve(values, map[string]string{}); err != nil {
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
	if binding := jsondoc.Get(request, "binding"); binding != nil {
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
		release()
		release = nil
	}
	source, err := executeNative(impl, object, directory, jsondoc.Get(request, "probe") == true, services)
	if err == nil && object["native"] != nil && jsondoc.Get(request, "probe") == true && jsondoc.Get(request, "selection_options") == true {
		source["selection_native"] = object["native"]
	}

	if _, managed := object["engine"]; managed && jsondoc.Get(request, "probe") != true && err != nil {
		return nil, &nativeInvocationError{err}
	}
	return source, err
}

// nativeStartAttempts bounds how often one job starts its platform session
// when the host itself fails before a session identity exists.
const nativeStartAttempts = 3

// nativeStartBackoff is the base wait multiplied by the restart number.
const nativeStartBackoff = 5 * time.Second

// nativeStartFiles are what a failed platform start leaves behind; a restart
// keeps them under the attempt's number so the next start begins clean.
var nativeStartFiles = []string{"host.stderr", "protocol.jsonl", "native-process.json", "native-events.jsonl", "native-source.json"}

// executeNative runs the platform implementation after the login it needs. A
// request that names its model, itself or through the session it continues,
// needs that model's account. Any other request takes the models the platform
// has, so a failed login only answers it when there are none.
func executeNative(impl nativeImplementation, request map[string]any, directory string, probe bool, services ExecutionServices) (map[string]any, error) {
	signedOut := impl.login.ensure(request, directory)
	if signedOut != nil && (nativeSelectionString(request["model"]) != "" || request["continuation"] != nil) {
		return nil, signedOut
	}
	run := startNative
	if probe {
		run = probeNative
	}
	source, err := run(impl, request, directory, services)
	if signedOut != nil && errors.Is(err, errNativeModelUnavailable) {
		return nil, signedOut
	}
	return source, err
}

// startNative runs an execution, restarting it with a bounded backoff while
// the host fails before any session identity exists (a dropped connection, a
// remote configuration timeout). Such a start never reached the model, so it
// stays the same job and duty.
func startNative(impl nativeImplementation, request map[string]any, directory string, services ExecutionServices) (map[string]any, error) {
	for attempt := 1; ; attempt++ {
		source, err := impl.run(request, directory, services)
		var blocked *blockedError
		if !errors.As(err, &blocked) || !blocked.host {
			return source, err
		}
		if _, statErr := os.Stat(filepath.Join(directory, "identity.json")); !os.IsNotExist(statErr) {
			return source, err
		}
		if attempt == nativeStartAttempts {
			return nil, &blockedError{message: fmt.Sprintf("NATIVE_START: the platform session did not start in %d attempts; last failure: %s", attempt, blocked.message), host: true, cause: blocked}
		}
		for _, name := range nativeStartFiles {
			if err := archiveStartEvidence(filepath.Join(directory, name), attempt); err != nil {
				return nil, err
			}
		}
		time.Sleep(time.Duration(attempt) * nativeStartBackoff)
	}
}

// run performs one execution and publishes its result.
func (implementation nativeImplementation) run(request any, directory string, services ExecutionServices) (map[string]any, error) {
	if _, err := implementation.execute(request, directory, false, services); err != nil {
		return nil, err
	}
	return implementation.publish(directory, services)
}

// reconcile publishes the result of a completed execution that never did. It
// reads the original evidence and never starts the host again.
func (implementation nativeImplementation) reconcile(directory string, process any, services ExecutionServices) (map[string]any, error) {
	if !jsondoc.ValuesEqual(jsondoc.Get(process, "exit_code"), 0) || jsondoc.Text(jsondoc.GetOr(process, "error", "")) != "" {
		return nil, &blockedError{message: implementation.prefix() + "_RECONCILE: original native process did not complete successfully"}
	}
	return implementation.publish(directory, services)
}

func (implementation nativeImplementation) publish(directory string, services ExecutionServices) (map[string]any, error) {
	source, err := implementation.observe(directory, services)
	if err != nil {
		return nil, err
	}
	if err := writeAtomicJSON(filepath.Join(directory, "source.json"), source); err != nil {
		return nil, err
	}
	return source, nil
}

// nativeProbeTimeout bounds one model query, from the platform's start to its answer.
var nativeProbeTimeout = 2 * time.Minute

// probeNative asks the platform once. It leaves an unanswered query running:
// the job process ends with the returned error and takes the platform along.
func probeNative(impl nativeImplementation, request map[string]any, directory string, services ExecutionServices) (map[string]any, error) {
	type answer struct {
		source map[string]any
		err    error
	}
	answered := make(chan answer, 1)
	go func() {
		source, err := impl.execute(request, directory, true, services)
		answered <- answer{source, err}
	}()
	select {
	case result := <-answered:
		return result.source, result.err
	case <-time.After(nativeProbeTimeout):
		return nil, &blockedError{message: "模型查询一直没有结果，请检查该平台的登录或运行环境后重试", host: true}
	}
}

// archiveStartEvidence keeps one failed start's file under its attempt
// number. A process left behind by that start may still hold its inherited
// host.stderr, which Windows refuses to rename; the content is then copied
// aside and the held file emptied, so the restart neither waits on that
// process nor reads its old log as its own.
func archiveStartEvidence(path string, attempt int) error {
	archived := fmt.Sprintf("%s.start-%d", path, attempt)
	err := os.Rename(path, archived)
	if err == nil || os.IsNotExist(err) {
		return nil
	}
	if !nativeEvidenceBusy(err) {
		return err
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := os.WriteFile(archived, content, 0o644); err != nil {
		return err
	}
	return os.Truncate(path, 0)
}

// nativeLogExcerptBytes bounds the verbatim host log tail a failure carries.
const nativeLogExcerptBytes = 4 << 10

func nativeHostLogExcerpt(directory string) string {
	log, err := os.Open(filepath.Join(directory, "host.stderr"))
	if err != nil {
		return ""
	}
	defer log.Close()
	info, err := log.Stat()
	if err != nil {
		return ""
	}
	return nativeLogExcerpt(log, info.Size())
}

// nativeLogExcerpt returns a bounded verbatim log tail, cut at a line start.
func nativeLogExcerpt(log io.ReaderAt, size int64) string {
	offset := max(0, size-nativeLogExcerptBytes)
	tail := make([]byte, size-offset)
	if _, err := log.ReadAt(tail, offset); err != nil {
		return ""
	}
	if offset > 0 {
		if line := bytes.IndexByte(tail, '\n'); line >= 0 {
			tail = tail[line+1:]
		}
	}
	return strings.TrimSpace(string(tail))
}

// writeNativeError lands the failure record and echoes it to stderr.
// SessionUnavailable carries its four extra keys with the host's original
// code value (null included).
func writeNativeError(directory string, err error, errout io.Writer) {
	text := nativeErrorText(err)
	if excerpt := nativeHostLogExcerpt(directory); excerpt != "" {
		text += "\nhost.stderr:\n" + excerpt
	}
	detail := map[string]any{"error": text}
	if invocation, ok := err.(*nativeInvocationError); ok {
		detail["invoked"] = true
		detail["failure_class"] = invocation.failureClass()
		err = invocation.err
		if turn, ok := err.(*nativeTurnError); ok {
			detail["turn_id"], err = turn.turnID, turn.err
		}
	}
	if malformed, ok := err.(*modelOutputError); ok {
		detail["model_output"] = malformed.output
	}
	if writeErr := writeAtomicJSON(filepath.Join(directory, "native-error.json"), detail); writeErr != nil {
		fmt.Fprintf(errout, "%s\n", text)
		fmt.Fprintf(errout, "cannot write native-error.json: %v\n", writeErr)
		return
	}
	fmt.Fprintln(errout, text)
}

type nativeInvocationError struct{ err error }

// nativeTurnError identifies which observed native turn caused the runner exit.
type nativeTurnError struct {
	turnID       string
	err          error
	failureClass definition.FailureClass
}

func (e *nativeTurnError) Error() string { return nativeErrorText(e.err) }
func (e *nativeTurnError) Unwrap() error { return e.err }

func (e *nativeInvocationError) Error() string { return nativeErrorText(e.err) }
func (e *nativeInvocationError) Unwrap() error { return e.err }
func (e *nativeInvocationError) failureClass() definition.FailureClass {
	err := e.err
	if turn, ok := err.(*nativeTurnError); ok {
		if turn.failureClass != "" {
			return turn.failureClass
		}
		err = turn.err
	}
	switch failure := err.(type) {
	case *bindingError:
		return definition.FailureInvariantViolation
	case *blockedError:
		if failure.model {
			return definition.FailureAgentRecoverable
		}
	case *modelOutputError:
		return definition.FailureAgentRecoverable
	}
	return definition.FailureUserActionRequired
}
