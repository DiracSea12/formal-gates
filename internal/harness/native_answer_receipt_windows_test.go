package harness

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"

	"formal-gates/internal/jsondoc"
)

// Hold the same read handle used by atomicfile.ReadFile across publication.
func openNativeEvidenceReader(t *testing.T, path string) *os.File {
	t.Helper()
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := windows.CreateFile(name, windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		t.Fatal(err)
	}
	file := os.NewFile(uintptr(handle), path)
	t.Cleanup(func() { file.Close() })
	return file
}

func TestAtomicJSONPublicationKeepsOpenReaderSnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "evidence.json")
	if err := writeAtomicJSON(path, map[string]any{"status": "pending"}); err != nil {
		t.Fatal(err)
	}
	reader := openNativeEvidenceReader(t, path)
	if err := writeAtomicJSON(path, map[string]any{"status": "delivered"}); err != nil {
		t.Fatalf("publish while the original evidence is being read: %v", err)
	}
	old, err := io.ReadAll(reader)
	if err != nil || string(old) != "{\"status\":\"pending\"}" {
		t.Fatalf("open reader snapshot = %s, %v", old, err)
	}
	current, err := readJSONFile(path)
	if err != nil || jsondoc.Get(current, "status") != "delivered" {
		t.Fatalf("published evidence = %v, %v", current, err)
	}
}

func TestNativeAnswerReceiptDuringConcurrentRead(t *testing.T) {
	f := newAnswerReceiptFixture(t, "dsh", 41)
	path, candidate := f.prepare(1, 1, 1)
	f.submit(path, candidate)
	reader := openNativeEvidenceReader(t, nativePendingPath(f.job))
	if !f.client.deliverOneAnswer() {
		t.Fatal("original answer was not consumed")
	}
	if got, want := f.sent.String(), "{\"id\":41,\"result\":{\"outcome\":{\"optionId\":\"allow-once\",\"outcome\":\"selected\"}}}\n"; got != want {
		t.Fatalf("original frame = %q, want %q", got, want)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	f.client.invalidatePendings("")
	t.Logf("memory status=%s disk=%v", f.client.holdings[0].status, readAnswerReceiptRecords(t, f.job))
	requireAnswerReceipt(t, candidate, "delivered")
}

func TestNativeAnswerReceiptKeepsOriginalPayloadDuringRead(t *testing.T) {
	f := newAnswerReceiptFixture(t, "dsh", 41, 42)
	firstPath, first := f.prepare(1, 1, 1)
	secondPath, second := f.prepare(2, 2, 1)
	f.submit(firstPath, first)
	if !f.client.deliverOneAnswer() {
		t.Fatal("first original answer was not consumed")
	}
	requireAnswerReceipt(t, first, "delivered")
	reader := openNativeEvidenceReader(t, consumedAnswerPath(t, first))
	f.submit(secondPath, second)
	if !f.client.deliverOneAnswer() {
		t.Fatal("next original answer was not consumed while the prior answer is being read")
	}
	requireAnswerReceipt(t, first, "delivered")
	requireAnswerReceipt(t, second, "delivered")
	body, err := io.ReadAll(reader)
	if err != nil || !bytes.Equal(body, []byte(readTestFile(t, consumedAnswerPath(t, first)))) || !bytes.Contains(body, []byte(`"request_id":"41"`)) {
		t.Fatal("a later answer replaced the first reader's original payload", string(body), err)
	}
	if f.client.deliverOneAnswer() {
		t.Fatal("original answer was consumed more than once")
	}
	want := "{\"id\":41,\"result\":{\"outcome\":{\"optionId\":\"allow-once\",\"outcome\":\"selected\"}}}\n{\"id\":42,\"result\":{\"outcome\":{\"optionId\":\"reject-once\",\"outcome\":\"selected\"}}}\n"
	if f.sent.String() != want {
		t.Fatalf("original frames = %q, want %q", f.sent.String(), want)
	}
}
