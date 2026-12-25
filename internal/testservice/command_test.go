package testservice

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func TestServiceProcess(t *testing.T) {
	if os.Getenv("FORMAL_GATES_SERVICE_PROCESS") != "1" {
		return
	}
	if os.Getenv("FORMAL_GATES_SERVICE_ECHO") == "1" {
		if _, err := io.Copy(os.Stdout, os.Stdin); err != nil {
			t.Fatal(err)
		}
		return
	}
	if directory := os.Getenv("FORMAL_GATES_SERVICE_TREE"); directory != "" {
		child := serviceCommand()
		child.Env = append(child.Env, "FORMAL_GATES_SERVICE_TREE=")
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(directory, "pid"), []byte(strconv.Itoa(child.Process.Pid)), 0600); err != nil {
			t.Fatal(err)
		}
		for {
			if _, err := os.Stat(filepath.Join(directory, "release")); err == nil {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	for {
		time.Sleep(time.Second)
	}
}

func serviceCommand() *exec.Cmd {
	cmd := exec.Command(os.Args[0], "-test.run=^TestServiceProcess$")
	cmd.Env = append(os.Environ(), "FORMAL_GATES_SERVICE_PROCESS=1")
	return cmd
}

func TestServiceLifetime(t *testing.T) {
	CheckLifetime(t, func(t *testing.T) *os.Process {
		service, err := Start(serviceCommand())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = service.Stop() })
		return service.Process
	})
}

func TestCommandDeadlineReapsProcess(t *testing.T) {
	cmd := serviceCommand()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := CombinedOutput(t, ctx, cmd); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("deadline error: %v", err)
	}
	if cmd.ProcessState == nil {
		t.Fatal("command was not reaped")
	}
}

func TestCommandReleasesDirectoryBeforeFixtureCleanup(t *testing.T) {
	directory := t.TempDir()
	t.Run("owner", func(t *testing.T) {
		cmd := exec.Command(os.Args[0], "-test.run=^TestServiceProcess$")
		cmd.Dir = directory
		if _, err := CombinedOutput(t, context.Background(), cmd); err != nil {
			t.Fatal(err)
		}
	})
	if err := os.RemoveAll(directory); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Clean(directory)); !os.IsNotExist(err) {
		t.Fatalf("fixture directory remains: %v", err)
	}
}

func TestServiceJoinsDescendants(t *testing.T) {
	for _, exit := range []string{"normal", "stop"} {
		t.Run(exit, func(t *testing.T) {
			directory := t.TempDir()
			cmd := serviceCommand()
			cmd.Env = append(cmd.Env, "FORMAL_GATES_SERVICE_TREE="+directory)
			service, err := Start(cmd)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = service.Stop() })
			var pid int
			deadline := time.Now().Add(5 * time.Second)
			for pid == 0 {
				if time.Now().After(deadline) {
					t.Fatal("descendant was not published")
				}
				body, _ := os.ReadFile(filepath.Join(directory, "pid"))
				pid, _ = strconv.Atoi(string(body))
				time.Sleep(10 * time.Millisecond)
			}
			exited := observeProcess(t, uint32(pid))
			if exit == "normal" {
				if err := os.WriteFile(filepath.Join(directory, "release"), nil, 0600); err != nil {
					t.Fatal(err)
				}
				if err := service.Join(); err != nil {
					t.Fatal(err)
				}
			} else {
				_ = service.Stop()
			}
			if !exited() {
				t.Fatal("descendant survived service settlement")
			}
		})
	}
}

func TestServicePreservesInputPipe(t *testing.T) {
	cmd := serviceCommand()
	cmd.Env = append(cmd.Env, "FORMAL_GATES_SERVICE_ECHO=1")
	service, input, output, err := StartPiped(t, cmd)
	if err != nil {
		t.Fatal(err)
	}
	expected := "original protocol input\n"
	if _, err := io.WriteString(input, expected); err != nil {
		t.Fatal(err)
	}
	if err := input.Close(); err != nil {
		t.Fatal(err)
	}
	if err := service.Join(); err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(output)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != expected+"PASS\n" {
		t.Fatalf("input changed: %q", body)
	}
}
