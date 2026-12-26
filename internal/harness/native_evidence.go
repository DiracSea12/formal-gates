package harness

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"formal-gates/internal/atomicfile"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	proofcodec "formal-gates/internal/harness/proof"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
)

// NativeUsageSource identifies the metering stream from the issued request and
// its registered handle. Failed and interrupted writers retain measured usage.
func NativeUsageSource(provider, directory string, handle workflow.NativeHandle, requestBody []byte) (string, error) {
	request, err := jsondoc.Decode(requestBody)
	if err != nil {
		return "", fmt.Errorf("invalid JSON in %s: %w", filepath.Join(directory, "native-request.json"), err)
	}
	if ref, err := host.ReadChildInvocation(handle.Provider, handle.Payload); err == nil && ref.Parent != "" {
		_, _, err := observeHostWorker(handle, ref, request, nil)
		if err != nil {
			return "", err
		}
		descriptor, err := host.Lookup(provider)
		if err != nil || descriptor.ID != ref.Provider {
			return "", fmt.Errorf("native usage provider differs from registered child")
		}
		return hostWorkerUsageSource(descriptor, ref)
	}
	impl, err := nativeImplementationFor(provider)
	if err != nil {
		return "", err
	}
	if jsondoc.Get(request, "provider") != provider {
		return "", fmt.Errorf("native start provider differs from original request")
	}
	identity, err := impl.runnerStartIdentity(directory, request)
	if err != nil {
		return "", err
	}
	if impl.usageSource != nil {
		return impl.usageSource(directory, identity, request)
	}
	return filepath.Join(directory, "native-events.jsonl"), nil
}

func hostWorkerUsageSource(descriptor host.Descriptor, ref host.Invocation) (string, error) {
	path := ref.UsageTranscript
	if descriptor.Children.UsageInHostRecord {
		path = ref.Transcript
	}
	if path == "" {
		return "", fmt.Errorf("original child usage transcript is unavailable")
	}
	return path, nil
}

// NativeResultEvidence uses the native adapter's original source verifier.
// Parsed output and original output identity remain distinct evidence.
func NativeResultEvidence(provider, directory string, source map[string]any, services ExecutionServices) ([]byte, string, string, error) {
	if source["source"] == "submission" {
		evidence, err := nativeSubmissionEvidence(provider, directory, source, services)
		return evidence.Answer, evidence.Digest, evidence.Identity, err
	}
	submission, err := nativeResultSubmission(provider, directory, source, services)
	if err != nil {
		return nil, "", "", err
	}
	digest := jsondoc.Text(jsondoc.Get(jsondoc.Get(source["files"], worker.ToolCallsFile), "sha256"))
	if source["source"] == "host" || source["source"] == "managed" {
		digest, err = jsondoc.CanonicalDigest(source)
	}
	return submission.answer(), "sha256:" + digest, jsondoc.Text(source["identity"]), err
}

func nativeResultSubmission(provider, directory string, source map[string]any, services ExecutionServices) (*nativeSubmission, error) {
	switch source["source"] {
	case "host":
		return hostWorkerSubmission(provider, directory, source, services)
	case "managed":
		expected, submission, err := managedResultSource(provider, directory, false, services)
		if err != nil {
			return nil, err
		}
		if !jsondoc.ValuesEqual(source, expected) {
			return nil, fmt.Errorf("stopped worker result differs from its original submitted evidence")
		}
		return submission, nil
	}
	impl, err := nativeImplementationFor(provider)
	if err != nil {
		return nil, err
	}
	submission, err := impl.verifySource(directory, source, services)
	if err != nil {
		return nil, err
	}
	proof := jsondoc.Get(jsondoc.Get(source["files"], worker.ToolCallsFile), "sha256")
	digest, ok := proof.(string)
	if !ok || digest == "" {
		return nil, fmt.Errorf("native result original output proof is missing")
	}
	return submission, nil
}

