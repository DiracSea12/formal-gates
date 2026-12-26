package harness

import (
	"fmt"
	"os"
	"path/filepath"

	"formal-gates/internal/jsondoc"
)

// Input identities project original protocol subjects, not workflow control state.
type nativeInputIdentity struct {
	Session string
	Call    string
}

type nativeInputFailure struct {
	Identity  nativeInputIdentity
	Completed bool
}

// Live reception, submission and source recovery consume the same original input
// facts. A later successful call cannot settle another original question.
func verifyNativeInput(directory string) error {
	if _, err := os.Stat(filepath.Join(directory, "native-events.jsonl")); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		return err
	}
	provider := nativeSelectionString(jsondoc.Get(request, "provider"))
	if provider == "" {
		return nil
	}
	implementation, err := nativeImplementationFor(provider)
	if err != nil {
		return err
	}
	if implementation.inputFailures == nil {
		return nil
	}
	identity, err := readJSONFile(filepath.Join(directory, "identity.json"))
	if err != nil {
		return err
	}
	failures, err := implementation.inputFailures(directory, nativeSelectionString(jsondoc.Get(identity, "identity")))
	if err != nil || len(failures) == 0 {
		return err
	}
	unlock, err := lockNativeAnswer(directory)
	if err != nil {
		return err
	}
	defer unlock()
	records, err := readNativePendings(directory)
	if err != nil {
		return err
	}
	for _, failure := range failures {
		matched, settled := false, false
		for _, raw := range records {
			record := jsondoc.Object(raw)
			projection := implementation.projectInteraction(record)
			if projection.inputIdentity != failure.Identity {
				continue
			}
			matched = true
			delivered := record["status"] == "delivered" && nativeSelectionString(record["actualAnswerDigest"]) != ""
			if nativeInputRejected(record, projection) || failure.Completed && delivered {
				settled = true
				break
			}
		}
		if !settled {
			reason := "failed without a recoverable original input request"
			if matched {
				reason = "did not complete with its delivered original response"
			}
			return &blockedError{message: fmt.Sprintf("NATIVE_INPUT_UNAVAILABLE: original question %s in session %s %s", failure.Identity.Call, failure.Identity.Session, reason), host: true}
		}
	}
	return nil
}

func nativeInputRejected(record map[string]any, projection nativeInteractionProjection) bool {
	if record["status"] != "delivered" {
		return false
	}
	for _, action := range []string{"decline", "cancel"} {
		selection, err := nativeFormActionSelection(record, projection, action)
		if err != nil {
			continue
		}
		answer, err := assembleNativeAnswer(record, projection, selection)
		if err != nil {
			continue
		}
		digest, err := nativeAnswerDigest(answer)
		if err == nil && record["actualAnswerDigest"] == digest {
			return true
		}
	}
	return false
}
