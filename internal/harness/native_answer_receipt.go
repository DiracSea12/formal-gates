package harness

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// NativeAnswerCandidate is the original complete saved native decision.
type NativeAnswerCandidate = nativeAnswerCandidate

// NativeAnswerReceipt distinguishes a queued answer from the sender's delivered
// fact and the backend's attributable observed continuation.
type NativeAnswerReceipt struct{ Status string }

func nativeInputPayloadDirectory(directory string, record map[string]any) (string, error) {
	request, err := json.Marshal([]any{record["connection"], record["request_id"]})
	if err != nil || record["request_id"] == nil {
		return "", fmt.Errorf("original native request is unavailable")
	}
	return filepath.Join(directory, "input-payloads", base64.RawURLEncoding.EncodeToString(request)), nil
}

func NativeAnswerPayloadDirectory(candidate NativeAnswerCandidate) (string, error) {
	return nativeInputPayloadDirectory(candidate.Directory, candidate.Pending)
}

func NativeAnswerConfirmationMessage(candidate NativeAnswerCandidate) (string, error) {
	return confirmationMessage(candidate)
}

func NativeAnswerBelongsToRun(run string, candidate NativeAnswerCandidate) (bool, error) {
	questions, err := nativeRunQuestions(run)
	if err != nil {
		return false, err
	}
	for _, held := range questions {
		if resolveNativePath(held.Directory) == resolveNativePath(candidate.Directory) && valuesEqual(nativePendingBinding(held.Record), candidate.Pending) {
			return true, nil
		}
	}
	return false, nil
}

// ReadNativeAnswerCandidate reads only a saved decision in its original
// request's payload directory. Submit still owns current binding validation.
func ReadNativeAnswerCandidate(path string) (NativeAnswerCandidate, error) {
	var candidate NativeAnswerCandidate
	body, err := os.ReadFile(path)
	if err != nil {
		return candidate, err
	}
	if err := StrictDecode(body, &candidate); err != nil {
		return candidate, err
	}
	directory, err := NativeAnswerPayloadDirectory(candidate)
	if err != nil {
		return candidate, err
	}
	if resolveNativePath(filepath.Dir(path)) != resolveNativePath(filepath.Join(directory, "decisions")) {
		return candidate, fmt.Errorf("native decision is outside its original request payload directory")
	}
	if _, err := assembleNativeAnswer(candidate.Pending, candidate.Selection); err != nil {
		return candidate, err
	}
	return candidate, nil
}

func nativeAnswerDigest(answer map[string]any) (string, error) {
	core := map[string]any{"request_id": answer["request_id"], "cancel": answer["cancel"] == true}
	if value := textOf(getOrOf(answer, "option", "")); value != "" {
		core["option"] = value
	}
	if value := answer["answers"]; value != nil {
		core["answers"] = value
	}
	return CanonicalDigest(core)
}

func nativeAnswerRequestBinding(record map[string]any) map[string]any {
	binding := nativePendingBinding(record)
	delete(binding, "status")
	delete(binding, "actualAnswerDigest")
	return binding
}

// RecordedNativeAnswer reads original answer and sender facts. An old delivered
// record without an exact digest cannot establish the proposed choice.
func RecordedNativeAnswer(candidate NativeAnswerCandidate) (NativeAnswerReceipt, bool, error) {
	answer, err := assembleNativeAnswer(candidate.Pending, candidate.Selection)
	if err != nil {
		return NativeAnswerReceipt{}, false, err
	}
	want, err := nativeAnswerDigest(answer)
	if err != nil {
		return NativeAnswerReceipt{}, false, err
	}
	records, err := readNativePendings(candidate.Directory)
	if err != nil {
		return NativeAnswerReceipt{}, false, err
	}
	for _, raw := range records {
		record := objectOrEmpty(raw)
		if !valuesEqual(nativeAnswerRequestBinding(record), nativeAnswerRequestBinding(candidate.Pending)) {
			continue
		}
		status := textOf(record["status"])
		if status == "delivered" || status == "observed" {
			digest := textOf(getOrOf(record, "actualAnswerDigest", ""))
			if digest == "" {
				return NativeAnswerReceipt{}, false, fmt.Errorf("NATIVE_ANSWER_RECEIPT_UNAVAILABLE: original delivery has no exact answer digest")
			}
			if digest != want {
				return NativeAnswerReceipt{}, false, fmt.Errorf("native request was delivered a different original answer")
			}
			return NativeAnswerReceipt{Status: status}, true, nil
		}
		if status != "pending" {
			return NativeAnswerReceipt{}, false, fmt.Errorf("original native request is no longer pending")
		}
		queued, err := readJSONFile(nativeAnswerPath(candidate.Directory))
		if err == nil {
			digest, err := nativeAnswerDigest(objectOrEmpty(queued))
			if err != nil {
				return NativeAnswerReceipt{}, false, err
			}
			if digest == want && valuesEqual(getOf(queued, "connection"), candidate.Pending["connection"]) {
				return NativeAnswerReceipt{Status: "queued"}, true, nil
			}
		} else if !os.IsNotExist(err) {
			return NativeAnswerReceipt{}, false, err
		}
		failures, err := readJSONFile(filepath.Join(candidate.Directory, "interaction-status.json"))
		if err != nil && !os.IsNotExist(err) {
			return NativeAnswerReceipt{}, false, err
		}
		for _, raw := range listOf(failures) {
			failure := objectOrEmpty(raw)
			if failure["status"] == "answer-send-failed" && valuesEqual(failure["connection"], candidate.Pending["connection"]) && valuesEqual(failure["request_id"], candidate.Pending["request_id"]) && valuesEqual(failure["method"], candidate.Pending["method"]) && failure["attemptedAnswerDigest"] == want {
				return NativeAnswerReceipt{}, false, fmt.Errorf("NATIVE_ANSWER_SEND_FAILED: the original answer could not reach its native connection")
			}
		}
		consumed, err := readJSONFile(filepath.Join(candidate.Directory, "interaction-answer.consumed.json"))
		if err == nil {
			digest, err := nativeAnswerDigest(objectOrEmpty(consumed))
			if err != nil {
				return NativeAnswerReceipt{}, false, err
			}
			if digest == want && valuesEqual(getOf(consumed, "connection"), candidate.Pending["connection"]) {
				return NativeAnswerReceipt{Status: "awaiting-delivery"}, false, nil
			}
		} else if !os.IsNotExist(err) {
			return NativeAnswerReceipt{}, false, err
		}
		return NativeAnswerReceipt{}, false, nil
	}
	return NativeAnswerReceipt{}, false, fmt.Errorf("original native request binding is unavailable")
}
