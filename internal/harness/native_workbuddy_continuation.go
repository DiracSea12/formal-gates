package harness

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
)

type workbuddyContinuation struct {
	Session         string `json:"session"`
	Workspace       string `json:"workspace"`
	NativeWorkspace string `json:"nativeWorkspace"`
	Record          string `json:"record"`
	Model           string `json:"model"`
	PreviousResult  string `json:"previousResult"`
}

func workbuddyContinuationBinding(request any) (workbuddyContinuation, error) {
	var continuation workbuddyContinuation
	handle := jsondoc.Get(request, "continuation")
	if handle == nil {
		return continuation, nil
	}
	body, err := json.Marshal(jsondoc.Get(handle, "payload"))
	if err != nil {
		return continuation, err
	}
	if err := json.Unmarshal(body, &continuation); err != nil {
		return continuation, err
	}
	workspace := nativeSelectionString(jsondoc.Get(request, "workspace"))
	if jsondoc.Get(handle, "provider") != host.WorkBuddy || workbuddyExecutionID(request) == "" ||
		nativeSelectionString(jsondoc.Get(request, "sourceResult")) == "" || !workbuddyResumeID(continuation.Session) ||
		workspace == "" || !vcs.SamePath(workspace, continuation.Workspace) ||
		!filepath.IsAbs(continuation.NativeWorkspace) || filepath.Base(continuation.NativeWorkspace) != continuation.Session ||
		!filepath.IsAbs(continuation.Record) || continuation.Model == "" || !workbuddyResumeID(continuation.PreviousResult) {
		return workbuddyContinuation{}, &blockedError{message: "WORKBUDDY_BINDING: continuation requires the original session, workspaces and completion"}
	}
	return continuation, nil
}

func workbuddyResumeID(id string) bool {
	if len(id) != 36 || id[8] != '-' || id[13] != '-' || id[18] != '-' || id[23] != '-' {
		return false
	}
	raw, err := hex.DecodeString(strings.ReplaceAll(id, "-", ""))
	return err == nil && len(raw) == 16
}

func workbuddyExecutionID(request any) string {
	return nativeSelectionString(jsondoc.Get(jsondoc.Get(jsondoc.Get(request, "engine"), "execution"), "executionId"))
}

// Use the native boundary's UUID timestamp and the signed successor identity
// for the CLI's compact UUIDv7. A second reader derives the same request ID.
func (continuation workbuddyContinuation) requestID(request any) string {
	return workbuddyInputID(workbuddyExecutionID(request), workbuddyResultClock(continuation.PreviousResult))
}

func workbuddyResultClock(id string) []byte {
	stamp, _ := hex.DecodeString(strings.ReplaceAll(id[:13], "-", ""))
	return stamp
}

func workbuddyInputID(seed string, clock []byte) string {
	digest := sha256.Sum256([]byte(seed))
	copy(digest[:6], clock)
	digest[6] = digest[6]&15 | 112
	digest[8] = digest[8]&63 | 128
	return hex.EncodeToString(digest[:16])
}

func workbuddyInputClock(unixMillis int64) []byte {
	var stamp [8]byte
	binary.BigEndian.PutUint64(stamp[:], uint64(unixMillis))
	return stamp[2:]
}

func (continuation workbuddyContinuation) matchesRequest(request, frame any) bool {
	return jsondoc.Get(frame, "session_id") == continuation.Session && jsondoc.Get(frame, "_requestId") == continuation.requestID(request)
}

