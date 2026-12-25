package host

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"formal-gates/internal/atomicfile"
)

// codexTurnRecord is the part of a rollout record that newest-first turn
// readers use.
type codexTurnRecord struct {
	Type    string
	Payload struct {
		Type, ID, Name, Input, Model string
		CallID                       string          `json:"call_id"`
		TurnID                       string          `json:"turn_id"`
		Approval                     json.RawMessage `json:"approval_policy"`
		Sandbox                      json.RawMessage `json:"sandbox_policy"`
		Profile                      json.RawMessage `json:"permission_profile"`
		Metadata                     struct {
			TurnID string `json:"turn_id"`
		} `json:"internal_chat_message_metadata_passthrough"`
	}
}

// A Codex controller cell holds only its input and this fixed loader. The
// loader reads the installed driver from the cell's single formal-gates
// program_source tool and runs it on that input, so the exact cell text is the
// evidence that a call is the installed controller program. Any other
// statement could change globals first or keep running after the driver
// returns, so the complete cell must match.
const (
	codexWorkerCellPrefix = "const input = JSON.parse("
	codexWorkerCellSuffix = `);
const [sourceTool, ...others] = ALL_TOOLS.map(tool => tool.name).filter(name => name.startsWith('mcp__') && name.endsWith('__program_source'));
if (!sourceTool || others.length) throw new Error('Exactly one formal-gates program_source tool is required');
const reply = await tools[sourceTool]({source: {transport: 'codex-code-mode'}});
if (reply.isError) throw new Error(reply.content?.[0]?.text || 'program_source failed');
const {source} = reply.structuredContent;
const result = await new (Object.getPrototypeOf(async function () {}).constructor)('input', source)({...input, sourceTool});
text(result)`
)

// CodexWorkerCell renders the controller cell for a JavaScript string literal
// holding the input object's JSON.
func CodexWorkerCell(input string) string {
	return codexWorkerCellPrefix + input + codexWorkerCellSuffix
}

func isCodexWorkerCell(cell string) bool {
	// The model and the host may serialize the same cell with different line endings.
	cell = strings.ReplaceAll(cell, "\r\n", "\n")
	// The exec transport consumes its options header before evaluating the cell.
	firstLine, body, _ := strings.Cut(cell, "\n")
	if header, found := strings.CutPrefix(strings.TrimLeft(firstLine, " \t"), "// @exec:"); found {
		var options map[string]int
		if err := json.Unmarshal([]byte(header), &options); err != nil || options == nil {
			return false
		}
		for name := range options {
			if name != "yield_time_ms" && name != "max_output_tokens" {
				return false
			}
		}
		cell = body
	}
	input, ok := strings.CutPrefix(strings.TrimSpace(cell), codexWorkerCellPrefix)
	if !ok {
		return false
	}
	input, ok = strings.CutSuffix(input, codexWorkerCellSuffix)
	if !ok {
		return false
	}
	var quoted string
	var selection map[string]json.RawMessage
	return json.Unmarshal([]byte(input), &quoted) == nil && json.Unmarshal([]byte(quoted), &selection) == nil && selection != nil
}

// codexParentEntry renders the controller cell that continues the run from the
// original parent session, which gives that call its own native tool authority.
// A Codex configuration can keep the subagent tools out of Code Mode; the cell
// cannot change that, so the entry names the user's setting.
func codexParentEntry(root, runID string) string {
	input, _ := json.Marshal(map[string]string{"root": root, "continuation": runID})
	literal, _ := json.Marshal(string(input))
	return "In the original parent session, run only the code below as one Code Mode cell (an optional // @exec: first line is allowed). " +
		"If the same problem returns after the cell has run, this Codex session does not expose its subagent tools to Code Mode, and running the cell again there cannot help. " +
		"Ask the user to set non_code_mode_only = false under [features.multi_agent_v2] in Codex's config.toml, then start a new Codex session and run the cell there to continue this run.\n```js\n" + CodexWorkerCell(string(literal)) + "\n```"
}

