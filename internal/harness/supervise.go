package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	proofcodec "formal-gates/internal/harness/proof"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"formal-gates/internal/atomicfile"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/processowner"
)

const supervisedProcessGroupEnv = "FORMAL_GATES_SUPERVISED_PROCESS_GROUP"

// Supervise exclusively records its process identity before admission, then
// spawns the admitted request's command with the merged
// environment, captures stdout/stderr to disk with an fsync, honours native
// cancellation, and writes the original request-bound exit receipt and proofs.
//
// Exit codes:
//   - 0 once exit.json has been written and managed completion is delivered,
//     regardless of the child's outcome;
//   - 2 when a claim already exists (no evidence changes and no child);
//   - any other non-zero when execution setup or completion delivery fails.
//     A published exit remains authoritative when completion delivery fails.
func Supervise(directory string, services ExecutionServices) int {
	dir := directory

	requestRaw, err := atomicfile.ReadFile(filepath.Join(dir, "request.json"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "supervise: cannot read request.json: %v\n", err)
		return 1
	}
	var request map[string]any
	dec := json.NewDecoder(bytes.NewReader(requestRaw))
	dec.UseNumber()
	if err := dec.Decode(&request); err != nil {
		fmt.Fprintf(os.Stderr, "supervise: cannot parse request.json: %v\n", err)
		return 1
	}
	workerExecution := getOf(request["engine"], "execution") != nil
	if workerExecution {
		var binding struct {
			Engine struct{ Execution workflow.ExecutionRef }
		}
		if err := json.Unmarshal(requestRaw, &binding); err != nil || binding.Engine.Execution.Validate() != nil {
			fmt.Fprintln(os.Stderr, "supervise: invalid original worker execution reference")
			return 1
		}
	}
	signalled, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()

	if err := claimJob(dir, request); err != nil {
		if os.IsExist(err) {
			return 2
		}
		fmt.Fprintf(os.Stderr, "supervise: cannot claim process: %v\n", err)
		return 1
	}
	release, err := admitExecution(dir, request, services)
	if release != nil {
		release()
	}
	if err == nil && workerExecution && services.Observed != nil {
		if observedErr := services.Observed(context.Background(), dir); observedErr != nil {
			err = fmt.Errorf("execution registration: %w", observedErr)
		}
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "supervise: %v\n", err)
		ensureEmptyStream(filepath.Join(dir, "stdout.log"))
		ensureEmptyStream(filepath.Join(dir, "stderr.log"))
		if _, publishErr := publishExit(dir, request, float64(time.Now().UnixNano())/1e9, 127, err.Error(), nil); publishErr != nil {
			fmt.Fprintf(os.Stderr, "supervise: %v\n", publishErr)
		}
		return 1
	}

	if _, err := executeRequest(dir, request, signalled.Done()); err != nil {
		fmt.Fprintf(os.Stderr, "supervise: %v\n", err)
		return 1
	}
	if workerExecution && services.Observed != nil {
		if err := services.Observed(context.Background(), dir); err != nil {
			fmt.Fprintf(os.Stderr, "supervise: completion: %v\n", err)
			return 1
		}
	}
	return 0
}

// executeRequest uses the native runner and writes its request-bound exit facts.
// Closing cancel terminates the child and records the cancellation.
func executeRequest(dir string, request map[string]any, cancel <-chan struct{}) (*proofcodec.SupervisorExit, error) {
	started := float64(time.Now().UnixNano()) / 1e9
	code := 127
	errorMsg := ""

	argv := extractArgs(request["argv"])
	cwd := toString(request["cwd"])
	stdin := toString(request["stdin"])

	executionFacts := map[string]string{}
	spawnErrMsg, candidates := resolveSpawn(argv, cwd, request)
	if spawnErrMsg != "" {
		errorMsg = spawnErrMsg
		ensureEmptyStream(filepath.Join(dir, "stdout.log"))
		ensureEmptyStream(filepath.Join(dir, "stderr.log"))
	} else if err := enterChildCall(dir); err != nil {
		return nil, err
	} else {
		code, errorMsg = runChild(dir, candidates, argv, cwd, stdin, request, executionFacts, cancel)
	}

	return publishExit(dir, request, started, code, errorMsg, executionFacts)
}

