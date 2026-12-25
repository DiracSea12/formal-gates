package testservice

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Retain the actual server handle before the fixture's owner ends, including
// exits that cannot run testing cleanup callbacks.
func CheckLifetime(t *testing.T, fixture func(*testing.T) *os.Process) {
	t.Helper()
	if mode := os.Getenv("FORMAL_GATES_SERVICE_LIFETIME_MODE"); mode != "" {
		process := fixture(t)
		directory := os.Getenv("FORMAL_GATES_SERVICE_LIFETIME_DIRECTORY")
		if err := os.WriteFile(filepath.Join(directory, "pid"), []byte(strconv.Itoa(process.Pid)), 0600); err != nil {
			t.Fatal(err)
		}
		for {
			if _, err := os.Stat(filepath.Join(directory, "release")); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		switch mode {
		case "fatal":
			t.Fatal("fixture owner fatal")
		case "panic":
			panic("fixture owner panic")
		}
		return
	}
	for _, mode := range []string{"normal", "fatal", "panic", "terminated-owner"} {
		t.Run(mode, func(t *testing.T) {
			directory := t.TempDir()
			executable, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			log, err := os.Create(filepath.Join(directory, "owner.log"))
			if err != nil {
				t.Fatal(err)
			}
			defer log.Close()
			owner := exec.Command(executable, "-test.run=^"+t.Name()+"$", "-test.v")
			owner.Env = append(os.Environ(), "FORMAL_GATES_SERVICE_LIFETIME_MODE="+mode, "FORMAL_GATES_SERVICE_LIFETIME_DIRECTORY="+directory)
			owner.Stdout, owner.Stderr = log, log
			if err := owner.Start(); err != nil {
				t.Fatal(err)
			}
			defer owner.Process.Kill()
			done := make(chan error, 1)
			go func() { done <- owner.Wait() }()
			var pid uint64
			for pid == 0 {
				select {
				case err := <-done:
					body, _ := os.ReadFile(log.Name())
					t.Fatalf("fixture owner exited before server publication: %v\n%s", err, body)
				default:
				}
				body, err := os.ReadFile(filepath.Join(directory, "pid"))
				if err == nil && len(body) != 0 {
					pid, err = strconv.ParseUint(strings.TrimSpace(string(body)), 10, 32)
					if err != nil {
						t.Fatal(err)
					}
				}
				time.Sleep(10 * time.Millisecond)
			}
			exited := observeProcess(t, uint32(pid))
			if mode == "terminated-owner" {
				if err := owner.Process.Kill(); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(filepath.Join(directory, "release"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			exitErr := <-done
			if (exitErr == nil) != (mode == "normal") {
				t.Fatalf("unexpected fixture owner exit: %v", exitErr)
			}
			if mode == "fatal" || mode == "panic" {
				body, err := os.ReadFile(log.Name())
				if err != nil || !strings.Contains(string(body), "fixture owner "+mode) {
					t.Fatalf("fixture owner did not reach %s: %v\n%s", mode, err, body)
				}
			}
			if !exited() {
				t.Fatalf("private service pid=%d survived its owner", pid)
			}

			t.Logf("private service pid=%d mode=%s exited", pid, mode)
		})
	}
}