// A stopped supervisor may have published the managed semantic submission
// before publishing its native completion. The original tool call and process
// evidence prove this result without synthesizing an exit or native answer.
func managedResultSource(provider, directory string, capture bool, services ExecutionServices) (map[string]any, *nativeSubmission, error) {
	process, processErr := readJSONFile(filepath.Join(directory, "exit.json"))
	if processErr == nil {
		request, err := readJSONFile(filepath.Join(directory, "request.json"))
		if err != nil {
			return nil, nil, err
		}
		if refusal := proofcodec.VerifyProcess(directory, jsondoc.Object(process), jsondoc.Object(request)); refusal != "" {
			return nil, nil, fmt.Errorf("%s", refusal)
		}
	} else if !os.IsNotExist(processErr) {
		return nil, nil, processErr
	} else if !NativeJobStopped(directory) {
		return nil, nil, fmt.Errorf("managed result source requires the original stopped process tree")
	}
	identity, err := NativeStartEvidence(provider, directory, services)
	if err != nil {
		return nil, nil, err
	}
	submission, err := submittedToolFacts(directory, "", services)
	if err != nil {
		return nil, nil, err
	}
	paths, err := nativePathEvidence(directory, string(submission.fact().Content), capture, services)
	if err != nil {
		return nil, nil, err
	}
	names, err := nativeToolEvidenceFiles(directory, submission.facts)
	if err != nil {
		return nil, nil, err
	}
	names = append(names, "request.json", "process.json", "native-request.json", "identity.json")
	if processErr == nil {
		names = append(names, "exit.json")
	}
	if paths != nil {
		names = append(names, nativePathsFile)
	}
	files, err := nativeFileProofs(directory, names)
	if err != nil {
		return nil, nil, err
	}
	source := map[string]any{"source": "managed", "provider": provider, "identity": identity, "files": files}
	if paths != nil {
		source["effects"] = paths
	}
	body, err := jsondoc.CanonicalBody(source)
	if err != nil {
		return nil, nil, err
	}
	plain, err := jsondoc.Decode(body)
	return jsondoc.Object(plain), submission, err
}

// NativeWorkerResultEvidence carries only facts covered by the original source.
func NativeWorkerResultEvidence(provider, directory string, source map[string]any, services ExecutionServices) (worker.ResultSource, error) {
	if source["source"] == "submission" {
		return nativeSubmissionEvidence(provider, directory, source, services)
	}
	identity := jsondoc.Text(source["identity"])
	submission, err := nativeResultSubmission(provider, directory, source, services)
	if err != nil {
		return worker.ResultSource{}, err
	}
	if submission.fact().Job != directory {
		return worker.ResultSource{}, ErrSemanticSubmissionMissing
	}
	result, err := submission.result(identity)
	if impl, lookupErr := nativeImplementationFor(provider); lookupErr == nil && impl.continuation != nil {
		result.Continuation = func() (workflow.NativeHandle, error) {
			return impl.continuation(directory, identity)
		}
	}
	return result, err
}

func workerLocationFacts(facts []nativeToolFact) []worker.LocationFact {
	var result []worker.LocationFact
	for _, fact := range facts {
		result = append(result, worker.LocationFact{Kind: fact.Kind, Paths: fact.Paths, Content: fact.Content})
	}
	return result
}

// nativeToolFacts reads the published tool facts bound to the request that
// requestOf reads for the directory.
func nativeToolFacts(directory string, requestOf func(string) (any, string, error)) ([]nativeToolFact, error) {
	body, err := atomicfile.ReadFile(filepath.Join(directory, nativeToolContextFile))
	if os.IsNotExist(err) {
		if _, callsErr := os.Stat(filepath.Join(directory, worker.ToolCallsFile)); os.IsNotExist(callsErr) {
			return nil, nil
		}
	}
	if err != nil {
		return nil, err
	}
	var context nativeToolContext
	if err := json.Unmarshal(body, &context); err != nil {
		return nil, err
	}
	request, digest, err := requestOf(directory)
	if digest == "" || digest != context.RequestDigest {
		return nil, fmt.Errorf("native tool context differs from original request")
	}
	if err != nil {
		return nil, err
	}
	return nativeToolFactsAt(directory, context, request, digest)
}