func publishExit(dir string, request map[string]any, started float64, code int, errorMsg string, executionFacts map[string]string) (*proofcodec.SupervisorExit, error) {
	digest, err := proofcodec.CanonicalDigest(request)
	if err != nil {
		return nil, err
	}
	stdoutProof, _ := proofcodec.FileProof(filepath.Join(dir, "stdout.log"))
	stderrProof, _ := proofcodec.FileProof(filepath.Join(dir, "stderr.log"))
	receipt := &proofcodec.SupervisorExit{
		ExitCode:      &code,
		ErrorText:     &errorMsg,
		StartedAt:     started,
		FinishedAt:    float64(time.Now().UnixNano()) / 1e9,
		RequestDigest: digest,
		Streams: map[string]any{
			"stdout.log": stdoutProof,
			"stderr.log": stderrProof,
		},
	}
	if supervisedOwnedJob(request) {
		tool, environment := executionFacts["tool"], executionFacts["environment"]
		receipt.ToolIdentity, receipt.EnvironmentIdentity = &tool, &environment
	}
	if err := writeAtomicJSON(filepath.Join(dir, "exit.json"), receipt); err != nil {
		return nil, err
	}
	return receipt, nil
}

// claimJob is shared by supervisors and direct native jobs. The original owner
// is exclusive; missing completion evidence never grants another execution.
func claimJob(directory string, request map[string]any) error {
	created := time.Now()
	if actual, ok := proofcodec.ProcessCreationTime(os.Getpid()); ok {
		created = actual
	}
	body, err := json.Marshal(request)
	if err != nil {
		return err
	}
	value, err := decodeNativeJSON(body)
	if err != nil {
		return err
	}
	digest, err := proofcodec.CanonicalDigest(value)
	if err != nil {
		return err
	}
	process := map[string]any{"pid": os.Getpid(), "started_at": float64(created.UnixNano()) / 1e9, "request_digest": digest, "child_start_attempted": false}
	if supervisedOwnedJob(request) {
		pgid, err := proofcodec.NativeProcessGroupID(os.Getpid())
		if err != nil {
			return err
		}
		process["pgid"] = pgid
	}
	return claimProcess(directory, process)
}

func claimProcess(directory string, process any) error {
	claimed, err := proofcodec.JobClaimed(directory)
	if err != nil {
		return err
	}
	if claimed {
		return &os.PathError{Op: "claim", Path: directory, Err: os.ErrExist}
	}
	body, err := proofcodec.CanonicalBody(process)
	if err != nil {
		return err
	}
	return atomicfile.Publish(filepath.Join(directory, "process.json"), body, 0600, true)
}

// enterChildCall records entry to the child creation boundary before it can
// create a process. Only the recorded owner can change this fact.
func enterChildCall(directory string) error {
	value, err := readJSONFile(filepath.Join(directory, "process.json"))
	if err != nil {
		return err
	}
	process := objectOrEmpty(value)
	if intOf(process["pid"]) != os.Getpid() {
		return fmt.Errorf("child creation differs from the original process owner")
	}
	process["child_start_attempted"] = true
	return writeAtomicJSON(filepath.Join(directory, "process.json"), process)
}

// resolveSpawn enumerates candidates from the command's merged environment.
func resolveSpawn(argv []string, cwd string, request map[string]any) (string, []string) {
	if len(argv) == 0 {
		return "command has no executable", nil
	}
	name := argv[0]
	if filepath.Base(name) != name || filepath.VolumeName(name) != "" {
		return "", executableCandidates(name, mergedEnvMap(request))
	}
	return "", searchCandidates(name, mergedEnvMap(request))
}

// runChild walks the candidate list (in PATH order), relaying stdin and capturing
// stdout/stderr to the job's stream files, and returns the receipt's exit code and
// error text. Each candidate is tried in
// turn; an ENOENT candidate is skipped (nothing recorded); an EACCES or ENOEXEC
// candidate records the first such error and is skipped; the first candidate that
// actually executes wins. The child's merged environment is the parent environment
// updated with the request's environment.
func runChild(dir string, candidates []string, argv []string, cwd, stdin string, request map[string]any, facts map[string]string, cancel <-chan struct{}) (int, string) {
	outF, err := os.OpenFile(filepath.Join(dir, "stdout.log"), os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return 127, err.Error()
	}
	errF, err := os.OpenFile(filepath.Join(dir, "stderr.log"), os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		outF.Close()
		return 127, err.Error()
	}
	defer func() {
		atomicfile.Sync(outF)
		atomicfile.Sync(errF)
		outF.Close()
		errF.Close()
	}()

	var firstErr string
	for _, candidate := range candidates {
		toolPath := candidate
		if !filepath.IsAbs(toolPath) {
			toolPath = filepath.Join(cwd, toolPath)
		}
		toolProof, _ := proofcodec.FileProof(toolPath)
		code, errorMsg, ran := tryExec(candidate, argv, cwd, stdin, request, outF, errF, cancel)
		if ran {
			if facts != nil {
				facts["tool"] = toolPath + " sha256:" + toolProof.SHA256
				var err error
				facts["environment"], err = executionEnvironmentDigest(request)
				if err != nil {
					return 127, err.Error()
				}
			}
			return code, errorMsg
		}
		// Not ran: either ENOENT (continue, not recorded) or a recorded error.
		if errorMsg != "" && firstErr == "" {
			firstErr = errorMsg
		}
	}
	if firstErr != "" {
		return 127, firstErr
	}
	return 127, (&os.PathError{Op: "exec", Path: argv[0], Err: os.ErrNotExist}).Error()
}

