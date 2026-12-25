package host

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"os"
	nativepath "path"
	"path/filepath"
	"regexp"
	"strings"

	"formal-gates/internal/atomicfile"
)

// CodexThread contains original rollout facts, not workflow execution state.
type CodexThread struct {
	prefixSize     int
	prefixDigest   [sha256.Size]byte
	source         string
	Path           string
	ID             string
	RootSessionID  string
	ParentThreadID string
	AgentPath      string
	SourceSubagent bool
	Turns          []CodexTurn
	Children       map[string]string
	Workspace      string
	NativeCalls    map[string][]InvocationToolCall            `json:"-"`
	DynamicCalls   map[string]map[string]CodexDynamicToolCall `json:"-"`
	OpenMCPCalls   map[string]map[string]InvocationToolCall   `json:"-"`
	SpawnAttempts  []CodexSpawnAttempt                        `json:"-"`

	// InheritedParentConversation records host-marked conversational input before the first native task.
	InheritedParentConversation bool `json:"-"`
}

type CodexSpawnAttempt struct {
	Turn, AgentPath, Prompt, TaskName string
}

func codexSpawnTaskName(raw []byte) string {
	var args struct {
		TaskName string `json:"task_name"`
	}
	_ = json.Unmarshal(raw, &args)
	return args.TaskName
}

// CodexDynamicToolCall records native tool activity and the completion
// diagnostic that the app-server item omits.
type CodexDynamicToolCall struct {
	Tool, Status, Error string
	Arguments           json.RawMessage
	Success             *bool
}

type CodexTurn = InvocationTurn

type CodexToolCall = InvocationToolCall

// CodexCreationHome reads the configuration directory frozen in the original start request.
func CodexCreationHome(body []byte) (string, error) {
	var request struct {
		Binding struct{ Environment map[string]string }
	}
	if err := json.Unmarshal(body, &request); err != nil {
		return "", err
	}
	home := request.Binding.Environment["CODEX_HOME"]
	if home == "" {
		return "", fmt.Errorf("Codex original creation requires its frozen configuration directory")
	}
	return home, nil
}

// TranscriptPrefix identifies the complete records used by the rollout parser.
func (thread CodexThread) TranscriptPrefix() (int, [sha256.Size]byte) {
	return thread.prefixSize, thread.prefixDigest
}

// Registration verifies that the original creation metadata names the issued child.
func (thread CodexThread) Registration(parent, locator string) (Invocation, error) {
	if parent == "" || locator == "" || nativepath.Base(thread.AgentPath) != locator {
		return Invocation{}, fmt.Errorf("Codex creation metadata differs from the issued native agent path")
	}
	if err := thread.ValidateIdentity(thread.ID, parent); err != nil {
		return Invocation{}, err
	}
	return Invocation{Provider: Codex, Session: thread.ID, Parent: parent, Transcript: thread.Path, AgentPath: thread.AgentPath}, nil
}

const codexUUID = `[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`

var codexThreadID = regexp.MustCompile(`^` + codexUUID + `$`)
var codexRolloutName = regexp.MustCompile(`^rollout-.*-(` + codexUUID + `)(?:_(` + codexUUID + `))?\.jsonl$`)

func (thread CodexThread) ValidateIdentity(id, parent string) error {
	if !codexThreadID.MatchString(id) || thread.ID != id {
		return fmt.Errorf("Codex rollout entity %q does not match thread %q", thread.ID, id)
	}
	if thread.ParentThreadID != parent || parent != "" && !thread.SourceSubagent {
		return fmt.Errorf("Codex thread %s parent %q does not match %q", id, thread.ParentThreadID, parent)
	}
	return nil
}

// OriginalStopTurn selects the initial work of a registered native child,
// unless an original turn is already bound in the invocation.
func (thread CodexThread) OriginalStopTurn(id string) (CodexTurn, bool, error) {
	if len(thread.Turns) == 0 {
		return CodexTurn{}, false, ErrInvocationPending
	}
	if id == "" {
		id = thread.Turns[0].ID
	}
	for _, turn := range thread.Turns {
		if turn.ID == id {
			return turn, turn.ID == thread.Turns[len(thread.Turns)-1].ID && turn.State == "running", nil
		}
	}
	return CodexTurn{}, false, fmt.Errorf("original Codex stop target turn %s is unavailable", id)
}

func (ref Invocation) codexStopRetryTarget(locator string) bool {
	return ref.Provider == Codex && ref.Session != "" && ref.Transcript != "" &&
		locator != "" && nativepath.Base(ref.AgentPath) == locator
}

