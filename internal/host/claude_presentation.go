package host

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"formal-gates/internal/atomicfile"
)

func readClaudeDisplayedMessage(call Call, _, marker string, _ func(string) bool) (string, error) {
	root, err := NativeResponseRoot()
	if err != nil {
		return "", err
	}
	paths, err := filepath.Glob(filepath.Join(root, NativeResponseConnection+"*", call.CallID+"."+strings.Replace(marker, ":", "-", 1)+".json"))
	if err != nil || len(paths) == 0 {
		return "", err
	}
	body, err := atomicfile.ReadFile(paths[0])
	if err != nil {
		return "", err
	}
	if err := os.Remove(paths[0]); err != nil {
		return "", err
	}
	var proof struct{ Session, Marker, RequestID string }
	if err := json.Unmarshal(body, &proof); err != nil {
		return "", err
	}
	if proof.Session != call.Session || proof.Marker != marker {
		return "", nil
	}
	return proof.RequestID, nil
}