func executionEnvironmentDigest(request map[string]any) (string, error) {
	environment := map[string]any{}
	for key, value := range mergedEnvMap(request) {
		environment[key] = value
	}
	return proofcodec.CanonicalDigest(environment)
}

// tryExec attempts to start one PATH candidate. It returns ran=false when the
// exec did not happen (ENOENT, or a recorded EACCES/ENOEXEC error that should let
// the caller continue to the next candidate) and ran=true once a child has been
// started and reaped, in which case code/errorMsg are the receipt values.
func tryExec(candidate string, argv []string, cwd, stdin string, request map[string]any, outF, errF *os.File, cancel <-chan struct{}) (code int, errorMsg string, ran bool) {
	path, args, env := candidate, argv, mergedEnvList(request)
	if raw := request["confinement"]; raw != nil {
		var confinement host.Confinement
		if err := decodeValue(raw, &confinement); err != nil {
			return 127, err.Error(), true
		}
		tool := candidate
		if !filepath.IsAbs(tool) {
			tool = filepath.Join(cwd, tool)
		}
		// The launcher starts whether or not the candidate exists, so the PATH
		// walk skips a missing candidate itself.
		if _, err := os.Stat(tool); errors.Is(err, fs.ErrNotExist) {
			return 0, "", false
		}
		confined, err := confinedArgv(confinement, append([]string{tool}, argv[1:]...))
		if err != nil {
			return 127, err.Error(), true
		}
		path, args = confined[0], confined
		for key, value := range confinement.Environment {
			env = append(env, key+"="+value)
		}
	}
	cmd := &exec.Cmd{
		Path:   path,
		Args:   args,
		Dir:    cwd,
		Env:    env,
		Stdin:  bytes.NewReader([]byte(stdin)),
		Stdout: outF,
		Stderr: errF,
	}
	cmd.SysProcAttr = processowner.Attributes()
	settle, startErr := startChild(cmd, supervisedOwnedJob(request))
	if startErr != nil {
		var errno syscall.Errno
		if errors.As(startErr, &errno) && errno == syscall.ENOENT {
			// Nothing recorded for ENOENT; the caller continues the PATH walk.
			return 0, "", false
		}
		// EACCES, ENOEXEC, and any other errno: record the first and continue.
		return 0, startErr.Error(), false
	}
	if settle != nil {
		defer func() {
			if err := settle(); err != nil {
				code, errorMsg = 127, err.Error()
			}
		}()
	}
	code, errorMsg = waitChild(cmd, cancel)
	return code, errorMsg, true
}

// confinedArgv is the one entry that runs a process formal-gates starts for a
// runner or check under the controller's lent sandbox: the controller's launch
// prefix precedes the process's own argv. A prefix whose launcher is not an
// existing absolute path refuses the process rather than running it
// unconfined.
func confinedArgv(confinement host.Confinement, argv []string) ([]string, error) {
	if confinement.MissingLauncher() {
		return nil, fmt.Errorf("HOST_PERMISSION_UNAVAILABLE: the controller lent no sandbox launcher")
	}
	launcher := confinement.Argv[0]
	info, err := os.Stat(launcher)
	if err != nil {
		return nil, fmt.Errorf("HOST_PERMISSION_UNAVAILABLE: the controller's sandbox launcher %s is unavailable: %w", launcher, err)
	}
	if info.IsDir() {
		return nil, fmt.Errorf("HOST_PERMISSION_UNAVAILABLE: the controller's sandbox launcher %s is a directory", launcher)
	}
	return append(slices.Clone(confinement.Argv), argv...), nil
}

// waitChild reaps the started child and settles its receipt. Cancellation
// terminates the isolated child and records 130 with the cancellation error.
// Independent child exits retain their exit or signal code.
func waitChild(cmd *exec.Cmd, cancel <-chan struct{}) (int, string) {
	type status struct {
		signaled bool
		sig      int
		exitCode int
		err      error
	}
	resCh := make(chan status, 1)
	go func() {
		waitErr := cmd.Wait()
		ws := cmd.ProcessState.Sys().(syscall.WaitStatus)
		var s status
		var exitErr *exec.ExitError
		if waitErr != nil && !errors.As(waitErr, &exitErr) {
			s.err = waitErr
		}
		if ws.Signaled() {
			s.signaled = true
			s.sig = int(ws.Signal())
		} else {
			s.exitCode = ws.ExitStatus()
		}
		resCh <- s
	}()

	terminate := func() {
		signalSupervisedChild(cmd, false)
		select {
		case <-resCh:
		case <-time.After(5 * time.Second):
			signalSupervisedChild(cmd, true)
			<-resCh
		}
	}
	select {
	case <-cancel:
		// Terminate the child and settle its exit before recording cancellation.
		terminate()
		return 130, "owned job was cancelled"
	case s := <-resCh:
		if s.err != nil {
			return 127, s.err.Error()
		}
		if s.signaled {
			return -s.sig, ""
		}
		return s.exitCode, ""
	}
}

