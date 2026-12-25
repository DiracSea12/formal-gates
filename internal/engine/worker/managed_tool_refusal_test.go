package worker

import (
	"os"
	"path/filepath"
	"testing"
)

// Only a real worker operation logged after the latest refusal supersedes it;
// earlier records, semantic submissions and other tool calls do not.
func TestManagedToolRefusalCountsOnlyLaterWorkerOperations(t *testing.T) {
	directory := t.TempDir()
	appendCall := func(record string) {
		t.Helper()
		file, err := os.OpenFile(filepath.Join(directory, ToolCallsFile), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		if _, err := file.WriteString(record + "\n"); err != nil {
			t.Fatal(err)
		}
	}
	refused := func() bool {
		t.Helper()
		refused, err := ManagedToolJustRefused(directory)
		if err != nil {
			t.Fatal(err)
		}
		return refused
	}
	if refused() {
		t.Fatal("an execution without a refusal reported one")
	}
	appendCall(`{"request":{"method":"workflow/worker","params":{"operation":"workspace"}},"result":{"isError":false}}`)
	if err := RecordManagedToolRefusal(directory); err != nil {
		t.Fatal(err)
	}
	if !refused() {
		t.Fatal("a worker operation logged before the refusal superseded it")
	}
	appendCall(`{"request":{"method":"workflow/worker","params":{"operation":"submit"}},"result":{"isError":true}}`)
	appendCall(`{"request":{"method":"tools/call","params":{"name":"workspace","operation":"context"}},"result":{"isError":false}}`)
	if !refused() {
		t.Fatal("a submission or another tool call superseded the refusal")
	}
	appendCall(`{"request":{"method":"workflow/worker","params":{"operation":"workspace"}},"result":{"isError":false}}`)
	if refused() {
		t.Fatal("a later worker operation did not supersede the refusal")
	}
}
