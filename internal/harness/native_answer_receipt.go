package harness

import (
	"fmt"
	"os"
	"path/filepath"

	"formal-gates/internal/atomicfile"
	proofcodec "formal-gates/internal/harness/proof"
)

// NativeAnswerReceipt distinguishes a queued answer from the sender's delivered
// fact.
type NativeAnswerReceipt struct{ Status string }

func NativeAnswerPayloadDirectory(candidate NativeAnswerCandidate) (string, error) {
	return proofcodec.NativeInputPayloadDirectory(candidate.Directory, candidate.Pending)
}

func readNativeConsumedAnswer(directory string, record map[string]any) (map[string]any, error) {
	path, err := proofcodec.NativeConsumedAnswerPath(directory, record)
	if err != nil {
		return nil, err
	}
	value, err := readJSONFile(path)
	if err != nil {
		return nil, err
	}
	answer := objectOrEmpty(value)
	if !proofcodec.ValuesEqual(answer["connection"], record["connection"]) || !proofcodec.ValuesEqual(answer["request_id"], record["request_id"]) {
		return nil, fmt.Errorf("native answer differs from its original request binding")
	}
	if record["status"] == "delivered" {
		digest, err := nativeAnswerDigest(answer)
		if err != nil || digest != record["actualAnswerDigest"] {
			return nil, fmt.Errorf("original native answer differs from its delivered digest: %v", err)
		}
	}
	return answer, nil
}

func nativeAnswerSendFailure(directory string, record map[string]any, digest string) error {
	path := filepath.Join(directory, "interaction-status.json")
	failures, err := nativeInteractionStatus(directory)
	if err != nil {
		return err
	}
	for _, raw := range failures {
		failure := objectOrEmpty(raw)
		if failure["status"] == "answer-send-failed" && proofcodec.ValuesEqual(failure["connection"], record["connection"]) && proofcodec.ValuesEqual(failure["request_id"], record["request_id"]) && proofcodec.ValuesEqual(failure["method"], record["method"]) && (digest == "" || failure["attemptedAnswerDigest"] == digest) {
			payload, err := proofcodec.NativeConsumedAnswerPath(directory, record)
			if err != nil {
				return err
			}
			return fmt.Errorf("NATIVE_ANSWER_SEND_FAILED: original request %v on connection %v (%v): %v; original answer: %s; diagnosis: %s; restore the original execution through its supported recovery entry before continuing this request", record["request_id"], record["connection"], record["method"], getOrOf(failure, "error", "the original answer could not reach its native connection"), payload, path)
		}
	}
	return nil
}

func NativeAnswerConfirmationMessage(candidate NativeAnswerCandidate) string {
	return confirmationMessage(candidate)
}

// Ownership includes a pending request whose answer is queued or claimed by the sender.
func NativeAnswerBelongsToRun(run string, candidate NativeAnswerCandidate) (bool, error) {
	if matches, err := nativeExecutionBelongsToRun(run, candidate.Directory); err != nil || !matches {
		return false, err
	}
	records, err := readNativePendings(candidate.Directory)
	if err != nil {
		return false, err
	}
	original := nativePendingForBinding(records, candidate.Pending)
	if original == nil {
		return false, nil
	}
	return nativeHeldQuestion{candidate.Directory, original}.active()
}

// NativeDecisionFile binds this confirmation to the exact bytes read before the host wait.
type NativeDecisionFile struct {
	NativeAnswerCandidate
	path string
	body []byte
}

func readNativeDecisionFile(path string) (*NativeDecisionFile, error) {
	body, err := atomicfile.ReadFile(path)
	if err != nil {
		return nil, err
	}
	file := &NativeDecisionFile{path: path, body: body}
	if err := StrictDecode(body, &file.NativeAnswerCandidate); err != nil {
		return nil, err
	}
	return file, nil
}

// ReadNativeDecisionMaterial accepts only a decision published in its original request directory.
func ReadNativeDecisionMaterial(path string) (*NativeDecisionFile, error) {
	file, err := readNativeDecisionFile(path)
	if err != nil {
		return nil, err
	}
	directory, err := NativeAnswerPayloadDirectory(file.NativeAnswerCandidate)
	if err != nil {
		return nil, err
	}
	if resolveNativePath(filepath.Dir(path)) != resolveNativePath(filepath.Join(directory, "decisions")) {
		return nil, fmt.Errorf("native decision is outside its original request payload directory")
	}
	return file, nil
}

func nativeAnswerDigest(answer map[string]any) (string, error) {
	return proofcodec.NativeAnswerDigest(answer)
}

func nativeAnswerRequestBinding(record map[string]any) map[string]any {
	binding := nativePendingBinding(record)
	delete(binding, "status")
	delete(binding, "actualAnswerDigest")
	return binding
}

// RecordedNativeAnswer reads original answer and sender facts.
func RecordedNativeAnswer(candidate NativeAnswerCandidate) (NativeAnswerReceipt, bool, error) {
	answer, err := assembleNativeAnswerFromDirectory(candidate.Directory, candidate.Pending, candidate.Selection)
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
		if !proofcodec.ValuesEqual(nativeAnswerRequestBinding(record), nativeAnswerRequestBinding(candidate.Pending)) {
			continue
		}
		status := textOf(record["status"])
		if status == "delivered" {
			digest := textOf(getOrOf(record, "actualAnswerDigest", ""))
			if digest != want {
				return NativeAnswerReceipt{}, false, fmt.Errorf("native request was delivered a different original answer")
			}
			if _, err := readNativeConsumedAnswer(candidate.Directory, record); err != nil {
				return NativeAnswerReceipt{}, false, err
			}
			return NativeAnswerReceipt{Status: status}, true, nil
		}
		if err := nativeAnswerSendFailure(candidate.Directory, record, want); err != nil {
			return NativeAnswerReceipt{}, false, err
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
			if digest == want && proofcodec.ValuesEqual(getOf(queued, "connection"), candidate.Pending["connection"]) {
				return NativeAnswerReceipt{Status: "queued"}, true, nil
			}
		} else if !os.IsNotExist(err) {
			return NativeAnswerReceipt{}, false, err
		}
		consumed, err := readNativeConsumedAnswer(candidate.Directory, record)
		if err == nil {
			digest, err := nativeAnswerDigest(objectOrEmpty(consumed))
			if err != nil {
				return NativeAnswerReceipt{}, false, err
			}
			if digest == want && proofcodec.ValuesEqual(getOf(consumed, "connection"), candidate.Pending["connection"]) {
				return NativeAnswerReceipt{Status: "awaiting-delivery"}, false, nil
			}
		} else if !os.IsNotExist(err) {
			return NativeAnswerReceipt{}, false, err
		}
		return NativeAnswerReceipt{}, false, nil
	}
	return NativeAnswerReceipt{}, false, fmt.Errorf("original native request binding is unavailable")
}
