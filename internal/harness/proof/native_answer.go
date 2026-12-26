package proof

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"path/filepath"

	"formal-gates/internal/jsondoc"
)

const nativeInputPayloads = "input-payloads"

func NativeInputPayloadDirectory(directory string, record map[string]any) (string, error) {
	request, err := json.Marshal([]any{record["connection"], record["request_id"]})
	if err != nil || record["request_id"] == nil {
		return "", fmt.Errorf("original native request is unavailable")
	}
	return filepath.Join(directory, nativeInputPayloads, base64.RawURLEncoding.EncodeToString(request)), nil
}

func NativeInputExecutionDirectory(payload string) string {
	return filepath.Dir(filepath.Dir(payload))
}

func NativeConsumedAnswerPath(directory string, record map[string]any) (string, error) {
	payload, err := NativeInputPayloadDirectory(directory, record)
	return filepath.Join(payload, "answer.json"), err
}

func NativeAnswerDigest(answer map[string]any) (string, error) {
	core := map[string]any{"request_id": answer["request_id"], "cancel": answer["cancel"] == true}
	if answer["decline"] == true {
		core["decline"] = true
	}
	if option, present := answer["option"]; present {
		value, isText := option.(string)
		if !isText {
			body, err := jsondoc.CanonicalJSON(option)
			if err != nil {
				value = fmt.Sprintf("%v", option)
			} else {
				value = string(body)
			}
		}
		if value != "" {
			core["option"] = value
		}
	}
	if value := answer["answers"]; value != nil {
		core["answers"] = value
	}
	return jsondoc.CanonicalDigest(core)
}

var nativeExecutionPatterns = []string{filepath.Join("jobs", "*"), filepath.Join("native", "*", "*")}

// IsNativeExecutionDirectory matches the execution's path relative to its run.
func IsNativeExecutionDirectory(relative string) bool {
	for _, pattern := range nativeExecutionPatterns {
		if matches, _ := filepath.Match(pattern, relative); matches {
			return true
		}
	}
	return false
}

func NativePendingFiles(run string) ([]string, error) {
	files := []string{}
	for _, pattern := range nativeExecutionPatterns {
		found, err := filepath.Glob(filepath.Join(run, pattern, "interaction-pending.json"))
		if err != nil {
			return nil, err
		}
		files = append(files, found...)
	}
	return files, nil
}