// mergedEnvMap returns the parent environment updated with the request's
// environment. The PATH used for bare-name argv[0] resolution is read from this
// merged map, never from the parent process's PATH.
func mergedEnvMap(request map[string]any) map[string]string {
	merged := map[string]string{}
	for _, e := range os.Environ() {
		if i := strings.IndexByte(e, '='); i >= 0 {
			key := e[:i]
			if runtime.GOOS == "windows" {
				key = strings.ToUpper(key)
			}
			merged[key] = e[i+1:]
		}
	}
	if envRaw, ok := request["environment"].(map[string]any); ok {
		for k, v := range envRaw {
			if vs, ok := v.(string); ok {
				if runtime.GOOS == "windows" {
					k = strings.ToUpper(k)
				}
				merged[k] = vs
			}
		}
	}
	delete(merged, supervisedProcessGroupEnv)
	// Native transports retain the wrapper group owned by this supervisor.
	if request["kind"] == "native" && supervisedOwnedJob(request) {
		merged[supervisedProcessGroupEnv] = "true"
	}
	return merged
}

// mergedEnvList is mergedEnvMap rendered as the "KEY=VALUE" slice exec expects.
func mergedEnvList(request map[string]any) []string {
	merged := mergedEnvMap(request)
	out := make([]string, 0, len(merged))
	for k, v := range merged {
		out = append(out, k+"="+v)
	}
	return out
}

// searchCandidates enumerates the PATH candidates for a bare argv[0], in order,
// against the merged environment's PATH. Candidates are not pre-filtered by executability: runChild tries
// each candidate, recording the first EACCES/ENOEXEC and continuing, so the kernel's
// own errno — not a pre-flight Stat — decides which candidate runs. runChild
// performs that walk.
func searchCandidates(name string, env map[string]string) []string {
	pathEnv, ok := env["PATH"]
	if !ok {
		pathEnv = os.Getenv("PATH")
		if runtime.GOOS != "windows" {
			pathEnv = "/bin:/usr/bin"
		}
	}
	out := []string{}
	directories := filepath.SplitList(pathEnv)
	if pathEnv == "" {
		directories = []string{""}
	}
	for _, dir := range directories {
		var cand string
		if dir == "" {
			cand = "." + string(filepath.Separator) + name
		} else {
			cand = filepath.Join(dir, name)
		}
		out = append(out, executableCandidates(cand, env)...)
	}
	return out
}

func executableCandidates(name string, env map[string]string) []string {
	if runtime.GOOS != "windows" {
		return []string{name}
	}
	extensions := env["PATHEXT"]
	if extensions == "" {
		extensions = ".COM;.EXE;.BAT;.CMD"
	}
	candidates := []string{}
	if filepath.Ext(name) != "" {
		candidates = append(candidates, name)
	}
	for _, extension := range filepath.SplitList(extensions) {
		if extension != "" {
			if extension[0] != '.' {
				extension = "." + extension
			}
			candidates = append(candidates, name+extension)
		}
	}
	return candidates
}

func extractArgs(v any) []string {
	list, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(list))
	for _, item := range list {
		s, ok := item.(string)
		if !ok {
			return nil
		}
		out = append(out, s)
	}
	return out
}

func toString(v any) string {
	s, _ := v.(string)
	return s
}

// writeAtomicJSON serialises value with the single canonical encoder and writes
// it through the shared atomic file publisher. The value may be a typed record;
// proofcodec.CanonicalBody routes it through its JSON tags into the canonical encoder, so
// the receipt uses the same canonical bytes without a second JSON encoding.
func writeAtomicJSON(path string, value any) error {
	encoded, err := proofcodec.CanonicalBody(value)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return atomicfile.Publish(path, encoded, 0o600, false)
}

func ensureEmptyStream(path string) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return
	}
	atomicfile.Sync(f)
	f.Close()
}

func supervisedCheck(request map[string]any) bool {
	kind, _ := request["kind"].(string)
	return kind == "approved-development-check" || kind == "approved-qa-check"
}

func supervisedOwnedJob(request map[string]any) bool {
	_, managed := request["engine"]
	return supervisedCheck(request) || request["kind"] == confinedCommandKind || request["kind"] == "native" && managed
}