func nativeToolFactsAt(directory string, context nativeToolContext, request any, requestDigest string) ([]nativeToolFact, error) {
	if resolveNativePath(jsondoc.Text(jsondoc.Get(request, "workspace"))) != context.Workspace {
		return nil, fmt.Errorf("native tool context differs from original workspace")
	}
	if context.Action != "" && jsondoc.Text(jsondoc.Get(jsondoc.Get(jsondoc.Get(request, "engine"), "workerMaterial"), "actionId")) != context.Action {
		return nil, fmt.Errorf("native tool context differs from original action")
	}
	path := filepath.Join(directory, "tool-facts.jsonl")
	if context.Action != "" {
		path = filepath.Join(filepath.Dir(directory), "tool-facts.jsonl")
	}
	file, err := os.Open(path)
	if os.IsNotExist(err) && context.FactCount == 0 {
		return []nativeToolFact{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()
	facts := []nativeToolFact{}
	digest := sha256.New()
	scan := bufio.NewScanner(file)
	scan.Buffer(make([]byte, 4096), int(^uint(0)>>1))
	for len(facts) < context.FactCount && scan.Scan() {
		digest.Write(scan.Bytes())
		digest.Write([]byte{'\n'})
		var fact nativeToolFact
		if err := json.Unmarshal(scan.Bytes(), &fact); err != nil {
			return nil, err
		}
		facts = append(facts, fact)
	}
	if err := scan.Err(); err != nil {
		return nil, err
	}
	if len(facts) != context.FactCount {
		return nil, fmt.Errorf("native tool context facts are incomplete")
	}
	if hex.EncodeToString(digest.Sum(nil)) != context.FactDigest {
		return nil, fmt.Errorf("native tool facts differ from original context")
	}
	verified := map[string]string{directory: requestDigest}
	for _, fact := range facts {
		if err := context.verifyFact(directory, fact, verified); err != nil {
			return nil, err
		}
	}
	return facts, nil
}

// NativeEvidenceRecord publishes or reads only original native execution evidence.
// Transport grants no execution qualification and does not advance the run.
type NativeEvidenceRecord struct {
	RequestDigest string            `json:"requestDigest"`
	Events        []json.RawMessage `json:"events,omitempty"`
	Event         json.RawMessage   `json:"event,omitempty"`
	Offset        *int64            `json:"offset,omitempty"`
	Observation   json.RawMessage   `json:"observation,omitempty"`
	Read          string            `json:"read,omitempty"`
}

func RecordNativeEvidence(operation workflow.ExecutionOperation, caller host.Call, record NativeEvidenceRecord, services ExecutionServices) (map[string]any, error) {
	if caller.Provider != operation.Provider || operation.Parent == "" || caller.Session != operation.Parent || caller.Parent != "" || record.RequestDigest != operation.RequestDigest {
		return nil, fmt.Errorf("native evidence differs from its original parent or execution request")
	}
	descriptor, err := host.Lookup(operation.Provider)
	if err != nil {
		return nil, err
	}
	implementation, err := nativeImplementationFor(descriptor.InstallName)
	if err != nil {
		return nil, err
	}
	if implementation.recordEvidence == nil {
		return nil, fmt.Errorf("native evidence transport unavailable for %s", operation.Provider)
	}
	selections := 0
	if record.Events != nil {
		selections++
	}
	if len(record.Event) != 0 || record.Offset != nil {
		if len(record.Event) == 0 || record.Offset == nil || *record.Offset < 0 {
			return nil, fmt.Errorf("native event requires its original evidence offset")
		}
		selections++
	}
	if len(record.Observation) != 0 {
		selections++
	}
	if record.Read != "" {
		selections++
	}
	if selections != 1 {
		return nil, fmt.Errorf("select exactly one original event snapshot, observation or evidence read")
	}
	if services.EvidenceWindow == nil {
		return nil, fmt.Errorf("native evidence requires its original execution window")
	}
	access, err := services.EvidenceWindow(operation.Directory, strings.TrimPrefix(operation.RequestDigest, "sha256:"), false)
	if err != nil {
		return nil, err
	}
	defer access.Release()
	return implementation.recordEvidence(operation, record, services.HostProcess)
}

func hostProcessPath(directory string) string {
	return filepath.Join(directory, "native-host.json")
}

// recordHostProcess keeps the identity of the host that runs a native child.
// Without a known host, only the child's own events can prove its end.
func recordHostProcess(directory string, pid int) error {
	process, known := identifyProcess(pid)
	if !known {
		return nil
	}
	return writeAtomicJSON(hostProcessPath(directory), process)
}
