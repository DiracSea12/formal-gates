//go:build !windows

package harness

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// A supervised task's login command ends with the task's process group.
func TestNativeLoginCommandRunsInItsTasksProcessGroup(t *testing.T) {
	for _, supervised := range []bool{true, false} {
		t.Setenv(supervisedProcessGroupEnv, strconv.FormatBool(supervised))
		directory := t.TempDir()
		command := nativeLoginCommand{argv: []string{"/bin/sh", "-c", "ps -o pgid= -p $$ > group"}, directory: directory, failure: "login failed"}
		if err := command.run(t.Context(), ""); err != nil {
			t.Fatal(err)
		}
		body, err := os.ReadFile(filepath.Join(directory, "group"))
		if err != nil {
			t.Fatal(err)
		}
		group, err := strconv.Atoi(strings.TrimSpace(string(body)))
		if err != nil {
			t.Fatal(err)
		}
		if shared := group == syscall.Getpgrp(); shared != supervised {
			t.Fatalf("supervised = %v, shares the task's group = %v", supervised, shared)
		}
	}
}

func TestNativeLoginSucceedsWhenItsCommandLeavesAProgramBehind(t *testing.T) {
	t.Parallel()
	command := nativeLoginCommand{argv: []string{"/bin/sh", "-c", "sleep 60 & exit 0"}, directory: t.TempDir(), printsPage: true, failure: "login failed"}
	if err := command.run(t.Context(), ""); err != nil {
		t.Fatal(err)
	}
}