func readCodexCommandCell(home string, call Call) (string, string, error) {
	if call.Source.Transport != CodexCodeModeTransport || call.ItemID == "" || call.CallID == "" || call.Turn == "" || call.Parent != "" || call.Agent != "" {
		return "", "", fmt.Errorf("HOST_COMMAND_UNAVAILABLE: the original controller's Code Mode call is required")
	}
	var id string
	path, err := scanCodexCommandTurn(home, call.Session, call.Turn, func(row codexTurnRecord) bool {
		item := row.Payload
		if item.Type != "custom_tool_call" || item.ID != call.ItemID {
			return true
		}
		if item.Metadata.TurnID == call.Turn && item.Name == "exec" && isCodexWorkerCell(item.Input) {
			id = item.CallID
		}
		return false
	})
	if err == nil && id == "" {
		err = fmt.Errorf("HOST_COMMAND_UNAVAILABLE: the original call does not contain the installed Code Mode program")
	}
	return id, path, err
}

func scanCodexCommandTurn(home, session, turn string, visit func(codexTurnRecord) bool) (string, error) {
	if home == "" || !codexThreadID.MatchString(session) || turn == "" {
		return "", fmt.Errorf("original Codex command turn identity is unavailable")
	}
	paths, err := codexActiveRolloutPaths(home, "rollout-*-"+session+"*.jsonl")
	if err != nil {
		return "", err
	}
	slices.Reverse(paths)
	for _, path := range paths {
		ids := codexRolloutName.FindStringSubmatch(filepath.Base(path))
		if ids == nil || ids[1] != session {
			continue
		}
		done, _, err := scanCodexRolloutTurn(path, session, turn, visit)
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, ErrInvocationPending) {
			continue
		}
		if err != nil || done {
			return path, err
		}
	}
	return "", nil
}

// scanCodexRolloutTurn visits the records of a top-level rollout of session
// newest first, back to the start of turn, and reports whether visit stopped
// the scan and the offset of the record it stopped at. A rollout of another
// session or a native child is not visited.
func scanCodexRolloutTurn(path, session, turn string, visit func(codexTurnRecord) bool) (bool, int64, error) {
	file, err := atomicfile.OpenRead(path)
	if err != nil {
		return false, 0, err
	}
	defer file.Close()
	_, _, found, at, err := scanCodexFileTurn(file, session, turn, visit)
	return found, at, err
}

// scanCodexFileTurn is scanCodexRolloutTurn on an open rollout. It also
// returns the rollout's identity and the size the scan sampled, so a caller
// reading on from the offset sees the same bytes the scan did.
func scanCodexFileTurn(file *os.File, session, turn string, visit func(codexTurnRecord) bool) (CodexThread, int64, bool, int64, error) {
	thread, _, err := scanCodexThreadIdentity(codexThreadScanner(file))
	if err != nil || thread.ID != session || thread.ParentThreadID != "" {
		return thread, 0, false, 0, err
	}
	size, found, at, err := scanCodexTurnTail(file, turn, visit)
	return thread, size, found, at, err
}

// scanCodexTurnTail visits the records of an open rollout newest first, back
// to the start of turn, and returns the size it sampled.
func scanCodexTurnTail(file *os.File, turn string, visit func(codexTurnRecord) bool) (int64, bool, int64, error) {
	stat, err := file.Stat()
	if err != nil {
		return 0, false, 0, err
	}
	size := stat.Size()
	found, at := false, int64(0)
	err = scanTranscriptTail(file, size, func(line []byte, offset int64) bool {
		var row codexTurnRecord
		if !decodeCodexRecord(line, &row) {
			return true
		}
		if !visit(row) {
			found, at = true, offset
			return false
		}
		return row.Type != "event_msg" || row.Payload.Type != "task_started" || row.Payload.TurnID != turn
	})
	return size, found, at, err
}
