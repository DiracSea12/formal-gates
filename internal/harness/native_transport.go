package harness

// The shared mechanics every native host transport uses. A native
// transport is always the
// same machine: spawn one host process, speak line-delimited JSON over its
// stdio, keep a routing-only trace, answer the host's own client-directed
// requests and write the original source evidence. Only the launch arguments
// and the protocol sequence belong to an adapter, supplied as plain hooks.
//
// Protocol frames and routing trace records use canonical JSON (sorted keys,
// compact). Source receipts use the shared atomic JSON writer; submitted
// semantics retain their original bytes, and routing trace records are appended.
//
// Decoded values are plain Go values (map[string]any, []any, string, bool,
// nil) with number literals kept as json.Number so the canonical encoder can
// re-render them exactly. Decision points state their business meaning
// explicitly: an integer turn counter, a non-empty session id or a binding
// with entries.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"formal-gates/internal/atomicfile"
	"formal-gates/internal/coordination"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
	proofcodec "formal-gates/internal/harness/proof"
	"formal-gates/internal/host"
	"formal-gates/internal/processowner"
)

// nativeUnbounded is the request timeout marker for "the host decides how long
// its own turn takes": no per-message wait and no total deadline. It is not an
// infinity - the host's own turn length is the only limit.
const nativeUnbounded time.Duration = -1

// nativeUnsupportedMethod is the compatibility answer for optional client
// capabilities: the host defines this code as "client method not implemented".
const nativeUnsupportedMethod = -32601

// nativeSourceFiles is the evidence a native run must leave behind, in the
// order the receipt proofs them.
var nativeSourceFiles = []string{"native-source.json", "native-events.jsonl", "answer.json"}

// --- typed errors -------------------------------------------------------------

// bindingError reports binding failures that prevent work from starting.
type bindingError struct{ message string }

func (e *bindingError) Error() string { return e.message }

// blockedError reports a blocked native run. host marks a failure the
// platform host itself produced: its own error answer, a closed connection or
// an unanswered request. model marks a terminal model execution failure,
// which consumes a business attempt when the failure is accepted.
type blockedError struct {
	message           string
	host              bool
	model             bool
	programRecognized bool
	cause             error
}

func (e *blockedError) Error() string { return e.message }

func (e *blockedError) Unwrap() error { return e.cause }

func (e *blockedError) Is(target error) bool {
	return target == host.ErrNativeProgramRecognized && e.programRecognized
}

// modelOutputError reports that the platform rejected the model's own output
// as malformed (for example tool input that is not valid JSON). It is a model
// execution failure; the failure consumes a business attempt.
type modelOutputError struct{ prefix, output string }

func (e *modelOutputError) Error() string { return e.prefix + "_OUTPUT: " + e.output }

// nativeModelOutputFailure recognizes the platform's explicit malformed-output
// diagnostics only on failed protocol/result channels; it never repairs JSON.
func nativeModelOutputFailure(prefix string, failure any) error {
	raw := textOf(failure)
	if getOf(failure, "code") == "MALFORMED_RESPONSE" ||
		getOf(getOf(failure, "data"), "code") == "MALFORMED_RESPONSE" ||
		getOf(getOf(failure, "error"), "code") == "MALFORMED_RESPONSE" ||
		strings.Contains(raw, "tool input is invalid JSON") {
		return &modelOutputError{prefix: prefix, output: raw}
	}
	return nil
}

// duplicateKeyError reports a repeated object key in a native document.
type duplicateKeyError struct{ key string }

func (e *duplicateKeyError) Error() string { return "duplicate JSON field: " + e.key }

// nativeErrorText records a typed error family once, followed by its message.
// Untyped request, file and spawn errors retain their own text.
func nativeErrorText(err error) string {
	switch typed := err.(type) {
	case *blockedError:
		return "RuntimeBlocked: " + typed.message
	case *bindingError:
		return "HarnessError: " + typed.message
	case *modelOutputError:
		return "ModelOutput: " + typed.Error()
	default:
		return err.Error()
	}
}

var (
	nativeErrorFamily = regexp.MustCompile(`^(?:RuntimeBlocked|HarnessError|ModelOutput): `)
	recordedErrorCode = regexp.MustCompile(`^[A-Z][A-Z0-9]*(?:_[A-Z0-9]+)+: `)
)

// OriginalError returns a recorded failure's own message without its error
// family and code, and whether it carries a family nativeErrorText wrote.
func OriginalError(reason string) (message string, native bool) {
	message = nativeErrorFamily.ReplaceAllString(reason, "")
	native = message != reason
	return recordedErrorCode.ReplaceAllString(message, ""), native
}

// --- JSON decoding and decoded-value access -----------------------------------

// readJSONFile decodes a single evidence or request document.
func readJSONFile(path string) (any, error) {
	value, _, err := readJSONFileBytes(path)
	return value, err
}

func readJSONFileBytes(path string) (any, []byte, error) {
	data, err := atomicfile.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	value, err := decodeNativeJSON(data)
	if err != nil {
		return nil, data, fmt.Errorf("invalid JSON in %s: %w", path, err)
	}
	return value, data, nil
}

// nativeRequest reads the request through the host worker read sampled for
// this directory, so the checks for one result share the original request.
func (services ExecutionServices) nativeRequest(directory string) (any, string, error) {
	if read := hostWorkerReadFor(directory, services); read != nil {
		return read.request, strings.TrimPrefix(read.requestDigest, "sha256:"), nil
	}
	return readNativeRequest(directory)
}

// readNativeRequest obtains the decoded request and digest from the same bytes.
func readNativeRequest(directory string) (any, string, error) {
	value, digest, err := readSignedNativeRequest(directory)
	return value, strings.TrimPrefix(digest, "sha256:"), err
}

func readSignedNativeRequest(directory string) (any, string, error) {
	value, body, err := readJSONFileBytes(filepath.Join(directory, "native-request.json"))
	if body == nil {
		return value, "", err
	}
	return value, definition.Digest(body), err
}

// decodeNativeJSON decodes one JSON document: number literals keep their text
// (json.Number) so the canonical encoder re-renders them exactly, and
// anything after the document is an error.
func decodeNativeJSON(raw []byte) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	if err := expectDocumentEnd(decoder); err != nil {
		return nil, err
	}
	return value, nil
}

// decodeUniqueKeys is decodeNativeJSON with a repeated
// object key is refused instead of collapsed.
func decodeUniqueKeys(raw []byte) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	value, err := decodeUniqueValue(decoder)
	if err != nil {
		return nil, err
	}
	if err := expectDocumentEnd(decoder); err != nil {
		return nil, err
	}
	return value, nil
}

func expectDocumentEnd(decoder *json.Decoder) error {
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return errors.New("extra data after the JSON document")
	}
	return nil
}

// decodeUniqueValue walks one decoder token stream building plain values and
// refusing repeated object keys.
func decodeUniqueValue(decoder *json.Decoder) (any, error) {
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	delim, isDelim := token.(json.Delim)
	if !isDelim {
		return token, nil // string, json.Number, bool or nil
	}
	switch delim {
	case '{':
		object := map[string]any{}
		for decoder.More() {
			keyToken, err := decoder.Token()
			if err != nil {
				return nil, err
			}
			key, ok := keyToken.(string)
			if !ok {
				return nil, fmt.Errorf("invalid object key %v", keyToken)
			}
			if _, exists := object[key]; exists {
				return nil, &duplicateKeyError{key: key}
			}
			value, err := decodeUniqueValue(decoder)
			if err != nil {
				return nil, err
			}
			object[key] = value
		}
		if _, err := decoder.Token(); err != nil { // consume '}'
			return nil, err
		}
		return object, nil
	case '[':
		array := []any{}
		for decoder.More() {
			item, err := decodeUniqueValue(decoder)
			if err != nil {
				return nil, err
			}
			array = append(array, item)
		}
		if _, err := decoder.Token(); err != nil { // consume ']'
			return nil, err
		}
		return array, nil
	}
	return nil, fmt.Errorf("unexpected delimiter %v", delim)
}

// entryOf is v[key] over a decoded object; the second result reports presence
// (null counts).
func entryOf(v any, key string) (any, bool) {
	if object, ok := v.(map[string]any); ok {
		value, present := object[key]
		return value, present
	}
	return nil, false
}

