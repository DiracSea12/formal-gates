package vcs

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// deliveryMessage has what a delivery writes: titles in the user's language, a
// blank line, a list and the identities that recovery and lookup rely on.
const deliveryMessage = "按行转换文件（共 2 项）\n\n- 去掉重复标签 #1 — “引号”\n\nformal-gates 流程：run-1\n改动前的版本：r1\n通过验证的版本：r2"

// A delivery interrupted after its commit is recognized by its complete
// message, so every version control system has to return it unchanged.
func TestCommitMessageReadsBackUnchanged(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"git", "svn", "p4", "p4 cp936"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var native *Provider
			switch name {
			case "git":
				native = gitMessageFixture(t)
			case "p4 cp936":
				native, _ = p4CharsetFixture(t, "cp936")
			default:
				native, _ = nativeFixture(t, name)
			}
			base := nativeIdentityAt(t, native)
			path := filepath.Join(native.Root(), "message.txt")
			if err := os.WriteFile(path, []byte("changed\n"), 0644); err != nil {
				t.Fatal(err)
			}
			if err := native.Track([]string{"message.txt"}); err != nil {
				t.Fatal(err)
			}
			message := deliveryMessage
			if name != "git" {
				// No local Windows code page holds this character.
				message += " 🙂"
			}
			if err := native.Commit(message, "HEAD"); err != nil {
				t.Fatal(err)
			}
			head := nativeIdentityAt(t, native)
			if actual, err := native.Message(head); err != nil || actual != message {
				t.Fatalf("read back %q, %v", actual, err)
			}
			if name == "git" {
				return
			}
			if observed, found, err := native.ObservedCommit(base, message); err != nil || !found || observed != head {
				t.Fatalf("interrupted delivery is not found again: %q %t %v", observed, found, err)
			}
		})
	}
}

// Both ways of organizing a Git delivery into one commit keep its message.
func TestSquashedCommitMessageReadsBackUnchanged(t *testing.T) {
	t.Parallel()
	for name, records := range map[string][]string{"plain": nil, "beside project records": {"notes.md"}} {
		t.Run(name, func(t *testing.T) {
			native := gitMessageFixture(t)
			if records != nil {
				native = native.WithRecords(records...).WithDeliveryPaths([]string{"message.txt"})
			}
			base := nativeIdentityAt(t, native)
			for _, body := range []string{"first\n", "second\n"} {
				if err := os.WriteFile(filepath.Join(native.Root(), "message.txt"), []byte(body), 0644); err != nil {
					t.Fatal(err)
				}
				if err := native.Track([]string{"message.txt"}); err != nil {
					t.Fatal(err)
				}
				if err := native.Commit("step", "HEAD"); err != nil {
					t.Fatal(err)
				}
			}
			if err := native.SquashToBase(base, deliveryMessage, nativeIdentityAt(t, native)); err != nil {
				t.Fatal(err)
			}
			head := nativeIdentityAt(t, native)
			if message, err := native.Message(head); err != nil || message != deliveryMessage {
				t.Fatalf("read back %q, %v", message, err)
			}
			if count, err := native.CommitCount(base, head); err != nil || count != 1 {
				t.Fatalf("delivery has %d commits: %v", count, err)
			}
		})
	}
}

// gitMessageFixture is a project whose Git shows log text in another encoding,
// as Chinese Windows installations are often configured.
func gitMessageFixture(t *testing.T) *Provider {
	t.Helper()
	root := t.TempDir()
	runner := ExecRunner{}
	for _, args := range [][]string{
		{"init", "-q"},
		{"config", "user.name", "Fixture"},
		{"config", "user.email", "fixture@example.invalid"},
		{"config", "i18n.logOutputEncoding", "gbk"},
		{"commit", "-q", "--allow-empty", "-m", "start"},
	} {
		if _, err := runner.Run(root, "git", args...); err != nil {
			t.Fatal(err)
		}
	}
	return New(root, runner)
}

// A project that signs its commits gets a signed delivery as well.
func TestDeliveryKeepsProjectCommitSigning(t *testing.T) {
	t.Parallel()
	native := gitMessageFixture(t)
	key := filepath.Join(t.TempDir(), "signing")
	run := func(command string, args ...string) string {
		t.Helper()
		out, err := native.runner.Run(native.Root(), command, args...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	run("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", key)
	run("git", "config", "gpg.format", "ssh")
	run("git", "config", "user.signingkey", key)
	run("git", "config", "commit.gpgSign", "true")
	base := nativeIdentityAt(t, native)
	run("git", "commit", "--allow-empty", "-m", "step")
	if err := native.SquashToBase(base, deliveryMessage, "HEAD"); err != nil {
		t.Fatal(err)
	}
	if delivered := run("git", "cat-file", "commit", "HEAD"); !strings.Contains(delivered, "\ngpgsig ") {
		t.Fatalf("delivery is unsigned:\n%s", delivered)
	}
}
