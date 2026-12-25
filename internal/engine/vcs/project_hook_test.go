package vcs

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// A project's hooks add its own marks to the messages of the user's commits.
// The program's commits keep the message by which it recognizes them.
func TestProjectHooksLeaveProgramCommitsRecognizable(t *testing.T) {
	t.Parallel()
	for name, records := range map[string][]string{"plain": nil, "beside project records": {"notes.md"}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			native := gitMessageFixture(t)
			writeCommitHooks(t, native.Root())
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
				if message, err := native.Message("HEAD"); err != nil || message != "step" {
					t.Errorf("step message = %q, %v", message, err)
				}
			}
			start, err := native.ObservePromotion()
			if err != nil {
				t.Fatal(err)
			}
			plan := PromotionPlan{Source: start.Head, SourceDigest: start.Tree, TargetBase: base, TargetStart: start, Message: deliveryMessage}
			lost := errors.New("the response to a completed write is lost")
			_, err = native.AdvancePromotion(plan, start, func() error { return nil }, func(write func() error) error {
				return errors.Join(write(), lost)
			})
			if !errors.Is(err, lost) {
				t.Fatalf("delivery was not interrupted: %v", err)
			}

			resumed, err := native.PromotionPrefix(plan)
			if err != nil {
				t.Fatalf("interrupted delivery is not recognized: %v", err)
			}
			final, err := native.AdvancePromotion(plan, resumed, func() error { return nil }, func(write func() error) error { return write() })
			if err != nil {
				t.Fatalf("interrupted delivery does not complete: %v", err)
			}
			if message, err := native.Message(final.Head); err != nil || message != deliveryMessage || final.Head != resumed.Head {
				t.Fatalf("delivery %s (resumed at %s) message = %q, %v", final.Head, resumed.Head, message, err)
			}
		})
	}
}

// writeCommitHooks installs hooks that prefix a task number and append an
// identifier, as issue trackers and review servers ask projects to.
func writeCommitHooks(t *testing.T, root string) {
	t.Helper()
	for name, script := range map[string]string{
		"prepare-commit-msg": "#!/bin/sh\nprintf '[TASK-7] %s\\n' \"$(cat \"$1\")\" > \"$1\"\n",
		"commit-msg":         "#!/bin/sh\nprintf '\\nChange-Id: I0123456789\\n' >> \"$1\"\n",
	} {
		if err := os.WriteFile(filepath.Join(root, ".git", "hooks", name), []byte(script), 0755); err != nil {
			t.Fatal(err)
		}
	}
}
