package harness

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
)

func codexToolDeclarationDigest(declarations any) (string, error) {
	body, err := jsondoc.CanonicalBody(declarations)
	if err != nil {
		return "", err
	}
	return definition.Digest(body), nil
}

func codexContinuationBinding(request any) (map[string]any, error) {
	handle := jsondoc.Get(request, "continuation")
	if handle == nil {
		return nil, nil
	}
	value := jsondoc.Object(jsondoc.Get(handle, "payload"))
	if jsondoc.Get(jsondoc.Get(request, "engine"), "execution") == nil || nativeSelectionString(jsondoc.Get(request, "sourceResult")) == "" || jsondoc.Get(handle, "provider") != host.Codex || nativeSelectionString(value["threadId"]) == "" || nativeSelectionString(value["toolsDigest"]) == "" {
		return nil, &blockedError{message: "CODEX_BINDING: continuation requires its original thread and tool declarations"}
	}
	return value, nil
}

// Codex restores the persistent tool declarations from the original thread.
// The next process registers its own callbacks for the new signed execution.
func codexContinuationEvidence(directory, identity string) (workflow.NativeHandle, error) {
	request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		return workflow.NativeHandle{}, err
	}
	source, err := codexOriginalTurn(directory)
	if err != nil {
		return workflow.NativeHandle{}, err
	}
	if jsondoc.Get(source, "threadId") != identity {
		return workflow.NativeHandle{}, &blockedError{message: "CODEX_BINDING: continuation differs from the verified original thread"}
	}
	previous, err := codexContinuationBinding(request)
	if err != nil {
		return workflow.NativeHandle{}, err
	}
	digest := nativeSelectionString(previous["toolsDigest"])
	if previous == nil {
		declarations := jsondoc.Get(jsondoc.Get(source, "thread_request"), "dynamicTools")
		if len(jsondoc.List(declarations)) == 0 {
			return workflow.NativeHandle{}, &blockedError{message: "CODEX_BINDING: original thread did not record its dynamic tool declarations"}
		}
		digest, err = codexToolDeclarationDigest(declarations)
		if err != nil {
			return workflow.NativeHandle{}, err
		}
	}
	configuration := jsondoc.Get(source, "configuration")
	policy := map[string]any{}
	for _, key := range []string{"approvalPolicy", "approvalsReviewer", "runtimeWorkspaceRoots", "model", "modelProvider", "sandbox", "activePermissionProfile"} {
		policy[key] = jsondoc.Get(configuration, key)
	}
	body, err := json.Marshal(map[string]any{"threadId": identity, "toolsDigest": digest, "readOnly": jsondoc.Get(request, "read_only"), "policy": policy})
	return workflow.NativeHandle{Provider: host.Codex, Payload: body}, err
}

func codexVerifyContinuation(request, configuration any, thread string) error {
	continuation, err := codexContinuationBinding(request)
	if err != nil || continuation == nil {
		return err
	}
	if continuation["threadId"] != thread {
		return &blockedError{message: "CODEX_BINDING: resume did not return the original thread"}
	}
	readOnly, originalReadOnly := jsondoc.Get(request, "read_only"), continuation["readOnly"]
	if readOnly != originalReadOnly && (originalReadOnly != true || readOnly != false) {
		return &blockedError{message: "CODEX_BINDING: continuation differs from the original role"}
	}
	profile := nativeBindingEnvironment(jsondoc.Get(request, "binding"))["CODEX_PERMISSION_PROFILE"]
	roleUnlocked := originalReadOnly == true && readOnly == false && profile != ""
	policy := jsondoc.Object(continuation["policy"])
	for key, original := range policy {
		if (key == "sandbox" || key == "activePermissionProfile") && roleUnlocked {
			continue
		}
		if !jsondoc.ValuesEqual(original, jsondoc.Get(configuration, key)) {
			return &blockedError{message: "CODEX_CONFIG: resumed thread differs in " + key}
		}
	}
	return nil
}

func codexExecutionUsage(directory string, transcript []byte, sample func(string) ([]byte, error)) (host.Usage, error) {
	body, err := sample(filepath.Join(directory, "native-source.json"))
	if err != nil {
		return host.Usage{}, err
	}
	source, err := jsondoc.Decode(body)
	if err != nil {
		return host.Usage{}, err
	}
	thread := nativeSelectionString(jsondoc.Get(source, "threadId"))
	if thread == "" {
		return host.Usage{}, fmt.Errorf("Codex usage has no original native thread")
	}
	journal, err := sample(filepath.Join(directory, "native-events.jsonl"))
	if err != nil {
		return host.Usage{}, err
	}
	_, evidence, err := parseCodexTurnJournal(source, newCodexReadProof(directory, source, sample), func(handle func(any) error) error {
		return forEachEventLineReader(bytes.NewReader(journal), func(line string) error {
			frame, err := jsondoc.Decode([]byte(line))
			if err != nil {
				return err
			}
			return handle(frame)
		})
	}, nil)
	if err != nil {
		return host.Usage{}, err
	}
	return host.ReadCodexExecutionUsage(transcript, thread, maps.Keys(evidence))
}