// getOf returns nil when the key is absent.
func getOf(v any, key string) any {
	value, _ := entryOf(v, key)
	return value
}

// getOrOf uses the fallback only when the key is absent.
func getOrOf(v any, key string, fallback any) any {
	if value, ok := entryOf(v, key); ok {
		return value
	}
	return fallback
}

// mustEntry is a required field of a decoded object; a missing key is a
// malformed document, not a business refusal.
func mustEntry(v any, key string) (any, error) {
	if value, ok := entryOf(v, key); ok {
		return value, nil
	}
	return nil, fmt.Errorf("missing JSON field %q", key)
}

// listOf is v as an array; anything else (absent included) is empty.
func listOf(v any) []any {
	if list, ok := v.([]any); ok {
		return list
	}
	return nil
}

// objectOrEmpty coerces a decoded value to an object: anything but an object
// (absent and null included) is empty. The live host always answers objects
// where this is used.
func objectOrEmpty(v any) map[string]any {
	if object, ok := v.(map[string]any); ok {
		return object
	}
	return map[string]any{}
}

// textOf renders a decoded JSON value as text: a string verbatim, every other
// value as its canonical JSON. Error texts embed host-controlled values
// (a stop reason, a turn-end reason), and canonical JSON is this
// implementation's value rendering.
func textOf(v any) string {
	switch typed := v.(type) {
	case nil:
		return "null"
	case string:
		return typed
	default:
		encoded, err := proofcodec.CanonicalJSON(typed)
		if err != nil {
			return fmt.Sprintf("%v", v)
		}
		return string(encoded)
	}
}

// Equality at decision points is verify.go's proofcodec.ValuesEqual: two decoded JSON
// values are equal when they denote the same value, numbers compared exactly
// across representations (this package's int counters and proof sizes meet the
// host's decoded literals). A bool is never equal to a number.

// isIntegerLiteral reports a decoded integer literal of any magnitude. The
// native turn number is an integer counter; a float literal, a string or a
// bool is not a turn.
func isIntegerLiteral(v any) bool {
	number, ok := v.(json.Number)
	return ok && !strings.ContainsAny(number.String(), ".eE")
}

// --- paths ---------------------------------------------------------------------