func (ref Invocation) codexStopTargetActive() (bool, error) {
	thread, err := ReadCodexThread(ref.Transcript)
	if err != nil {
		return false, err
	}
	if err := thread.ValidateIdentity(ref.Session, ref.Parent); err != nil {
		return false, err
	}
	if ref.AgentPath == "" || ref.AgentPath != thread.AgentPath {
		return false, fmt.Errorf("original Codex stop target differs from its registered child path")
	}
	_, active, err := thread.OriginalStopTurn(ref.Turn)
	return active, err
}

// FindCodexThread finds the original creation rollout. Its ordinary file has
// the same rollout and thread identity.
func FindCodexThread(home, id string) (CodexThread, error) {
	var original string
	err := visitCodexRollouts(home, id, nil, false, func(thread CodexThread) error {
		if strings.HasSuffix(thread.Path, "-"+id+".jsonl") {
			original = thread.Path
		}
		return nil
	})
	if err != nil {
		return CodexThread{}, err
	}
	if original == "" {
		return CodexThread{}, fmt.Errorf("%w: Codex creation rollout for thread %s is unavailable", ErrInvocationPending, id)
	}
	return readCodexThreadForID(original, id)
}

func readCodexThreadForID(path, id string) (CodexThread, error) {
	thread, err := ReadCodexThread(path)
	if err == nil {
		err = thread.ValidateIdentity(id, thread.ParentThreadID)
	}
	return thread, err
}