func workbuddyContinuationEvidence(directory, identity string) (workflow.NativeHandle, error) {
	observed, err := runnerStartEvidence("workbuddy", directory)
	if err != nil {
		return workflow.NativeHandle{}, err
	}
	request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		return workflow.NativeHandle{}, err
	}
	source, err := readJSONFile(filepath.Join(directory, "source.json"))
	if err != nil {
		return workflow.NativeHandle{}, err
	}
	start, err := readJSONFile(filepath.Join(directory, "identity.json"))
	if err != nil {
		return workflow.NativeHandle{}, err
	}
	record, err := workbuddySessionRecord(request, identity)
	if err != nil {
		return workflow.NativeHandle{}, err
	}
	continuation := workbuddyContinuation{
		Session: identity, Workspace: nativeSelectionString(jsondoc.Get(start, "workspace")),
		NativeWorkspace: nativeSelectionString(jsondoc.Get(start, "nativeWorkspace")),
		Model:           nativeSelectionString(jsondoc.Get(jsondoc.Get(source, "selection"), "model")),
		PreviousResult:  nativeSelectionString(jsondoc.Get(jsondoc.Get(source, "native_result"), "uuid")),
		Record:          record,
	}
	if observed != identity || jsondoc.Get(source, "identity") != identity || !workbuddyResumeID(identity) ||
		!workbuddyResumeID(continuation.PreviousResult) || continuation.Model == "" || record == "" ||
		!workbuddyResumeWorkspace(continuation.NativeWorkspace) || filepath.Base(continuation.NativeWorkspace) != identity ||
		!vcs.SamePath(continuation.NativeWorkspace, nativeSelectionString(jsondoc.Get(jsondoc.Get(start, "acknowledgement"), "cwd"))) {
		return workflow.NativeHandle{}, &blockedError{message: "WORKBUDDY_BINDING: original session storage and native completion could not be verified"}
	}
	body, err := json.Marshal(continuation)
	return workflow.NativeHandle{Provider: host.WorkBuddy, Payload: body}, err
}

func workbuddySessionRecord(request any, identity string) (string, error) {
	root := nativeSelectionString(jsondoc.Get(jsondoc.Get(jsondoc.Get(request, "binding"), "environment"), "CODEBUDDY_CONFIG_DIR"))
	return host.WorkBuddySessionRecordPath(root, identity)
}

func workbuddyVerifyStart(request, acknowledgement any, identity string) error {
	if err := nativeInitAcknowledgement(request, acknowledgement, identity); err != nil {
		return err
	}
	if signedGrant(request).ControllerCommands() {
		if err := verifyTaskTools("WORKBUDDY", request, acknowledgement); err != nil {
			return err
		}
	}
	continuation, err := workbuddyContinuationBinding(request)
	if err != nil || continuation.Session == "" {
		return err
	}
	if identity != continuation.Session || !vcs.SamePath(continuation.NativeWorkspace, nativeSelectionString(jsondoc.Get(acknowledgement, "cwd"))) ||
		jsondoc.Get(acknowledgement, "model") != continuation.Model || jsondoc.Get(acknowledgement, "permissionMode") != workbuddyPermissionMode(request) {
		return &blockedError{message: "WORKBUDDY_BINDING: resumed session, work directory, model or permissions differ"}
	}
	return nil
}

func workbuddyResumeFrames(request any, continuation workbuddyContinuation) func(any) error {
	initialized := false
	return func(frame any) error {
		if !streamSubagent(frame) {
			switch jsondoc.Get(frame, "type") {
			case "system":
				if jsondoc.Get(frame, "subtype") == "init" {
					if err := workbuddyVerifyStart(request, frame, continuation.Session); err != nil {
						return err
					}
					initialized = true
				}
			case "assistant":
				if !continuation.matchesRequest(request, frame) {
					return &blockedError{message: "WORKBUDDY_BINDING: resumed output belongs to another request"}
				}
			case "control_request", "result":
				if !initialized {
					return &blockedError{message: "WORKBUDDY_BINDING: resumed execution lacks its original session acknowledgement"}
				}
				if jsondoc.Get(frame, "type") == "result" && jsondoc.Get(frame, "is_error") == false {
					if err := workbuddyCheckResult(request, frame); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}
}

func (continuation workbuddyContinuation) verifyRecord(request any) error {
	path, err := workbuddySessionRecord(request, continuation.Session)
	if err != nil {
		return err
	}
	if path == "" || !vcs.SamePath(path, continuation.Record) {
		return &blockedError{message: fmt.Sprintf("WORKBUDDY_BINDING: original native session record %s is unavailable", continuation.Session), host: true}
	}
	return nil
}
