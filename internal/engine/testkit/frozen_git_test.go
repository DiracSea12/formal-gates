package testkit

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/vcs"
)

func TestFrozenGitTreeEntriesFollowSnapshotContentAndSquash(t *testing.T) {
	repo := NewFrozenGitRepo()
	root := t.TempDir()
	provider := vcs.New(root, repo)
	first := repo.Advance()
	candidate := repo.CommitDetached()
	baseObject := "abcdef0123456789abcdef0123456789abcdef0123"
	firstObject, candidateObject := fmt.Sprintf("%040x", 1000001), fmt.Sprintf("%040x", 1000002)
	check := func(identity, object string) {
		t.Helper()
		want := "100644 blob " + object
		entries, err := provider.TreeEntries(identity)
		if err != nil || !reflect.DeepEqual(entries, map[string]string{"app.go": want}) {
			t.Fatal("snapshot tree did not retain its original object", identity, entries, err)
		}
		raw, err := repo.RunRaw(root, "git", nil, "ls-tree", "-r", "-z", identity)
		if err != nil || string(raw) != want+"\tapp.go\x00" {
			t.Fatal("tree response differs from the original NUL-delimited Git protocol", identity, string(raw), err)
		}
	}
	check(FrozenSnapshot, baseObject)
	check(first, firstObject)
	check(candidate, candidateObject)
	check("HEAD", firstObject)
	check(repo.trees[candidate], candidateObject)
	if head, err := repo.Run(root, "git", "rev-parse", "HEAD"); err != nil || head != first {
		t.Fatal("detached tree reads changed the target HEAD", head, err)
	}
	if diff, err := repo.Run(root, "git", "diff", "--raw", "--no-abbrev", "--no-renames", "-z", FrozenSnapshot, candidate, "--"); err != nil || diff != ":100644 100644 "+baseObject+" "+candidateObject+" M\x00app.go\x00" {
		t.Fatal("tree entries disagree with the existing diff object facts", diff, err)
	}
	for _, args := range [][]string{{"merge", "--ff-only", candidate}, {"reset", "--soft", FrozenSnapshot}, {"commit", "-m", "retain candidate contents"}} {
		if _, err := repo.Run(root, "git", args...); err != nil {
			t.Fatal(err)
		}
	}
	squashed, err := repo.Run(root, "git", "rev-parse", "HEAD")
	if err != nil || squashed == candidate || squashed == first {
		t.Fatal("squash did not produce a distinct commit identity", squashed, err)
	}
	check(squashed, candidateObject)
	check(candidate, candidateObject)
	check(FrozenSnapshot, baseObject)
	if _, err := provider.TreeEntries("missing"); err == nil || !strings.Contains(err.Error(), "frozen git fixture: unknown tree identity missing") {
		t.Fatal("unknown tree identity did not retain its refusal", err)
	}
	if _, err := repo.RunRaw(root, "git", nil, "ls-tree", "-z", "-r", FrozenSnapshot); err == nil || !strings.Contains(err.Error(), "frozen git fixture: unexpected command") {
		t.Fatal("fixture accepted another argv shape", err)
	}
}