// ReadCodexParentRollouts requires every rollout of the original top-level
// session when evaluating a start grant that may have been lost.
func ReadCodexParentRollouts(home, id string) ([]CodexThread, error) {
	var threads []CodexThread
	var original bool
	err := visitCodexRollouts(home, id, nil, true, func(thread CodexThread) error {
		if err := thread.ValidateIdentity(id, ""); err != nil {
			return err
		}
		original = original || strings.HasSuffix(thread.Path, "-"+id+".jsonl")
		threads = append(threads, thread)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !original {
		return nil, ErrInvocationPending
	}
	return threads, nil
}

// FindCodexChildThread resolves the issued child path in its original parent.
// The parent activity indexes a candidate whose own creation metadata must match.
func FindCodexChildThread(home, parentID, locator string) (CodexThread, error) {
	var path, childID string
	err := visitCodexRollouts(home, parentID, codexLineProbe("SubAgentActivity", locator), false, func(parent CodexThread) error {
		agentPath := parent.AgentPath
		if !parent.SourceSubagent {
			agentPath = "/root"
		}
		if agentPath == "" {
			return fmt.Errorf("Codex original parent has no native agent path")
		}
		wanted := nativepath.Join(agentPath, locator)
		if path != "" && path != wanted {
			return fmt.Errorf("Codex rollouts disagree on the original parent agent path")
		}
		path = wanted
		if found := parent.Children[path]; found != "" {
			if childID != "" && childID != found {
				return fmt.Errorf("Codex agent path %s identifies multiple native children", path)
			}
			childID = found
		}
		return nil
	})
	if err != nil {
		return CodexThread{}, err
	}
	if childID == "" {
		childID, err = FindCodexChildID(home, parentID, path)
		if err != nil {
			return CodexThread{}, err
		}
	}
	child, err := FindCodexThread(home, childID)
	if err != nil {
		return CodexThread{}, err
	}
	if err := child.ValidateIdentity(childID, parentID); err != nil {
		return CodexThread{}, err
	}
	if child.AgentPath != path {
		return CodexThread{}, fmt.Errorf("Codex original child path %q does not match %q", child.AgentPath, path)
	}
	return child, nil
}

// FindCodexChildID looks for an independent creation header with the exact
// parent and native agent path. It does not consult the parent's activity.
func FindCodexChildID(home, parent, agentPath string) (string, error) {
	paths, err := codexRolloutPaths(home, "rollout-*.jsonl")
	if err != nil {
		return "", err
	}
	var found string
	for _, path := range paths {
		ids := codexRolloutName.FindStringSubmatch(filepath.Base(path))
		if ids == nil || ids[2] != "" || ids[1] == parent {
			continue
		}
		thread, _, err := inspectCodexRollout(path, ids[1], nil)
		if err != nil || thread.ParentThreadID != parent || thread.AgentPath != agentPath {
			continue
		}
		if found != "" && found != thread.ID {
			return "", fmt.Errorf("multiple Codex children identify path %q under parent %s", agentPath, parent)
		}
		found = thread.ID
	}
	if found == "" {
		return "", ErrInvocationPending
	}
	return found, nil
}

func codexRolloutPaths(home, name string) ([]string, error) {
	active, err := codexActiveRolloutPaths(home, name)
	if err != nil {
		return nil, err
	}
	archived, err := filepath.Glob(filepath.Join(home, "archived_sessions", name))
	return append(active, archived...), err
}

func codexActiveRolloutPaths(home, name string) ([]string, error) {
	return filepath.Glob(filepath.Join(home, "sessions", "*", "*", "*", name))
}

func visitCodexRollouts(home, id string, probe codexRolloutProbe, requireAll bool, visit func(CodexThread) error) error {
	if home == "" || !codexThreadID.MatchString(id) {
		return fmt.Errorf("Codex home and a native UUID thread identity are required")
	}
	paths, err := codexRolloutPaths(home, "rollout-*-"+id+"*.jsonl")
	if err != nil {
		return err
	}
	seen := make(map[string]string)
	for _, path := range paths {
		ids := codexRolloutName.FindStringSubmatch(filepath.Base(path))
		if ids == nil || ids[1] != id {
			continue
		}
		var thread CodexThread
		if requireAll {
			thread, err = readCodexThreadForID(path, id)
		} else {
			var found bool
			thread, found, err = inspectCodexRollout(path, id, probe)
			if err == nil && found {
				thread, err = readCodexThreadForID(path, id)
			}
			if os.IsNotExist(err) || errors.Is(err, ErrInvocationPending) {
				continue
			}
		}
		if err != nil {
			return err
		}
		rollout := ids[2]
		if rollout == "" {
			rollout = id
		}
		if previous := seen[rollout]; previous != "" {
			return fmt.Errorf("multiple Codex files identify rollout %s: %s and %s", rollout, previous, path)
		}
		seen[rollout] = path
		if err := visit(thread); err != nil {
			return err
		}
	}
	if len(seen) == 0 {
		return fmt.Errorf("%w: Codex rollout for thread %s is unavailable under %s", ErrInvocationPending, id, home)
	}
	return nil
}

// codexRolloutProbe looks further into a rollout whose creation identity was
// validated, on the same open file and the scanner positioned after that
// identity and its thread. It reports whether the full parser must establish the fact.
type codexRolloutProbe func(file *os.File, scanner *bufio.Scanner, thread CodexThread) (bool, error)

// codexLineProbe selects rollouts with a record containing both kind and value.
func codexLineProbe(kind, value string) codexRolloutProbe {
	return func(_ *os.File, scanner *bufio.Scanner, _ CodexThread) (bool, error) {
		for scanner.Scan() {
			line := scanner.Bytes()
			if bytes.Contains(line, []byte(kind)) && bytes.Contains(line, []byte(value)) {
				return true, nil
			}
		}
		return false, scanner.Err()
	}
}

// inspectCodexRollout checks the physical identity and cheaply filters files
// for a possible fact. The full parser establishes the actual fact.
func inspectCodexRollout(path, id string, probe codexRolloutProbe) (CodexThread, bool, error) {
	file, err := atomicfile.OpenRead(path)
	if err != nil {
		return CodexThread{}, false, err
	}
	defer file.Close()
	scanner := codexThreadScanner(file)
	thread, _, err := scanCodexThreadIdentity(scanner)
	if err != nil {
		return thread, false, err
	}
	if err := thread.ValidateIdentity(id, thread.ParentThreadID); err != nil {
		return thread, false, err
	}
	thread.Path = path
	if probe == nil {
		return thread, false, nil
	}
	found, err := probe(file, scanner, thread)
	return thread, found, err
}

// ReadCodexThread streams the rollout while permitting concurrent native
// writes/replacement. task_started establishes each turn; named native items
// retain their original turn.
func ReadCodexThread(path string) (CodexThread, error) {
	file, err := atomicfile.OpenRead(path)
	if err != nil {
		return CodexThread{}, err
	}
	defer file.Close()
	return readCodexThread(path, file, nil)
}

// ReadCodexThreadFrom reads a rollout through the caller's evidence sample.
func ReadCodexThreadFrom(path string, read func(string) ([]byte, error)) (CodexThread, error) {
	return readCodexSample(path, read, nil)
}

func ReadCodexParentUsage(path, parent string, read func(string) ([]byte, error)) (CodexThread, func(iter.Seq[string]) (Usage, error), error) {
	usage := newCodexUsage(parent)
	usage.source = parent
	thread, err := readCodexSample(path, read, usage)
	if err == nil {
		err = thread.ValidateIdentity(parent, "")
	}
	return thread, usage.sum, err
}

func readCodexSample(path string, read func(string) ([]byte, error), meter *codexUsage) (CodexThread, error) {
	raw, err := read(path)
	if err != nil {
		return CodexThread{}, err
	}
	return readCodexThread(path, bytes.NewReader(raw), meter)
}

func readCodexThread(path string, reader io.Reader, usage *codexUsage) (CodexThread, error) {
	return readCodexRollout(path, reader, usage, nil)
}

// ReadCodexChild reads a native child rollout on one open file: its creation
// identity decides, before any record is parsed, whether it is a native child.
// The result equals ReadCodexThread's.
func ReadCodexChild(path string) (CodexThread, error) {
	file, err := atomicfile.OpenRead(path)
	if err != nil {
		return CodexThread{}, err
	}
	defer file.Close()
	return readCodexRollout(path, file, nil, func(thread CodexThread) error {
		if !thread.SourceSubagent {
			return fmt.Errorf("Codex rollout is not a native child")
		}
		return nil
	})
}

// readCodexRollout parses a rollout once; admit, when set, judges the creation
// identity before the records are read.
func readCodexRollout(path string, reader io.Reader, usage *codexUsage, admit func(CodexThread) error) (CodexThread, error) {
	meter := NewTranscriptMeter()
	thread, err := parseCodexRecords(newCodexRecords(reader, meter), usage, admit)
	if err != nil {
		return CodexThread{}, fmt.Errorf("Codex rollout %s: %w", path, err)
	}
	meter.Close()
	size, digest := meter.Prefix()
	thread.Path = path
	thread.prefixSize, thread.prefixDigest = int(size), digest
	return thread, nil
}

// ReadCodexIdentity reads only the creation metadata of a rollout.
func ReadCodexIdentity(path string) (CodexThread, error) {
	file, err := atomicfile.OpenRead(path)
	if err != nil {
		return CodexThread{}, err
	}
	defer file.Close()
	thread, _, err := scanCodexThreadIdentity(newCodexRecords(file, nil))
	return thread, err
}

// ReadCodexNewestTurn parses a top-level rollout of session with the same
// record parser as ReadCodexThread, reading only its creation metadata and the
// records from the start of its newest turn on. The result holds the turns
// from there and carries no transcript prefix; a rollout of another session
// or a native child yields only its identity.
func ReadCodexNewestTurn(path, session string) (CodexThread, error) {
	file, err := atomicfile.OpenRead(path)
	if err != nil {
		return CodexThread{}, err
	}
	defer file.Close()
	thread, size, started, at, err := scanCodexFileTurn(file, session, "", func(row codexTurnRecord) bool {
		return row.Type != "event_msg" || row.Payload.Type != "task_started"
	})
	thread.Path = path
	if err != nil || !started {
		return thread, err
	}
	thread, err = parseCodexBody(newCodexRecords(io.NewSectionReader(file, at, size-at), nil), thread, 0, nil, true)
	if err != nil {
		return CodexThread{}, fmt.Errorf("Codex rollout %s: %w", path, err)
	}
	return thread, nil
}

const codexRecordLimit = 64 * 1024 * 1024

func codexThreadScanner(reader io.Reader) *bufio.Scanner {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(nil, codexRecordLimit)
	return scanner
}

func newCodexRecords(reader io.Reader, meter *TranscriptMeter) *bufio.Scanner {
	records := newTranscriptRecords(reader, meter)
	records.Buffer(nil, codexRecordLimit)
	return records
}

type codexThreadRecord struct {
	Timestamp string          `json:"timestamp"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
	Metadata  struct {
		InheritedUserMessage bool `json:"inherited_user_message"`
	} `json:"metadata"`
}

func parseCodexThread(reader io.Reader) (CodexThread, error) {
	return parseCodexRecords(newCodexRecords(reader, nil), nil, nil)
}

// parseCodexRecords parses the creation metadata and the records after it;
// admit, when set, judges the identity before the records are read.
func parseCodexRecords(scanner *bufio.Scanner, meter *codexUsage, admit func(CodexThread) error) (CodexThread, error) {
	thread, lineNumber, err := scanCodexThreadIdentity(scanner)
	if err == nil && admit != nil {
		err = admit(thread)
	}
	if err != nil {
		return thread, err
	}
	return parseCodexBody(scanner, thread, lineNumber, meter, false)
}

// parseCodexBody parses the records of the rollout of the already verified
// identity thread; lineNumber counts the lines read before them. fromTurn
// means the records start at a task_started, so earlier turns that native
// items may still name were not read.
func parseCodexBody(scanner *bufio.Scanner, thread CodexThread, lineNumber int, meter *codexUsage, fromTurn bool) (CodexThread, error) {
	current := -1
	turnIndex := make(map[string]int)
	responses := map[string]bool{}
	var usageErr error
	// Tool output text is worker evidence: the host worker source, public tool
	// records and worker interruption all read a native child's turn. A
	// top-level rollout keeps only each output's size; repeated native items
	// are compared by digest in either case.
	keep := func(call *CodexToolCall, output json.RawMessage) {
		if thread.SourceSubagent {
			call.Output = output
		} else {
			call.omittedOutputSize = len(output)
		}
	}
	type nativeItem struct{ kind, turn, id string }
	outputs := map[nativeItem][sha256.Size]byte{}
	for scanner.Scan() {
		lineNumber++
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var record codexThreadRecord
		if !decodeCodexRecord(line, &record) {
			continue
		}
		if record.Type == "token_usage_record" {
			var response codexResponseTokens
			err := json.Unmarshal(record.Payload, &response)
			if meter != nil && err == nil {
				meter.record(record.Type, record.Timestamp, response.codexUsageEvent, &response)
			}
			if current < 0 {
				continue
			}
			turn := &thread.Turns[current]
			if response.TurnID != turn.ID || response.ThreadID != thread.ID || response.ResponseID == "" {
				return thread, fmt.Errorf("response usage does not identify thread %s turn %s", thread.ID, turn.ID)
			}
			if err != nil {
				response.Usage = nil
			}
			if usage, ok := response.count(responses, !turn.UsageAvailable, codexTokenUsage{}); ok {
				turn.Usage.Add(usage.value())
				turn.UsageAvailable = true
				usageErr = nil
			} else if !turn.UsageAvailable {
				usageErr = fmt.Errorf("transcript contains no parseable token usage")
			}
			continue
		}
		payload := struct {
			codexUsageEvent
			Role              string          `json:"role"`
			Reason            string          `json:"reason"`
			Effort            string          `json:"effort"`
			ApprovalPolicy    json.RawMessage `json:"approval_policy"`
			ApprovalsReviewer string          `json:"approvals_reviewer"`
			SandboxPolicy     json.RawMessage `json:"sandbox_policy"`
			CallID            string          `json:"call_id"`
			Namespace         string          `json:"namespace"`
			Name              string          `json:"name"`
			Arguments         string          `json:"arguments"`
			Input             string          `json:"input"`
			Output            json.RawMessage `json:"output"`
			Cwd               string          `json:"cwd"`
			Item              struct {
				Type, ID, Server, Tool string
				Prompt                 string
				Status                 string
				Error                  json.RawMessage
				Success                *bool
				AgentThreadID          string `json:"agent_thread_id"`
				AgentPath              string `json:"agent_path"`
				Arguments              json.RawMessage
				Result                 json.RawMessage
				Command                json.RawMessage
			} `json:"item"`
			Metadata struct {
				TurnID string `json:"turn_id"`
			} `json:"internal_chat_message_metadata_passthrough"`

			FileSystemSandboxPolicy json.RawMessage `json:"file_system_sandbox_policy"`
			PermissionProfile       json.RawMessage `json:"permission_profile"`
			ActivePermissionProfile json.RawMessage `json:"active_permission_profile"`
		}{ApprovalPolicy: json.RawMessage(`""`)}
		if err := json.Unmarshal(record.Payload, &payload); err != nil {
			return thread, fmt.Errorf("line %d payload: %w", lineNumber, err)
		}
		if meter != nil && (record.Type == "session_meta" || record.Type == "event_msg") {
			meter.record(record.Type, record.Timestamp, payload.codexUsageEvent, nil)
		}
		if record.Type == "event_msg" && payload.Type == "task_started" {
			if payload.TurnID == "" {
				return thread, fmt.Errorf("task_started has no turn_id")
			}
			// A native start selects the next interval without terminating its predecessor.
			if usageErr != nil {
				return thread, usageErr
			}
			clear(responses)
			if _, exists := turnIndex[payload.TurnID]; exists {
				return thread, fmt.Errorf("duplicate task_started turn %s", payload.TurnID)
			}
			thread.Turns = append(thread.Turns, CodexTurn{ID: payload.TurnID, State: "running"})
			current = len(thread.Turns) - 1
			turnIndex[payload.TurnID] = current
			continue
		}
		if current < 0 {
			if thread.SourceSubagent && record.Type == "response_item" && record.Metadata.InheritedUserMessage {
				conversation := payload.Type == "message" && (payload.Role == "user" || payload.Role == "assistant")
				contextOutput := payload.Type == "function_call_output"
				thread.InheritedParentConversation = thread.InheritedParentConversation || conversation || contextOutput
			}
			if record.Type == "event_msg" && payload.Type == "item_completed" && payload.Item.Type == "CommandExecution" {
				return thread, fmt.Errorf("native command has no original turn")
			}
			continue
		}
		turn := &thread.Turns[current]
		switch record.Type {
		case "turn_context":
			if payload.TurnID != turn.ID || turn.State != "running" || payload.Model == "" || payload.Effort == "" {
				return thread, fmt.Errorf("turn_context does not identify active turn %s and model/effort", turn.ID)
			}
			if turn.Model != "" && (turn.Model != payload.Model || turn.Effort != payload.Effort) {
				return thread, fmt.Errorf("turn_context changes model/effort within turn %s", turn.ID)
			}
			turn.Model, turn.Effort = payload.Model, payload.Effort
			turn.Workspace = payload.Cwd
			thread.Workspace = turn.Workspace
			turn.ApprovalPolicy, turn.ApprovalsReviewer, turn.SandboxPolicy = payload.ApprovalPolicy, payload.ApprovalsReviewer, payload.SandboxPolicy
			turn.FileSystemSandboxPolicy = payload.FileSystemSandboxPolicy
			turn.PermissionProfile = payload.PermissionProfile
			turn.ActivePermissionProfile = payload.ActivePermissionProfile
		case "event_msg":
			itemStarted := payload.Type == "item_started"
			itemCompleted := payload.Type == "item_completed"
			spawn := payload.Item.Type == "CollabAgentToolCall" && payload.Item.Tool == "spawnAgent"
			if (itemStarted || itemCompleted) && (spawn || payload.Item.Type == "SubAgentActivity" || payload.Item.Type == "McpToolCall" || payload.Item.Type == "DynamicToolCall") ||
				itemCompleted && payload.Item.Type == "CommandExecution" {
				item := payload.Item
				index, found := turnIndex[payload.TurnID]
				if payload.ThreadID != thread.ID || !found {
					if item.Type == "DynamicToolCall" || fromTurn && payload.ThreadID == thread.ID {
						continue
					}
					return thread, fmt.Errorf("native item does not identify thread %s turn %s", thread.ID, turn.ID)
				}
				origin := &thread.Turns[index]
				if item.Type == "DynamicToolCall" {
					if thread.DynamicCalls == nil {
						thread.DynamicCalls = map[string]map[string]CodexDynamicToolCall{}
					}
					if thread.DynamicCalls[origin.ID] == nil {
						thread.DynamicCalls[origin.ID] = map[string]CodexDynamicToolCall{}
					}
					var reason string
					if itemCompleted && item.Status == "failed" {
						_ = json.Unmarshal(item.Error, &reason)
					}
					thread.DynamicCalls[origin.ID][item.ID] = CodexDynamicToolCall{Tool: item.Tool, Status: item.Status, Error: reason, Arguments: item.Arguments, Success: item.Success}
				}
				if spawn || itemStarted && item.Type == "SubAgentActivity" && item.AgentPath != "" {
					thread.SpawnAttempts = append(thread.SpawnAttempts, CodexSpawnAttempt{
						Turn: origin.ID, AgentPath: item.AgentPath, Prompt: item.Prompt, TaskName: codexSpawnTaskName(item.Arguments),
					})
				}
				if itemCompleted && item.Type == "SubAgentActivity" && item.AgentThreadID != "" && item.AgentPath != "" {
					if thread.Children == nil {
						thread.Children = map[string]string{}
					}
					if previous := thread.Children[item.AgentPath]; previous != "" && previous != item.AgentThreadID {
						return thread, fmt.Errorf("Codex agent path %s identifies multiple native children", item.AgentPath)
					}
					thread.Children[item.AgentPath] = item.AgentThreadID
				}
				if item.Type == "McpToolCall" {
					if item.ID == "" || item.Server == "" || item.Tool == "" {
						return thread, fmt.Errorf("native MCP item has no original call identity")
					}
					if itemStarted {
						if thread.OpenMCPCalls == nil {
							thread.OpenMCPCalls = map[string]map[string]InvocationToolCall{}
						}
						if thread.OpenMCPCalls[origin.ID] == nil {
							thread.OpenMCPCalls[origin.ID] = map[string]InvocationToolCall{}
						}
						thread.OpenMCPCalls[origin.ID][item.ID] = InvocationToolCall{
							Namespace: item.Server, Name: item.Tool, Arguments: string(item.Arguments),
						}
						continue
					}
					delete(thread.OpenMCPCalls[origin.ID], item.ID)
					key, digest := nativeItem{item.Type, origin.ID, item.ID}, sha256.Sum256(item.Result)
					duplicate := false
					for _, call := range origin.Tools {
						if call.Type == item.Type && call.CallID == item.ID {
							if call.Namespace != item.Server || call.Name != item.Tool || call.NativeStatus != item.Status || call.Arguments != string(item.Arguments) || outputs[key] != digest {
								return thread, fmt.Errorf("native MCP item %s changes its original facts", item.ID)
							}
							duplicate = true
						}
					}
					if !duplicate {
						outputs[key] = digest
						call := CodexToolCall{Type: item.Type, CallID: item.ID, Namespace: item.Server, Name: item.Tool, NativeStatus: item.Status, Arguments: string(item.Arguments)}
						keep(&call, item.Result)
						origin.Tools = append(origin.Tools, call)
					}
				}
				if item.Type == "CommandExecution" {
					if item.ID == "" {
						return thread, fmt.Errorf("native command has no original item identity")
					}
					if thread.NativeCalls == nil {
						thread.NativeCalls = map[string][]InvocationToolCall{}
					}
					key, digest := nativeItem{item.Type, origin.ID, item.ID}, sha256.Sum256(record.Payload)
					duplicate := false
					for _, call := range thread.NativeCalls[origin.ID] {
						if call.ItemID == item.ID {
							if outputs[key] != digest {
								return thread, fmt.Errorf("native command item %s changes its original facts", item.ID)
							}
							duplicate = true
						}
					}
					if !duplicate {
						outputs[key] = digest
						call := InvocationToolCall{Type: item.Type, ItemID: item.ID, Arguments: string(item.Command)}
						keep(&call, record.Payload)
						thread.NativeCalls[origin.ID] = append(thread.NativeCalls[origin.ID], call)
					}
				}
			}
			state := ""
			switch payload.Type {
			case "task_complete":
				state = "completed"
			case "turn_aborted":
				state = "aborted"
				if payload.Reason == "interrupted" {
					state = "interrupted"
				}
			}
			if state != "" {
				if payload.TurnID != turn.ID || turn.State != "running" {
					return thread, fmt.Errorf("%s does not identify active turn %s", payload.Type, turn.ID)
				}
				turn.State, turn.Reason = state, payload.Reason
			}
		case "response_item":
			if payload.Type != "function_call" && payload.Type != "function_call_output" && payload.Type != "custom_tool_call" && payload.Type != "custom_tool_call_output" {
				continue
			}
			if payload.Metadata.TurnID != turn.ID || turn.State != "running" {
				return thread, fmt.Errorf("tool fact does not identify active turn %s", turn.ID)
			}
			// Named context outputs have an item identity but no execution identity.
			if payload.Type == "function_call_output" && payload.CallID == "" && payload.ID != "" && payload.Namespace != "" && payload.Name != "" {
				continue
			}
			if payload.CallID == "" {
				return thread, fmt.Errorf("tool fact does not identify active turn %s", turn.ID)
			}
			if payload.Type == "function_call" || payload.Type == "custom_tool_call" {
				if payload.Name == "" {
					return thread, fmt.Errorf("tool call %s has no name", payload.CallID)
				}
				if payload.Type == "function_call" && (payload.Name == "spawn_agent" || strings.HasSuffix(payload.Name, "__spawn_agent")) {
					if name := codexSpawnTaskName([]byte(payload.Arguments)); name != "" {
						thread.SpawnAttempts = append(thread.SpawnAttempts, CodexSpawnAttempt{Turn: turn.ID, TaskName: name})
					}
				}
				opaque := payload.Type == "custom_tool_call" && payload.Name == "exec" || payload.Type == "function_call" && payload.Name == "wait"
				turn.Tools = append(turn.Tools, CodexToolCall{Type: payload.Type, ItemID: payload.ID, CallID: payload.CallID, Namespace: payload.Namespace, Name: payload.Name, Arguments: payload.Arguments, Input: payload.Input, Private: opaque})
				continue
			}
			matched := false
			for index := range turn.Tools {
				call := &turn.Tools[index]
				if call.CallID == payload.CallID && payload.Type == call.Type+"_output" {
					keep(call, payload.Output)
					matched = true
					break
				}
			}
			if !matched {
				return thread, fmt.Errorf("tool output %s has no matching call in turn %s", payload.CallID, turn.ID)
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return thread, err
	}
	return thread, usageErr
}

// decodeCodexRecord decodes one terminated rollout line into record. When a
// write fails, the Codex recorder reopens the rollout, terminates the partial
// line and writes the whole record again with the same ordinal (openai/codex
// codex-rs/rollout/src/recorder.rs: write_pending_items_once,
// ensure_rollout_is_newline_terminated). Its own readers skip a line that does
// not decode (recorder.rs rollout loading, reverse_jsonl_scanner.rs), and every
// rollout reader here skips it the same way.
func decodeCodexRecord(line []byte, record any) bool {
	return json.Unmarshal(line, record) == nil
}

func scanCodexThreadIdentity(scanner *bufio.Scanner) (CodexThread, int, error) {
	var thread CodexThread
	lineNumber := 0
	for scanner.Scan() {
		lineNumber++
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var record codexThreadRecord
		if !decodeCodexRecord(line, &record) {
			continue
		}
		if record.Type != "session_meta" {
			return thread, lineNumber, fmt.Errorf("first record is not session_meta")
		}
		err := readCodexThreadIdentity(record.Payload, &thread)
		return thread, lineNumber, err
	}
	if err := scanner.Err(); err != nil {
		return thread, lineNumber, err
	}
	return thread, lineNumber, ErrInvocationPending
}

func readCodexThreadIdentity(raw json.RawMessage, thread *CodexThread) error {
	var metadata struct {
		ID        string          `json:"id"`
		SessionID string          `json:"session_id"`
		Source    json.RawMessage `json:"source"`
	}
	var source struct {
		Subagent *struct {
			ThreadSpawn *struct {
				ParentThreadID string `json:"parent_thread_id"`
				AgentPath      string `json:"agent_path"`
			} `json:"thread_spawn"`
		} `json:"subagent"`
	}
	metadataErr := json.Unmarshal(raw, &metadata)
	var sourceErr error
	if json.Unmarshal(metadata.Source, &thread.source) != nil {
		sourceErr = json.Unmarshal(metadata.Source, &source)
		// Even an invalid spawn must not be billed for inherited parent records.
		thread.SourceSubagent = source.Subagent != nil && source.Subagent.ThreadSpawn != nil
	}
	if metadataErr != nil {
		return metadataErr
	}
	if !codexThreadID.MatchString(metadata.ID) {
		return fmt.Errorf("first session_meta has no native UUID entity identity")
	}
	thread.ID, thread.RootSessionID = metadata.ID, metadata.SessionID
	if sourceErr != nil {
		return fmt.Errorf("session_meta source: %w", sourceErr)
	}
	if thread.SourceSubagent {
		spawn := source.Subagent.ThreadSpawn
		if !codexThreadID.MatchString(spawn.ParentThreadID) || spawn.ParentThreadID == thread.ID {
			return fmt.Errorf("session_meta thread_spawn has no distinct native parent identity")
		}
		thread.ParentThreadID, thread.AgentPath = spawn.ParentThreadID, spawn.AgentPath
	}
	return nil
}

// verifyCodexController checks the two facts a controller call rests on: the
// session's creation metadata names a top-level rollout, and the call's turn
// started in one of its rollouts.
func verifyCodexController(call Call, home string) (bool, error) {
	if call.Parent != "" {
		return false, nil
	}
	var controller, matched bool
	// The turn is located on the file whose identity was just validated; a
	// top-level rollout is never parsed whole.
	probe := func(file *os.File, _ *bufio.Scanner, thread CodexThread) (bool, error) {
		if thread.ParentThreadID != "" || call.Turn == "" {
			return false, nil
		}
		_, started, _, err := scanCodexTurnTail(file, call.Turn, func(row codexTurnRecord) bool {
			return row.Type != "event_msg" || row.Payload.Type != "task_started" || row.Payload.TurnID != call.Turn
		})
		if err != nil || !started {
			return false, err
		}
		if matched {
			return false, fmt.Errorf("Codex call turn %s identifies multiple original rollouts", call.Turn)
		}
		matched = true
		return false, nil
	}
	err := visitCodexRollouts(home, call.Session, probe, false, func(thread CodexThread) error {
		controller = controller || thread.ParentThreadID == ""
		return nil
	})
	if err != nil {
		return false, err
	}
	if !controller || call.Turn == "" || matched {
		return controller, nil
	}
	return false, fmt.Errorf("Codex call turn %s is absent from its original controller source", call.Turn)
}