func nativeExecutablePath(executable string) (string, string, error) {
	path, err := exec.LookPath(executable)
	source := "PATH"
	if filepath.IsAbs(executable) || strings.ContainsAny(executable, `/\`) {
		source = "configured"
	}
	return path, source, err
}

// A bundled launcher can shadow a standalone CLI with the same command.
// Keep LookPath's executable and extension checks for each later directory.
func nativeStandaloneCLI(name string, bundled func(string) bool) (string, string, error) {
	path, source, err := nativeExecutablePath(name)
	if err != nil || !bundled(resolveNativePath(path)) {
		return path, source, err
	}
	dirs := filepath.SplitList(os.Getenv("PATH"))
	first := slices.IndexFunc(dirs, func(dir string) bool { return filepath.Clean(dir) == filepath.Dir(path) })
	for _, dir := range dirs[first+1:] {
		if !filepath.IsAbs(dir) {
			continue
		}
		candidate, err := exec.LookPath(filepath.Join(dir, name))
		if err == nil && !bundled(resolveNativePath(candidate)) {
			return candidate, source, nil
		}
	}
	return "", "", host.ErrNativeProgramRecognized
}

// For platforms without a public desktop execution interface, only automatic
// discovery tries aliases or checks for a separate desktop installation.
func nativeCLIOnly(executable string, desktop func(string) bool, installed func() bool, commands ...string) (string, string, error) {
	if executable != "" && executable != commands[0] {
		path, source, err := nativeExecutablePath(executable)
		if err != nil {
			// A configured desktop payload can be a script without an executable suffix.
			if source != "configured" || !nativeRegularFile(executable) {
				return "", "", err
			}
			path = executable
		}
		if desktop(resolveNativePath(path)) {
			return "", "", host.ErrNativeProgramRecognized
		}
		return path, source, err
	}
	var missing error
	for _, command := range commands {
		path, source, err := nativeStandaloneCLI(command, desktop)
		if err == nil {
			return path, source, nil
		}
		if missing != host.ErrNativeProgramRecognized {
			missing = err
		}
	}
	if missing == host.ErrNativeProgramRecognized || installed() {
		return "", "", host.ErrNativeProgramRecognized
	}
	return "", "", missing
}

func nativeBundleMatch(patterns []string) func(string) bool {
	return func(path string) bool {
		if runtime.GOOS == "windows" {
			path = strings.ToLower(path)
		}
		for _, pattern := range patterns {
			if runtime.GOOS == "windows" {
				pattern = strings.ToLower(pattern)
			}
			if matches, _ := filepath.Match(pattern, path); matches {
				return true
			}
		}
		return false
	}
}

// nativeRegularFile reports a regular file: it follows symlinks and refuses
// directories and anything that fails to stat.
func nativeRegularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

// nativeAnchorLaunch derives a bundled file inside the install root a PATH
// launcher anchors: each name found on PATH names its own install directory,
// joined with relParts, and a regular file there is the hit. The source is
// "PATH" because the anchor itself came off PATH.
func nativeAnchorLaunch(names []string, relParts ...string) (string, string, bool) {
	for _, name := range names {
		anchor, err := exec.LookPath(name)
		if err != nil {
			continue
		}
		candidate := filepath.Join(append([]string{filepath.Dir(resolveNativePath(anchor))}, relParts...)...)
		if nativeRegularFile(candidate) {
			return resolveNativePath(candidate), "PATH", true
		}
	}
	return "", "", false
}

// compareNativeBundlePaths orders numeric components by value and uses
// lexical order for the remaining path characters.
func compareNativeBundlePaths(left, right string) int {
	originalLeft, originalRight := left, right
	for left != "" && right != "" {
		leftDigits, rightDigits := 0, 0
		for leftDigits < len(left) && left[leftDigits] >= '0' && left[leftDigits] <= '9' {
			leftDigits++
		}
		for rightDigits < len(right) && right[rightDigits] >= '0' && right[rightDigits] <= '9' {
			rightDigits++
		}
		if leftDigits > 0 && rightDigits > 0 {
			l, r := strings.TrimLeft(left[:leftDigits], "0"), strings.TrimLeft(right[:rightDigits], "0")
			if len(l) < len(r) {
				return -1
			}
			if len(l) > len(r) {
				return 1
			}
			if order := strings.Compare(l, r); order != 0 {
				return order
			}
			left, right = left[leftDigits:], right[rightDigits:]
			continue
		}
		if order := strings.Compare(left[:1], right[:1]); order != 0 {
			return order
		}
		left, right = left[1:], right[1:]
	}
	if order := strings.Compare(left, right); order != 0 {
		return order
	}
	return strings.Compare(originalLeft, originalRight)
}

// nativeFixedLaunch keeps candidate-list priority; each glob selects its
// greatest numeric version, with a regular file required for a bundle hit.
func nativeFixedLaunch(candidates ...string) (string, string, bool) {
	for _, pattern := range candidates {
		matches, err := filepath.Glob(pattern)
		if err != nil || len(matches) == 0 {
			continue
		}
		candidate := slices.MaxFunc(matches, compareNativeBundlePaths)
		if nativeRegularFile(candidate) {
			return resolveNativePath(candidate), "bundle", true
		}
	}
	return "", "", false
}

// nativeEditorExtensionRoots names the per-editor extension directories
// bundled provider installs ship under.
func nativeEditorExtensionRoots() []string {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	roots := make([]string, 0, 4)
	for _, name := range []string{".vscode", ".cursor", ".windsurf", ".vscode-server"} {
		roots = append(roots, filepath.Join(home, name, "extensions"))
	}
	return roots
}

// resolveNativePath resolves an absolute, cleaned path and its existing symlinks.
// Missing trailing components retain the resolved nearest existing prefix.
func resolveNativePath(path string) string {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return filepath.Clean(path)
	}
	return vcs.CanonicalPath(absolute)
}

// fileProofOf returns the content proof, or a blockedError carrying the
// refusal text for a missing/unreadable file.
func fileProofOf(path string) (map[string]any, error) {
	proof, refusal := proofcodec.FileProof(path)
	if refusal != "" {
		return nil, &blockedError{message: refusal}
	}
	return map[string]any{"sha256": proof.SHA256, "size": proof.Size}, nil
}

func nativeFileProofs(directory string, names []string) (map[string]any, error) {
	files := make(map[string]any, len(names))
	for _, name := range names {
		proof, err := fileProofOf(filepath.Join(directory, name))
		if err != nil {
			return nil, err
		}
		files[name] = proof
	}
	return files, nil
}

// nativeArgv is the spawn argv for a captured launch: the executable, its
// script operand when the binding names one, then the command's arguments.
func nativeArgv(launch map[string]any, args ...string) []string {
	executable, _ := getOf(launch, "executable").(string)
	argv := []string{executable}
	if script, _ := getOf(launch, "script").(string); script != "" {
		argv = append(argv, script)
	}
	return append(argv, args...)
}

// verifyNativeSource checks a result source for adapters without their own
// verifySource: provider and identity must match, the proof set must be
// exactly the original evidence files, and each proof must still hold against
// the directory.
func verifyNativeSource(directory string, source any, provider string, services ExecutionServices) (*nativeSubmission, error) {
	original, err := verifyNativeSourceFiles(directory, source, provider)
	if err != nil {
		return nil, err
	}
	submission, err := verifySubmittedFacts(directory, "", original, services)
	if err != nil {
		return nil, err
	}
	facts, err := nativeEffects(directory, submission.fact().Content, services)
	if err != nil {
		return nil, err
	}
	if facts != nil && !proofcodec.ValuesEqual(getOf(source, "effects"), facts) {
		return nil, &blockedError{message: "EVIDENCE_CHANGED: native terminal path facts"}
	}
	return submission, nil
}

func verifyNativeSourceFiles(directory string, source any, provider string) ([]nativeToolFact, error) {
	object, ok := source.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("source must be a JSON object")
	}
	identity, _ := getOf(object, "identity").(string)
	if !proofcodec.ValuesEqual(getOf(object, "provider"), provider) || identity == "" {
		return nil, &blockedError{message: "NATIVE_BINDING: missing or different provider/identity"}
	}
	proofs := objectOrEmpty(getOrOf(object, "files", nil))
	facts, err := nativeToolFacts(directory, readNativeRequest)
	if err != nil {
		return nil, err
	}
	expectedFiles, err := nativeEvidenceFiles(directory, facts)
	if err != nil {
		return nil, err
	}
	if !sameKeySet(proofs, expectedFiles) {
		return nil, &blockedError{message: "EVIDENCE_MISSING: native source proofs absent"}
	}
	return facts, verifyNativeSourceProofs(directory, proofs)
}

func verifyNativeSourceProofs(directory string, proofs map[string]any) error {
	for name, bound := range proofs {
		proof, err := fileProofOf(filepath.Join(directory, textOf(name)))
		if err != nil {
			return err
		}
		if !proofcodec.ValuesEqual(proof, bound) {
			return &blockedError{message: "EVIDENCE_CHANGED: " + textOf(name)}
		}
	}
	return nil
}

func forEachNativeEvent(directory string, handle func(any) error) error {
	return forEachNativeLine(directory, func(_, line string) error {
		value, err := decodeNativeJSON([]byte(line))
		if err != nil {
			return err
		}
		return handle(value)
	})
}

func forEachNativeLine(directory string, handle func(path, line string) error) error {
	return forEachEventLine(filepath.Join(directory, "native-events.jsonl"), handle)
}

func forEachEventLine(path string, handle func(path, line string) error) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	return forEachEventLineReader(file, func(line string) error { return handle(path, line) })
}

func forEachEventLineReader(in io.Reader, handle func(string) error) error {
	reader := bufio.NewReaderSize(in, 64*1024)
	for {
		line, readErr := readNativeLine(reader)
		// A yielded line is handled even when it is empty after terminator
		// stripping (an empty line is a non-JSON failure); the empty read at
		// clean EOF is not a line at all.
		if line != "" || readErr == nil {
			if err := handle(line); err != nil {
				return err
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return nil
			}
			return readErr
		}
	}
}

// Submitted semantics are payload evidence; native events still prove completion.
func writeSubmittedAnswer(directory, turnID string, services ExecutionServices) (*nativeSubmission, error) {
	submission, err := submittedToolFacts(directory, turnID, services)
	if err != nil {
		return nil, err
	}
	body := submission.fact().Content
	path := filepath.Join(directory, "answer.json")
	original, err := os.ReadFile(path)
	if err == nil {
		if !bytes.Equal(original, body) {
			return nil, &blockedError{message: "NATIVE_RESULT: saved semantics differ from original tool submission"}
		}
		return submission, nil
	}
	if !os.IsNotExist(err) {
		return nil, err
	}
	if _, err := nativePathEvidence(directory, string(body), true, services); err != nil {
		return nil, err
	}
	return submission, os.WriteFile(path, body, 0600)
}

// ErrSemanticSubmissionMissing identifies a completed model's omitted result;
// unavailable or inconsistent evidence retains its original error.
var ErrSemanticSubmissionMissing = &blockedError{message: "NATIVE_RESULT: current invocation has no submitted semantic tool evidence"}

func submittedSemantics(directory string, services ExecutionServices) ([]byte, error) {
	submission, err := submittedToolFacts(directory, "", services)
	if err != nil {
		return nil, err
	}
	return submission.fact().Content, nil
}

// File proofs cover the full context. Locations in a worker result end at its submission.
type nativeSubmission struct {
	facts []nativeToolFact
	index int
}

func (s nativeSubmission) fact() nativeToolFact { return s.facts[s.index] }

func submittedToolFacts(directory, turnID string, services ExecutionServices) (*nativeSubmission, error) {
	facts, err := nativeToolFacts(directory, services.nativeRequest)
	if err != nil {
		return nil, err
	}
	return verifySubmittedFacts(directory, turnID, facts, services)
}

func verifySubmittedFacts(directory, turnID string, facts []nativeToolFact, services ExecutionServices) (*nativeSubmission, error) {
	if facts == nil && hostWorkerReadFor(directory, services) == nil {
		if _, err := fileProofOf(filepath.Join(directory, "native-request.json")); err != nil {
			return nil, err
		}
	}
	if err := verifyEditCheckFacts(facts); err != nil {
		return nil, err
	}
	for i := len(facts) - 1; i >= 0; i-- {
		fact := facts[i]
		if fact.Kind != "semantics" || resolveNativePath(fact.Job) != resolveNativePath(directory) ||
			turnID != "" && fact.TurnID != turnID {
			continue
		}
		if err := verifySemanticCall(directory, fact.Content, fact.TurnID, services); err != nil {
			return nil, err
		}
		return &nativeSubmission{facts: facts, index: i}, nil
	}
	return nil, ErrSemanticSubmissionMissing
}

// evidenceSource is the receipt every host returns: provider, identity, the
// caller's extra keys and the original evidence file proofs.
func (submission *nativeSubmission) evidenceSource(directory, provider string, identity any, extra map[string]any, services ExecutionServices) (map[string]any, error) {
	receipt := map[string]any{"provider": provider, "identity": identity}
	for key, value := range extra {
		receipt[key] = value
	}
	names, err := nativeEvidenceFiles(directory, submission.facts)
	if err != nil {
		return nil, err
	}
	files, err := nativeFileProofs(directory, names)
	if err != nil {
		return nil, err
	}
	receipt["files"] = files
	facts, err := nativeEffects(directory, submission.fact().Content, services)
	if err != nil {
		return nil, err
	}
	if facts != nil {
		receipt["effects"] = facts
	}
	return receipt, nil
}

// --- the transport client ------------------------------------------------------

// nativeReply is a client-directed request's answer: the payload plus its
// recorded status.
type nativeReply struct {
	payload    map[string]any
	status     string
	afterWrite func(error)
}

// nativeAnswerChoice is one delivered user decision for a held native
// interaction: a chosen host-offered option id, input, decline, or cancel.
type nativeAnswerChoice struct {
	Cancel   bool
	Decline  bool
	OptionID string
	Answers  any
}

// nativeInteractionSpec is one host's declaration of an original native request
// this transport holds for a user decision instead of answering inline:
// each adapter declares its original question and reply-frame contract. Every function is
// pure: the spec never touches client state, so the shared mechanics can hold,
// re-announce-track, validate and deliver on any transport.
type nativeInteractionSpec struct {
	// method is the native method or hook event name this spec holds.
	method string
	// requestID derives the stable logical identity of the request. DSH's ACP
	// has no id inside the params, so the frame id is it; ZCode re-announces
	// the same request under fresh frame ids, so its requestId param is it.
	requestID func(params map[string]any, frameID any) (string, error)
	// summary renders the request body for the pending listing.
	summary func(params map[string]any) string
	// options returns the host's original options verbatim for the pending
	// record (nil becomes an empty list on disk).
	options func(params map[string]any) any
	// body picks the params members the pending record persists verbatim next
	// to the options, under the host's own field names (the same "host payload
	// verbatim" rule): what the user must see to decide. Present keys only;
	// nil persists nothing beyond the summary and options.
	body func(params map[string]any) map[string]any
	// project derives display, action and answer semantics from the original
	// pending body. The projection is never persisted.
	project func(record map[string]any) nativeInteractionProjection
	// reply builds the reply payload (result/error members, no envelope, no
	// id) for one validated choice, or refuses a choice the host never
	// offered. The frame shape is each host's own, reverse-read from its
	// protocol implementation and cited in the adapter.
	reply func(params map[string]any, choice nativeAnswerChoice) (map[string]any, error)
}

type nativeInteractionSpecs []nativeInteractionSpec

func (specs nativeInteractionSpecs) lookup(method string, _ map[string]any) *nativeInteractionSpec {
	for i := range specs {
		if specs[i].method == method {
			return &specs[i]
		}
	}
	return nil
}

// nativeHooks is everything an adapter supplies on top of the shared transport
// mechanics. The zero value is the
// plain {id, method, params} JSON-RPC shape with a 60s bounded default.
type nativeHooks struct {
	// Transport failures are prefixed so evidence names the transport.
	transportPrefix string
	requestPrefix   string
	// How long one request waits, and whether that budget is total or per
	// message. A bounded request must not outlive its total deadline.
	defaultTimeout time.Duration
	bounded        bool
	// The session lifecycle call every host exposes under the same name.
	closeMethod string
	// Reader key and wording: hosts name their own "output ended" signal.
	closedKey      string
	closedMessage  string
	invalidMessage string
	// The client-directed requests this transport holds for a user decision
	// instead of answering inline.
	interactions nativeInteractionSpecs

	identify func(c *nativeClient) any
	envelope func(value map[string]any) map[string]any
	// evidence projects persisted events without changing the live response.
	evidence     func(message map[string]any) map[string]any
	respond      func(method string, params any) (*nativeReply, error)
	classify     func(method string, errValue any, params map[string]any) error
	notification func(message any)
	// received observes each persisted inbound frame and can reject its facts.
	received func(message any) error
	// observeError keeps a turn-scoped diagnostic on the original protocol.
	observeError func(params map[string]any) bool
	// recordRequest retains selected original requests alongside their replies.
	recordRequest func(message map[string]any) bool
	// deferReverse lets the owner answer the original frame once its native
	// identity has been acknowledged.
	deferReverse func(message map[string]any) bool
}

// Owners replace per-turn callbacks on a live client from its request
// goroutine, so these accessors read their one field through a pointer instead
// of copying every hook on the reader goroutine.
func (h *nativeHooks) closedKeyOr() string {
	if h.closedKey != "" {
		return h.closedKey
	}
	return "closed"
}

func (h *nativeHooks) closedMessageOr() string {
	if h.closedMessage != "" {
		return h.closedMessage
	}
	return "Native output closed"
}

func (h *nativeHooks) invalidMessageOr() string {
	if h.invalidMessage != "" {
		return h.invalidMessage
	}
	return "Invalid native protocol output"
}

func (h *nativeHooks) closeMethodOr() string {
	if h.closeMethod != "" {
		return h.closeMethod
	}
	return "session/close"
}

func (h *nativeHooks) defaultTimeoutOr() time.Duration {
	if h.defaultTimeout > 0 {
		return h.defaultTimeout
	}
	return 60 * time.Second
}

// nativePendingHold is one held native interaction's live state: the record
// the evidence file carries plus everything a later answer needs to reply in
// the host's own frame shape.
type nativePendingHold struct {
	requestID string
	method    string
	// frameID is the inbound frame id the reply will answer: the latest one
	// seen for this logical request, so a re-announcing host is answered on
	// its freshest frame.
	frameID any
	params  map[string]any
	spec    *nativeInteractionSpec
	// send returns an optional completion callback. It runs after receipt
	// publication, with no answer or state lock held.
	send    func(map[string]any) (func(error), error)
	status  string // pending | delivered | invalidated
	summary string
	options any
	// body is the spec-picked params payload the pending record persists
	// verbatim (nil: none).
	body               map[string]any
	actualAnswerDigest string
	updatedAt          time.Time
}

// nativeAnswerPollInterval is how often a job process polls the answer file
// while a native interaction is held.
const nativeAnswerPollInterval = 200 * time.Millisecond

// nativeConnectionGeneration counts native transports this process created:
// the "连接代次" every pending record carries as the label of the connection
// that held it. Answers carry the same connection value.
var nativeConnectionGeneration int64

// nativeClient is one host process and the JSON request/reply loop over its
// stdio.
type nativeClient struct {
	hooks      nativeHooks
	directory  string
	generation int
	counter    int
	messages   *nativeQueue
	errorsFile *os.File
	traceFile  *os.File
	eventsFile *os.File
	cmd        *exec.Cmd
	settle     func() error
	stdin      io.WriteCloser
	readerDone chan struct{}
	closeOnce  sync.Once
	sendMu     sync.Mutex
	// stateMu guards the held-interaction state.
	stateMu      sync.Mutex
	holdings     []*nativePendingHold
	answerPoller sync.Once
	answerStop   chan struct{}
	waitErr      error

	transientTurns int
}

// newNativeClientWithEnv layers the adapter’s bound environment over the caller’s.
// Adapter values take precedence, including native configuration paths.
func newNativeClientWithEnv(hooks nativeHooks, argv []string, workspace, directory string, environment map[string]string) (*nativeClient, error) {
	c := newNativeInteractionClient(directory)
	c.hooks, c.messages, c.readerDone = hooks, newNativeQueue(), make(chan struct{})
	var opened []io.Closer
	success := false
	defer func() {
		if !success {
			if c.cmd != nil && c.cmd.Process != nil {
				_ = c.cmd.Process.Kill()
				_ = c.cmd.Wait()
				if c.settle != nil {
					_ = c.settle()
				}
			}
			for _, file := range opened {
				_ = file.Close()
			}
		}
	}()
	var err error
	c.errorsFile, err = os.OpenFile(filepath.Join(directory, "host.stderr"),
		os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, fmt.Errorf("cannot open %s: %w", filepath.Join(directory, "host.stderr"), err)
	}
	opened = append(opened, c.errorsFile)
	c.traceFile, err = os.OpenFile(filepath.Join(directory, "protocol.jsonl"),
		os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, fmt.Errorf("cannot open %s: %w", filepath.Join(directory, "protocol.jsonl"), err)
	}
	opened = append(opened, c.traceFile)
	stdinRead, stdinWrite, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("cannot create the stdio pipes: %w", err)
	}
	opened = append(opened, stdinRead, stdinWrite)
	stdoutRead, stdoutWrite, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("cannot create the stdio pipes: %w", err)
	}
	opened = append(opened, stdoutRead, stdoutWrite)
	c.stdin = stdinWrite
	c.cmd = exec.Command(argv[0], argv[1:]...)
	c.cmd.Dir = workspace
	c.cmd.Env = nativeChildEnvironment(environment)
	c.cmd.Stdin = stdinRead
	c.cmd.Stdout = stdoutWrite
	c.cmd.Stderr = c.errorsFile
	c.settle, err = startNativeChild(c.cmd)
	if err != nil {
		return nil, fmt.Errorf("cannot start %s: %w", argv[0], err)
	}
	// The child owns the other ends now.
	stdinRead.Close()
	stdoutWrite.Close()

	var pgid any
	if runtime.GOOS != "windows" {
		group, groupErr := proofcodec.NativeProcessGroupID(c.cmd.Process.Pid)
		if groupErr != nil {
			return nil, groupErr
		}
		pgid = group
	}
	if err := writeAtomicJSON(filepath.Join(directory, "native-process.json"),
		map[string]any{"pid": c.cmd.Process.Pid, "pgid": pgid}); err != nil {
		return nil, err
	}
	c.eventsFile, err = os.OpenFile(filepath.Join(directory, "native-events.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	success = true
	go func() {
		defer close(c.readerDone)
		defer stdoutRead.Close()
		c.collect(stdoutRead)
	}()
	return c, nil
}

func newNativeInteractionClient(directory string) *nativeClient {
	return &nativeClient{
		directory:  directory,
		generation: int(atomic.AddInt64(&nativeConnectionGeneration, 1)),
		answerStop: make(chan struct{}),
	}
}

// nextCounter is the default ident hook's counter, starting at 1.
func (c *nativeClient) nextCounter() int {
	c.counter++
	return c.counter
}

// collect is the read loop: every stdout line is decoded and queued, a routing
// -only trace line is written first, a non-JSON line injects the invalid-output
// closure and stops the loop, and EOF (or a read error, which behaves as EOF)
// injects the output-closed closure behind whatever came before it. The queue
// is unbounded.
func (c *nativeClient) collect(stdout io.Reader) {
	defer c.messages.put(c.closureMessage(c.hooks.closedMessageOr()))
	reader := bufio.NewReaderSize(stdout, 64*1024)
	for {
		line, readErr := readNativeLine(reader)
		// A yielded line is handled even when it is empty after terminator
		// stripping (an empty line is a non-JSON failure); the empty read at
		// clean EOF is not a line at all.
		if line != "" || readErr == nil {
			if !c.handleLine(line) {
				return
			}
		}
		if readErr != nil {
			return
		}
	}
}

// handleLine traces and queues one inbound line; false means stop reading.
func (c *nativeClient) handleLine(line string) bool {
	value, err := decodeNativeJSON([]byte(line))
	if err != nil {
		// A non-JSON line is a transport failure; reading stops here (the
		// deferred EOF closure still lands behind this one).
		c.messages.put(c.closureMessage(c.hooks.invalidMessageOr()))
		return false
	}
	c.traceLine(value)
	c.messages.put(value)
	return true
}

// traceLine appends the routing-only record: {id?, method?}, present keys only
// (a null id counts as present), canonical compact form. Payloads,
// configuration and authentication material never appear.
func (c *nativeClient) traceLine(value any) {
	record := map[string]any{}
	if object, ok := value.(map[string]any); ok {
		if id, present := object["id"]; present {
			record["id"] = id
		}
		if method, present := object["method"]; present {
			record["method"] = method
		}
	}
	text, err := proofcodec.CanonicalJSON(record)
	if err != nil {
		return
	}
	c.traceFile.WriteString(string(text) + "\n")
}

// closureMessage is the synthetic queue entry that ends the transport.
func (c *nativeClient) closureMessage(reason string) map[string]any {
	return map[string]any{c.hooks.closedKeyOr(): reason}
}

// closureOf is the reason this transport cannot continue, or nil. Keys are
// checked in order: the shared 'closed' key first, then this host's own
// closed_key; either one present with a non-empty reason string in ANY inbound
// message counts.
func (c *nativeClient) closureOf(message map[string]any) string {
	for _, key := range []string{"closed", c.hooks.closedKeyOr()} {
		if reason, ok := message[key].(string); ok && reason != "" {
			return reason
		}
	}
	return ""
}

// send writes one outbound frame as a canonical compact JSON line; the host
// parses by value. The write is serialized: the answer poller delivers a held
// interaction's reply from its own goroutine while the request loop may be
// sending, and two interleaved lines would corrupt the stream.
func (c *nativeClient) send(value map[string]any) error {
	encoded, err := proofcodec.CanonicalBody(value)
	if err != nil {
		return err
	}
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	if c.eventsFile != nil && c.hooks.recordRequest != nil && c.hooks.recordRequest(value) {
		if err := json.NewEncoder(c.eventsFile).Encode(map[string]any{"request": json.RawMessage(encoded)}); err != nil {
			return err
		}
	}
	if _, err := c.stdin.Write(append(encoded, '\n')); err != nil {
		return fmt.Errorf("cannot write to the host process stdin: %w", err)
	}
	return nil
}

// frame builds {id, method, params} and applies the host envelope.
func (c *nativeClient) frame(ident any, method string, params map[string]any) map[string]any {
	value := map[string]any{"id": ident, "method": method, "params": params}
	if c.hooks.envelope != nil {
		value = c.hooks.envelope(value)
	}
	return value
}

// errNativeTimedOut is the internal "queue stayed empty" sentinel; request
// converts it into the observable timeout error.
var errNativeTimedOut = errors.New("native message wait timed out")
var errNativeOutputClosed = errors.New("native output closed")

// receive handles client-directed requests on their original connection.
func (c *nativeClient) receive(wait *time.Duration) (any, error) {
	message, ok := c.messages.get(wait)
	if !ok {
		return nil, errNativeTimedOut
	}
	if object, isObject := message.(map[string]any); isObject {
		if reason := c.closureOf(object); reason != "" {
			// The connection the pending requests belonged to is gone: they
			// are invalidated before the closure propagates, so the old
			// option ids stop being authorized answers.
			c.invalidatePendings("")
			if reason == c.hooks.closedMessageOr() {
				return nil, fmt.Errorf("%s: %w", c.blocked(reason), errNativeOutputClosed)
			}
			return nil, c.blocked(reason)
		}
		if c.eventsFile != nil {
			evidence := object
			if c.hooks.evidence != nil {
				evidence = c.hooks.evidence(object)
			}
			if err := json.NewEncoder(c.eventsFile).Encode(evidence); err != nil {
				return nil, err
			}
		}
		if object["id"] == nil {
			// Typed stream events carry their own diagnostics.
			eventType, _ := object["type"].(string)
			if !isLiveMethod(object["method"]) && object["error"] != nil &&
				(eventType == "" || eventType == "error" || object["jsonrpc"] != nil) {
				return nil, c.requestFailure("", object["error"], nil)
			}
			params := objectOrEmpty(object["params"])
			if object["method"] == "error" && params["error"] != nil && params["willRetry"] != true &&
				(c.hooks.observeError == nil || !c.hooks.observeError(params)) {
				return nil, c.requestFailure("error", params["error"], params)
			}
		}
		if c.hooks.received != nil {
			if err := c.hooks.received(message); err != nil {
				return nil, err
			}
		}
		if method, hasMethod := object["method"]; hasMethod && isLiveMethod(method) {
			if _, hasID := object["id"]; hasID {
				if c.hooks.deferReverse != nil && c.hooks.deferReverse(object) {
					return message, nil
				}
				if err := c.answerReverse(object); err != nil {
					return nil, err
				}
				return message, nil
			}
		}
		// Everything that is not a reverse request goes to the notification
		// hook: notifications (a live method without an id) and plain
		// responses alike.
		if c.hooks.notification != nil {
			c.hooks.notification(message)
		}
	}
	return message, nil
}

func nativeRetryPrompt(platform, turn, reason string) string {
	return "Continue the original task from its current progress. If its context has a ruling section, follow it. " + platform + " turn " + turn + " failed with this original error:\n" + reason
}

func nativeTurnTransportFailure(input string, err error) error {
	if errors.Is(err, errNativeOutputClosed) {
		return &nativeTurnError{turnID: input, err: err, failureClass: definition.FailureTransientEngine}
	}
	return err
}

// awaitTurnContinuation services native frames until the original failed turn
// receives permission for one new input. A retry establishes upstream recovery
// through its native receipt.
func (c *nativeClient) awaitTurnContinuation(ctx context.Context, failure *nativeTurnError, services ExecutionServices) error {
	if services.TurnBoundary == nil {
		return fmt.Errorf("native turn continuation is unavailable")
	}
	claim, err := services.TurnBoundary(ctx, c.directory, workflow.ExecutionObservation{Kind: workflow.ExecutionTurnFailed, TurnID: failure.turnID})
	if err != nil {
		return err
	}
	var retryAt time.Time
	if failure.failureClass == definition.FailureTransientEngine {
		retryAt = time.Now().Add(time.Duration(min(c.transientTurns+1, nativeStartAttempts)) * nativeStartBackoff)
	} else {
		c.transientTurns = 0
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		wait := nativeAnswerPollInterval
		if remaining := time.Until(retryAt); remaining > 0 {
			wait = min(wait, remaining)
		} else {
			directive, err := claim()
			if err != nil {
				return err
			}
			switch directive.Disposition {
			case workflow.ExecutionTurnResume:
				if directive.RetryOf != failure.turnID || directive.Reason != failure.Error() {
					return &bindingError{message: c.hooks.transportPrefix + ": retry differs from the original failed input"}
				}
				if failure.failureClass == definition.FailureTransientEngine {
					c.transientTurns = min(c.transientTurns+1, nativeStartAttempts)
				}
				return nil
			case workflow.ExecutionTurnWait, workflow.ExecutionTurnAwaitReceipt:
			default:
				return failure
			}
		}
		if _, err := c.receive(&wait); err != nil && !errors.Is(err, errNativeTimedOut) {
			return nativeTurnTransportFailure(failure.turnID, err)
		}
	}
}

// isLiveMethod reports a method value that names a client-directed request: a
// non-empty string. An absent, null, empty or otherwise inert method makes the
// line a plain response.
func isLiveMethod(v any) bool {
	text, ok := v.(string)
	return ok && text != ""
}

// answerReverse replies to a host request and records what was answered. A
// method one of this transport's interaction specs claims is held for a user
// decision instead: no frame leaves now, the pending record lands, and
// the answer poller delivers the user's reply later under the original
// request id. A respond hook error (a required user decision) propagates
// without any reply; a nil reply is the base class's default refusal.
func (c *nativeClient) answerReverse(message map[string]any) error {
	method := textOf(message["method"])
	params := objectOrEmpty(message["params"])
	if spec := c.hooks.interactions.lookup(method, params); spec != nil {
		return c.holdInteraction(spec, message, params)
	}
	var reply *nativeReply
	if c.hooks.respond != nil {
		var err error
		reply, err = c.hooks.respond(method, params)
		if err != nil {
			return err
		}
	}
	if reply == nil {
		reply = &nativeReply{
			payload: map[string]any{"error": map[string]any{
				"code":    nativeUnsupportedMethod,
				"message": "Client method not supported"}},
			status: "unsupported-method",
		}
	}
	frame := map[string]any{"id": message["id"]}
	for key, value := range reply.payload {
		frame[key] = value
	}
	if c.hooks.envelope != nil {
		frame = c.hooks.envelope(frame)
	}
	writeErr := c.send(frame)
	if reply.afterWrite != nil {
		reply.afterWrite(writeErr)
	}
	if writeErr != nil {
		return writeErr
	}
	if reply.payload["error"] != nil || strings.Contains(reply.status, "unavailable") {
		c.recordInteraction(map[string]any{"method": method, "status": reply.status})
	}
	return nil
}

// --- held native interactions -------------------------------------------------

// nativeSerializeID renders a request identity as the stable text the pending
// record and the answer file share: a string id verbatim (ZCode's requestId
// strings stay CLI-friendly), any other decoded value as its canonical JSON
// (DSH's integer frame ids). A number 3 and a string "3" render the same text
// and cannot meet: one job speaks one host, whose ids are one kind.
func nativeSerializeID(value any) string {
	if text, ok := value.(string); ok {
		return text
	}
	if encoded, err := proofcodec.CanonicalJSON(value); err == nil {
		return string(encoded)
	}
	return fmt.Sprintf("%v", value)
}

// holdInteraction records one client-directed request this transport holds for
// a user decision: the pending file gains the request (status pending), the
// answer poller starts, and no
// reply frame is sent. A re-announced request (same logical id, fresh frame
// id) only re-aims the frame the eventual reply will answer.
func (c *nativeClient) holdInteraction(spec *nativeInteractionSpec, message map[string]any, params map[string]any) error {
	return c.holdInteractionWithReply(spec, message, params, nil)
}

func (c *nativeClient) holdInteractionWithReply(spec *nativeInteractionSpec, message map[string]any, params map[string]any, send func(map[string]any) (func(error), error)) error {
	frameID, hasFrameID := message["id"]
	if !hasFrameID {
		frameID = nil
	}
	requestID, err := spec.requestID(params, frameID)
	if err != nil {
		return err
	}
	unlock, err := lockNativeAnswer(c.directory)
	if err != nil {
		return err
	}
	defer unlock()
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	select {
	case <-c.answerStop:
		return fmt.Errorf("original native connection has ended")
	default:
	}
	if hold := c.holdByIDLocked(requestID); hold != nil {
		if send != nil || hold.send != nil {
			return fmt.Errorf("original native request is already held or answered")
		}
		hold.frameID = frameID
		hold.updatedAt = time.Now()
		return c.writePendingsLocked()
	}
	options := spec.options(params)
	if options == nil {
		options = []any{}
	}
	var body map[string]any
	if spec.body != nil {
		body = spec.body(params)
	}
	hold := &nativePendingHold{
		requestID: requestID,
		method:    textOf(message["method"]),
		frameID:   frameID,
		params:    params,
		spec:      spec,
		send:      send,
		status:    "pending",
		summary:   spec.summary(params),
		options:   options,
		body:      body,
		updatedAt: time.Now(),
	}
	c.holdings = append(c.holdings, hold)
	if err := c.writePendingsLocked(); err != nil {
		return err
	}
	// One poller per transport, started when there is finally something to
	// poll for; close stops it.
	c.answerPoller.Do(func() { go c.pollAnswers() })
	return nil
}

// holdByIDLocked finds this connection's hold for one logical request id.
func (c *nativeClient) holdByIDLocked(requestID string) *nativePendingHold {
	for _, hold := range c.holdings {
		if hold.requestID == requestID {
			return hold
		}
	}
	return nil
}

// pollAnswers polls the answer file until the transport closes. The wait path
// itself never blocks on the poll: a host that sits silent waiting for its
// permission reply (DSH's ACP has no re-announce) still gets its answer, because
// the poller delivers it from here.
func (c *nativeClient) pollAnswers() {
	ticker := time.NewTicker(nativeAnswerPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-c.answerStop:
			return
		case <-ticker.C:
			for {
				if !c.deliverOneAnswer() {
					break
				}
			}
		}
	}
}

// deliverOneAnswer consumes at most one answer file and delivers it; false
// means there was nothing (more) to consume.
func (c *nativeClient) deliverOneAnswer() bool {
	var hold *nativePendingHold
	var answerDigest string
	var transaction func()
	var send func() (func(error), error)
	consumed := func() bool {
		unlock, err := lockNativeAnswer(c.directory)
		if err != nil {
			c.recordInteraction(map[string]any{"method": "native-answer", "status": "answer-lock-failed"})
			return false
		}
		defer func() {
			if unlock != nil {
				unlock()
			}
		}()
		select {
		case <-c.answerStop:
			return false
		default:
		}
		answerPath := nativeAnswerPath(c.directory)
		body, err := os.ReadFile(answerPath)
		if err != nil {
			return false
		}
		value, err := decodeUniqueKeys(body)
		c.stateMu.Lock()
		defer c.stateMu.Unlock()
		record, isObject := value.(map[string]any)
		if err != nil || !isObject {
			_ = os.Remove(answerPath)
			c.recordInteraction(map[string]any{"method": "native-answer", "status": "answer-refused-malformed"})
			return true
		}
		requestID, _ := record["request_id"].(string)
		hold = c.holdByIDLocked(requestID)
		ownsAnswer := hold != nil && hold.status == "pending" && proofcodec.ValuesEqual(record["connection"], c.generation)
		if !ownsAnswer {
			// A live transport may hold another call on this execution. Only its
			// owner may claim the queued answer; a withdrawn reply is still archived.
			pending, err := readNativePendings(c.directory)
			if err != nil {
				return false
			}
			for _, raw := range pending {
				original := objectOrEmpty(raw)
				if original["status"] == "pending" && original["request_id"] == requestID && proofcodec.ValuesEqual(original["connection"], record["connection"]) {
					active, err := (nativeHeldQuestion{c.directory, original}).active()
					if err != nil || active {
						return false
					}
				}
			}
		}
		consumedPath, err := proofcodec.NativeConsumedAnswerPath(c.directory, record)
		if err == nil {
			err = os.MkdirAll(filepath.Dir(consumedPath), 0700)
		}
		if err == nil {
			// The original answer stays with its request while external hooks
			// release the transaction to write their own stdout.
			err = atomicfile.Replace(answerPath, consumedPath)
		}
		if err != nil {
			c.recordInteraction(map[string]any{"method": "native-answer", "status": "answer-payload-failed", "error": err.Error()})
			return false
		}
		if !ownsAnswer {
			c.recordInteraction(map[string]any{
				"request_id": requestID, "method": "native-answer", "status": "answer-refused-no-pending-request"})
			return true
		}
		option, _ := getOrOf(record, "option", "").(string)
		choice := nativeAnswerChoice{Cancel: getOf(record, "cancel") == true, Decline: getOf(record, "decline") == true, OptionID: option, Answers: getOf(record, "answers")}
		payload, err := hold.spec.reply(hold.params, choice)
		if err != nil {
			c.recordInteraction(map[string]any{
				"request_id": requestID, "method": hold.method, "status": "answer-refused-invalid-choice"})
			return true
		}
		answerDigest, err = nativeAnswerDigest(record)
		if err != nil {
			c.recordInteraction(map[string]any{"request_id": requestID, "method": hold.method, "status": "answer-refused-malformed"})
			return true
		}
		if original := hold.send; original != nil {
			send = func() (func(error), error) { return original(payload) }
		} else {
			frame := map[string]any{"id": hold.frameID}
			for key, value := range payload {
				frame[key] = value
			}
			if c.hooks.envelope != nil {
				frame = c.hooks.envelope(frame)
			}
			send = func() (func(error), error) { return nil, c.send(frame) }
			transaction, unlock = unlock, nil
		}
		return true
	}()
	if !consumed || send == nil {
		return consumed
	}
	finish, err := send()
	committed := func() error {
		unlock := transaction
		if unlock == nil {
			var lockErr error
			unlock, lockErr = lockNativeAnswer(c.directory)
			if lockErr != nil {
				c.recordInteraction(map[string]any{"method": "native-answer", "status": "answer-lock-failed"})
				return lockErr
			}
		}
		defer unlock()
		c.stateMu.Lock()
		defer c.stateMu.Unlock()
		if err != nil {
			// A failed attempt has no delivered digest. Connection invalidation
			// independently retires its original hold.
			c.recordInteraction(map[string]any{
				"request_id": hold.requestID, "method": hold.method,
				"status": "answer-send-failed", "connection": c.generation, "attemptedAnswerDigest": answerDigest, "error": err.Error()})
			return err
		}
		// Successful delivery remains a fact even if that connection has closed.
		hold.status = "delivered"
		hold.actualAnswerDigest = answerDigest
		hold.updatedAt = time.Now()
		return c.writePendingsLocked()
	}()
	if finish != nil {
		finish(committed)
	}
	return true
}

// invalidatePendings withdraws the original request named by requestID, or
// every pending interaction when requestID is empty because the connection is gone. Delivered records keep
// their status because those responses reached their original connection.
func (c *nativeClient) invalidatePendings(requestID string) {
	unlock, err := lockNativeAnswer(c.directory)
	if err != nil {
		c.recordInteraction(map[string]any{"method": "native-answer", "status": "answer-lock-failed"})
		return
	}
	defer unlock()
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	changed := false
	for _, hold := range c.holdings {
		if requestID != "" && hold.requestID != requestID {
			continue
		}
		if hold.status == "pending" {
			hold.status = "invalidated"
			hold.updatedAt = time.Now()
			changed = true
		}
	}
	if changed {
		_ = c.writePendingsLocked()
	}
}

// recordInteraction adds the transport's own response or delivery evidence.
func (c *nativeClient) recordInteraction(entry map[string]any) {
	_ = appendNativeInteraction(c.directory, entry)
}

func nativeInteractionStatus(directory string) ([]any, error) {
	value, err := readJSONFile(filepath.Join(directory, "interaction-status.json"))
	if os.IsNotExist(err) {
		return nil, nil
	}
	return listOf(value), err
}

func appendNativeInteraction(directory string, entry map[string]any) error {
	path := filepath.Join(directory, "interaction-status.json")
	unlock, err := coordination.AcquirePathWaiting(path+".lock", "native interaction evidence")
	if err != nil {
		return err
	}
	defer unlock()
	records, err := nativeInteractionStatus(directory)
	if err != nil {
		return err
	}
	return writeAtomicJSON(path, append(records, entry))
}

// pendingRecord is the on-disk shape of one held interaction
// (interaction-pending.json): the stable request id, the method, the in-process
// connection generation, a body summary, the host's original options verbatim,
// the host payload members the spec's body picks (also verbatim, under the
// host's own field names), the lifecycle status and the last update time.
func (h *nativePendingHold) pendingRecord(generation int) map[string]any {
	options := h.options
	if options == nil {
		options = []any{}
	}
	record := map[string]any{
		"request_id": h.requestID,
		"method":     h.method,
		"connection": generation,
		"summary":    h.summary,
		"options":    options,
		"status":     h.status,
		"updated_at": h.updatedAt.UTC().Format(time.RFC3339),
	}
	if h.actualAnswerDigest != "" {
		record["actualAnswerDigest"] = h.actualAnswerDigest
	}
	for key, value := range h.body {
		record[key] = value
	}
	return record
}

// nativePickParams picks the named members out of one request's params,
// present keys only: the host payload a spec's body persists verbatim, under
// the host's own field names and never renamed or invented here.
func nativePickParams(params map[string]any, keys ...string) map[string]any {
	picked := map[string]any{}
	for _, key := range keys {
		if _, present := entryOf(params, key); present {
			picked[key] = params[key]
		}
	}
	return picked
}

// writePendingsLocked preserves other connections' original evidence and
// publishes this connection's current holds.
func (c *nativeClient) writePendingsLocked() error {
	current, err := readNativePendings(c.directory)
	if err != nil {
		return err
	}
	records := make([]any, 0, len(current)+len(c.holdings))
	for _, raw := range current {
		if !proofcodec.ValuesEqual(getOf(raw, "connection"), c.generation) || c.holdByIDLocked(textOf(getOf(raw, "request_id"))) == nil {
			records = append(records, raw)
		}
	}
	for _, hold := range c.holdings {
		records = append(records, hold.pendingRecord(c.generation))
	}
	return writeAtomicJSON(filepath.Join(c.directory, "interaction-pending.json"), records)
}

// nativeWaitDuration is the next receive's blocking budget: none for UNBOUNDED,
// the request timeout without a deadline, otherwise the remaining budget with
// the 0.1s floor that keeps a bounded request from spinning.
func nativeWaitDuration(timeout time.Duration, deadline time.Time, hasDeadline bool) *time.Duration {
	if timeout == nativeUnbounded {
		return nil
	}
	if !hasDeadline {
		budget := timeout
		return &budget
	}
	remaining := time.Until(deadline)
	if remaining < 100*time.Millisecond {
		remaining = 100 * time.Millisecond
	}
	return &remaining
}

// request sends one frame and waits for the matching response: the same id
// (numbers compare numerically: this package's int counter meets the host's
// echoed literal) and no live method. An error body is classified by the host
// hook or embedded verbatim as canonical JSON.
func (c *nativeClient) request(method string, params map[string]any, timeout ...time.Duration) (any, error) {
	budget := c.hooks.defaultTimeoutOr()
	if len(timeout) > 0 {
		budget = timeout[0]
	}
	// The ident is either the host's own hook or the base class's "native-<n>"
	// string default; never both, or the counter would advance twice.
	var ident any
	if c.hooks.identify != nil {
		ident = c.hooks.identify(c)
	} else {
		ident = fmt.Sprintf("native-%d", c.nextCounter())
	}
	if err := c.send(c.frame(ident, method, params)); err != nil {
		return nil, err
	}
	var deadline time.Time
	hasDeadline := budget != nativeUnbounded && c.hooks.bounded
	if hasDeadline {
		deadline = time.Now().Add(budget)
	}
	for {
		// A bounded request must not outlive its total budget: continuous
		// notifications keep the queue non-empty, so per-message waits alone
		// would never starve and a late response would still be accepted.
		if hasDeadline && !time.Now().Before(deadline) {
			return nil, c.timeoutError(method)
		}
		message, err := c.receive(nativeWaitDuration(budget, deadline, hasDeadline))
		if err != nil {
			if errors.Is(err, errNativeTimedOut) {
				return nil, c.timeoutError(method)
			}
			return nil, err
		}
		object, isObject := message.(map[string]any)
		if !isObject || !proofcodec.ValuesEqual(object["id"], ident) || isLiveMethod(object["method"]) {
			continue
		}
		// JSON-RPC: an error member that is present and non-null is an error
		// response, whatever its (degenerate) body.
		if errorValue, present := object["error"]; present && errorValue != nil {
			return nil, c.requestFailure(method, errorValue, params)
		}
		if result, present := object["result"]; present {
			return result, nil
		}
		return map[string]any{}, nil
	}
}

// requestFailure preserves native classification and the complete error body.
func (c *nativeClient) requestFailure(method string, value any, params map[string]any) error {
	if c.hooks.classify != nil {
		if specific := c.hooks.classify(method, value, params); specific != nil {
			return specific
		}
	}
	if malformed := nativeModelOutputFailure(c.hooks.requestPrefix, value); malformed != nil {
		return malformed
	}
	embedded, err := proofcodec.CanonicalJSON(value)
	if err != nil {
		return err
	}
	return &blockedError{message: fmt.Sprintf("%s %s: %s", c.hooks.requestPrefix, method, string(embedded)), host: true}
}

// blocked prefixes a transport failure so evidence names the transport.
func (c *nativeClient) blocked(text string) error {
	message := text
	if c.hooks.transportPrefix != "" {
		message = c.hooks.transportPrefix + ": " + text
	}
	return &blockedError{message: message, host: true}
}

// timeoutError is the observable per-message/total timeout text.
func (c *nativeClient) timeoutError(method string) error {
	return &blockedError{message: fmt.Sprintf("%s_TIMEOUT: %s", c.hooks.requestPrefix, method), host: true}
}

// close ends the transport: close stdin, give the host 8s to exit on EOF,
// then SIGTERM with 5s, then SIGKILL; join the read loop (2s) and close the
// evidence file handles. It is idempotent and returns the original Wait error.
// Held interactions that never received a user decision are invalidated here too:
// their connection is gone, so their old option ids stop being authorized.
func (c *nativeClient) close() error {
	c.closeOnce.Do(func() {
		close(c.answerStop)
		c.invalidatePendings("")
		c.stdin.Close()
		waited := make(chan error, 1)
		go func() { waited <- c.cmd.Wait() }()
		select {
		case c.waitErr = <-waited:
		case <-time.After(8 * time.Second):
			if runtime.GOOS == "windows" {
				_ = c.cmd.Process.Kill()
			} else {
				_ = c.cmd.Process.Signal(syscall.SIGTERM)
			}
			select {
			case c.waitErr = <-waited:
			case <-time.After(5 * time.Second):
				_ = c.cmd.Process.Kill()
				c.waitErr = <-waited
			}
		}
		if c.settle != nil {
			c.waitErr = errors.Join(c.waitErr, c.settle())
		}
		select {
		case <-c.readerDone:
		case <-time.After(2 * time.Second):
		}
		c.traceFile.Close()
		c.errorsFile.Close()
		c.eventsFile.Close()
	})
	return c.waitErr
}

// closeNativeSession asks the host to close a session; a failed close never
// hides a real result, so every error is swallowed.
func closeNativeSession(client *nativeClient, identity string) {
	if identity == "" {
		return
	}
	_, _ = client.request(client.hooks.closeMethodOr(), map[string]any{"sessionId": identity}, 10*time.Second)
}

// readNativeLine reads one universal-newline line the way a text-mode reader
// does: \n, \r\n and a lone \r all end lines. A final unterminated line is
// still returned, with io.EOF as the error.
func readNativeLine(reader *bufio.Reader) (string, error) {
	var line []byte
	for {
		ch, err := reader.ReadByte()
		if err != nil {
			return string(line), err
		}
		if ch == '\n' {
			return string(line), nil
		}
		if ch == '\r' {
			// \r\n is one terminator; a lone \r is a terminator in its own
			// right, so a following non-\n byte belongs to the next line.
			if next, readErr := reader.ReadByte(); readErr == nil && next != '\n' {
				reader.UnreadByte()
			}
			return string(line), nil
		}
		line = append(line, ch)
	}
}

// nativeQueue preserves notification order while a response is pending.
type nativeQueue struct {
	mu     sync.Mutex
	items  []any
	notify chan struct{}
}

func newNativeQueue() *nativeQueue {
	return &nativeQueue{notify: make(chan struct{}, 1)}
}

func (q *nativeQueue) put(value any) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.items = append(q.items, value)
	if len(q.items) == 1 {
		q.notify <- struct{}{}
	}
}

func (q *nativeQueue) get(wait *time.Duration) (any, bool) {
	q.mu.Lock()
	if len(q.items) == 0 {
		q.mu.Unlock()
		var timeout <-chan time.Time
		if wait != nil {
			timeout = time.After(*wait)
		}
		select {
		case <-q.notify:
		case <-timeout:
			return nil, false
		}
		q.mu.Lock()
	}
	defer q.mu.Unlock()
	// The sole reader may already have selected this notification.
	select {
	case <-q.notify:
	default:
	}
	item := q.items[0]
	q.items[0] = nil
	q.items = q.items[1:]
	if len(q.items) > 0 {
		q.notify <- struct{}{}
	}
	return item, true
}

// intOf renders a decoded JSON number as an int (-1 when it is not one).
func intOf(value any) int {
	if number, ok := value.(json.Number); ok {
		if n, err := number.Int64(); err == nil {
			return int(n)
		}
	}
	return -1
}

// floatOf renders a decoded JSON number as a float (0 when it is not one).
func floatOf(value any) float64 {
	if number, ok := value.(json.Number); ok {
		if f, err := number.Float64(); err == nil {
			return f
		}
	}
	return 0
}

// Native subprocesses share the issued launch environment. An empty value
// for a host's own configuration key leaves that host on its default
// directory: the ambient value is dropped and nothing is named instead.
func nativeChildEnvironment(environment map[string]string) []string {
	childEnv := os.Environ()
	for key, value := range environment {
		filtered := childEnv[:0]
		for _, entry := range childEnv {
			entryKey, _, _ := strings.Cut(entry, "=")
			if entryKey != key && (runtime.GOOS != "windows" || !strings.EqualFold(entryKey, key)) {
				filtered = append(filtered, entry)
			}
		}
		childEnv = filtered
		if value != "" || !hostConfigurationKey(key) {
			childEnv = append(childEnv, key+"="+value)
		}
	}
	filtered := childEnv[:0]
	for _, entry := range childEnv {
		key, _, _ := strings.Cut(entry, "=")
		if !strings.EqualFold(key, supervisedProcessGroupEnv) {
			filtered = append(filtered, entry)
		}
	}
	return filtered
}

// startNativeChild starts a platform program that ends with its task. On POSIX
// a supervised one stays in the task's process group; any other gets its own.
func startNativeChild(cmd *exec.Cmd) (settle func() error, err error) {
	owned := runtime.GOOS == "windows" || os.Getenv(supervisedProcessGroupEnv) != "true"
	if owned {
		cmd.SysProcAttr = processowner.Attributes()
	}
	return startChild(cmd, owned)
}

func nativeCommand(argv []string, workspace string, environment map[string]string) *exec.Cmd {
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir, cmd.Env = workspace, nativeChildEnvironment(environment)
	ApplyNativeCommandLine(cmd)
	return cmd
}

func hostConfigurationKey(key string) bool {
	for _, descriptor := range host.All() {
		if slices.Contains(descriptor.ConfigurationKeys, key) {
			return true
		}
	}
	return false
}

// nativePackageRoot locates the package supplying the native host assets.
func nativePackageRoot(directory string) (string, error) {
	request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		return "", err
	}
	root, _ := getOf(request, "package_root").(string)
	if !filepath.IsAbs(root) {
		return "", fmt.Errorf("native request requires its admitted package root")
	}
	return root, nil
}

func sameKeySet(object map[string]any, names []string) bool {
	if len(object) != len(names) {
		return false
	}
	for _, name := range names {
		if _, ok := object[name]; !ok {
			return false
		}
	}
	return true
}

func nativeEffects(directory string, raw []byte, services ExecutionServices) (any, error) {
	facts, err := nativePathEvidence(directory, string(raw), false, services)
	if err != nil || facts == nil {
		return nil, err
	}
	body, err := proofcodec.CanonicalBody(facts)
	if err != nil {
		return nil, err
	}
	return decodeNativeJSON(body)
}
