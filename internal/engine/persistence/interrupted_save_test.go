package persistence

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"formal-gates/internal/engine/definition"
)

// saveOne 提交一次内容并返回结果快照。
func saveOne(t *testing.T, store *Store, content map[string]any) *Snapshot {
	t.Helper()
	snap, err := store.Load()
	expected := uint64(0)
	if snap != nil {
		expected = snap.Revision
	}
	if _, err := store.Save(Transaction{
		ExpectedRevision:    expected,
		ExpectedFingerprint: "fp",
		CollectFingerprint:  staticFingerprint("fp"),
		Content:             content,
	}); err != nil {
		t.Fatalf("save: %v", err)
	}
	loaded, err := store.Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	return loaded
}

// An interrupted save leaves either the previous state beside a complete staging
// file or the new state. Replaying the same transaction then commits it once.
func TestInterruptedSaveCommitsOnceWhenReplayed(t *testing.T) {
	for _, tc := range []struct {
		name     string
		baseline bool
		replaced bool
	}{
		{name: "first save, staged and not replaced"},
		{name: "first save, replaced and not returned", replaced: true},
		{name: "later save, staged and not replaced", baseline: true},
		{name: "later save, replaced and not returned", baseline: true, replaced: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newTestStore(t)
			var expected uint64
			if tc.baseline {
				expected = saveOne(t, store, map[string]any{"v": "baseline"}).Revision
			}
			content := []byte(`{"v":"interrupted"}`)
			data, err := definition.CanonicalJSON(newDocument(store.cfg, expected+1, contentDigestOf(content), content))
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(store.dir, ".atomic-1234.tmp")
			if tc.replaced {
				path = store.statePath()
			}
			if err := os.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}

			reopened, err := NewStore(store.dir, testStoreConfig())
			if err != nil {
				t.Fatal(err)
			}
			if err := reopened.RemoveStaged(); err != nil {
				t.Fatal(err)
			}
			replay := Transaction{ExpectedRevision: expected, ExpectedFingerprint: "fp", CollectFingerprint: staticFingerprint("fp"), Content: json.RawMessage(content)}
			_, err = reopened.Save(replay)
			var conflict *RevisionConflictError
			if tc.replaced && !errors.As(err, &conflict) || !tc.replaced && err != nil {
				t.Fatalf("replay = %v", err)
			}
			if _, err := reopened.Save(replay); !errors.As(err, &conflict) {
				t.Fatalf("second replay = %v, want a revision conflict", err)
			}
			snapshot, err := reopened.Load()
			if err != nil || snapshot.Revision != expected+1 || string(snapshot.Content) != string(content) {
				t.Fatalf("state after replay = %+v, %v", snapshot, err)
			}
			assertStateDirExact(t, store.dir, stateFileName, lockFileName)
		})
	}
}

// Without a staging file the run directory stays byte-identical, lock included.
func TestRemoveStagedWritesNothingWithoutResidue(t *testing.T) {
	store := newTestStore(t)
	if err := store.RemoveStaged(); err != nil {
		t.Fatal(err)
	}
	assertStateDirExact(t, store.dir)
}
