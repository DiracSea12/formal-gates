package harness

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strconv"

	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
)

func dshContinuationBinding(request any) (map[string]any, error) {
	handle := jsondoc.Get(request, "continuation")
	if handle == nil {
		return nil, nil
	}
	value := jsondoc.Object(jsondoc.Get(handle, "payload"))
	if jsondoc.Get(request, "engine") == nil || jsondoc.Get(handle, "provider") != host.DeepSeek ||
		nativeSelectionString(value["sessionId"]) == "" || nativeSelectionString(value["inputId"]) == "" ||
		!isIntegerLiteral(value["turn"]) || nativeSelectionString(jsondoc.Get(value["selection"], "model")) == "" {
		return nil, &blockedError{message: "DSH_BINDING: continuation requires its issued original session, input, turn and selection"}
	}
	return value, nil
}

// The continuation is taken from the original acknowledged and committed turn.
// The application supplies the identity of its accepted semantic result.
func dshContinuationEvidence(directory, identity string) (workflow.NativeHandle, error) {
	source, err := readJSONFile(filepath.Join(directory, "native-source.json"))
	if err != nil {
		return workflow.NativeHandle{}, err
	}
	turns, selection, request, err := dshAcknowledgedTurns(directory, identity, source)
	if err != nil {
		return workflow.NativeHandle{}, err
	}
	last := turns[len(turns)-1]
	if jsondoc.Get(last.end, "kind") != "completed" || nativeSelectionString(selection["model"]) == "" {
		return workflow.NativeHandle{}, &blockedError{message: "DSH_BINDING: continuation differs from the original completed turn"}
	}
	payload := map[string]any{
		"sessionId": identity, "inputId": last.inputID, "turn": last.number,
		"selection": dshContinuationSelection(selection),
	}
	if jsondoc.Get(request, "read_only") == true && signedGrant(request).Method == host.GrantExecutor {
		payload["preparedReadOnly"] = true
	}
	body, err := json.Marshal(payload)
	return workflow.NativeHandle{Provider: host.DeepSeek, Payload: body}, err
}

func dshContinuationSelection(selection any) map[string]any {
	return nativePickParams(jsondoc.Object(selection), "model", "reasoning_effort")
}

func dshVerifyStart(request, acknowledgement any, identity string) error {
	continuation, err := dshContinuationBinding(request)
	if err != nil {
		return err
	}
	if continuation == nil {
		return acpVerifyStart(request, acknowledgement, identity)
	}
	acknowledgedID := jsondoc.Get(acknowledgement, "sessionId")
	if continuation["sessionId"] != identity || acknowledgedID != nil && acknowledgedID != identity {
		return &blockedError{message: "DSH_BINDING: ACP resume refers to a different session"}
	}
	selection, err := acpSelection(acknowledgement)
	if err != nil || !jsondoc.ValuesEqual(continuation["selection"], dshContinuationSelection(selection)) {
		return &blockedError{message: "DSH_CONFIG: ACP resume did not preserve the original model and reasoning"}
	}
	return nil
}

func dshFollowingClaim(continuation map[string]any, current dshTurn) error {
	prior, priorErr := strconv.ParseInt(jsondoc.Text(continuation["turn"]), 10, 64)
	next, nextErr := strconv.ParseInt(current.id(), 10, 64)
	if priorErr != nil || nextErr != nil || next <= prior || current.inputID == continuation["inputId"] {
		return fmt.Errorf("DSH_BINDING: resumed input does not follow its original completed turn")
	}
	return nil
}
