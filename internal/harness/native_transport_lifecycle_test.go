package harness

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	proofcodec "formal-gates/internal/harness/proof"
)

// The fixture uses the production transport and fails inside a subprocess so
// the parent can verify cleanup after both successful and failed tests.
func TestNativeTransportCleanup(t *testing.T) {
	root := os.Getenv("TRANSPORT_CLEANUP_ROOT")
	switch os.Getenv("OWNED_HELPER_ROLE") {
	case "transport-peer":
		if os.Getenv(supervisedProcessGroupEnv) != "" {
			t.Fatal("supervisor ownership leaked into the native host environment")
		}
		executable, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		child := exec.Command(executable, "-test.run=^TestNativeTransportCleanup$")
		child.Env = append(os.Environ(), "OWNED_HELPER_ROLE=transport-grandchild")
		child.Stdout, child.Stderr = os.Stdout, os.Stderr
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		waitTransportFile(t, filepath.Join(root, "ready"))
		body, _ := json.Marshal([]int{os.Getpid(), child.Process.Pid})
		if err := os.WriteFile(filepath.Join(root, "pids"), body, 0600); err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, os.Stdin)
		os.Exit(0)
	case "transport-grandchild":
		file, err := os.Create(filepath.Join(root, "job", "held"))
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		if err := os.WriteFile(filepath.Join(root, "ready"), []byte("ready"), 0600); err != nil {
			t.Fatal(err)
		}
		for {
			time.Sleep(time.Hour)
		}
	case "transport-fixture", "transport-supervised":
		job := filepath.Join(root, "job")
		if err := os.Mkdir(job, 0700); err != nil {
			t.Fatal(err)
		}
		executable, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		client, err := newNativeClientWithEnv(nativeHooks{defaultTimeout: 20 * time.Millisecond}, []string{executable, "-test.run=^TestNativeTransportCleanup$"}, root, job, map[string]string{"OWNED_HELPER_ROLE": "transport-peer"})
		if err != nil {
			t.Fatal(err)
		}
		if os.Getenv("OWNED_HELPER_ROLE") == "transport-supervised" {
			defer client.close()
			waitTransportFile(t, filepath.Join(root, "pids"))
			if runtime.GOOS != "windows" {
				ownerGroup, ownerErr := proofcodec.NativeProcessGroupID(os.Getpid())
				childGroup, childErr := proofcodec.NativeProcessGroupID(client.cmd.Process.Pid)
				if ownerErr != nil || childErr != nil || ownerGroup != childGroup {
					t.Fatalf("native transport escaped its supervisor group: %d %d %v %v", ownerGroup, childGroup, ownerErr, childErr)
				}
			}
			if os.Getenv("TRANSPORT_CLEANUP_MODE") == "cancel" {
				_, _ = client.receive(nil)
				t.Fatal("cancelled transport returned without termination")
			}
			return
		}
		t.Cleanup(func() {
			if err := client.close(); err != nil {
				t.Error(err)
			}
			for _, pid := range transportFixturePIDs(t, root) {
				assertPeerDead(t, pid)
			}
			if err := os.RemoveAll(job); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(job); !os.IsNotExist(err) {
				t.Fatal("fixture directory survived cleanup", err)
			}
			if err := os.WriteFile(filepath.Join(root, "cleaned"), []byte("processes and fixture removed"), 0600); err != nil {
				t.Fatal(err)
			}
		})
		waitTransportFile(t, filepath.Join(root, "pids"))
		switch os.Getenv("TRANSPORT_CLEANUP_MODE") {
		case "failure":
			t.Fatal("intentional fixture failure")
		case "timeout":
			if _, err := client.request("unanswered", map[string]any{}, 20*time.Millisecond); err == nil {
				t.Fatal("fixture request did not time out")
			}
			t.Fatal("intentional request timeout")
		}
		return
	}
	for _, mode := range []string{"pass", "failure", "timeout"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			executable, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				body, _ := os.ReadFile(filepath.Join(root, "pids"))
				var pids []int
				_ = json.Unmarshal(body, &pids)
				for _, pid := range pids {
					if process, err := os.FindProcess(pid); err == nil {
						_ = process.Kill()
					}
				}
			})
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			command := exec.CommandContext(ctx, executable, "-test.run=^TestNativeTransportCleanup$")
			command.Env = append(os.Environ(), "OWNED_HELPER_ROLE=transport-fixture", "TRANSPORT_CLEANUP_ROOT="+root, "TRANSPORT_CLEANUP_MODE="+mode)
			body, err := command.CombinedOutput()
			if ctx.Err() != nil || (mode == "pass") != (err == nil) {
				t.Fatalf("fixture outcome: %v %v\n%s", err, ctx.Err(), body)
			}
			if _, err := os.Stat(filepath.Join(root, "cleaned")); err != nil {
				t.Fatalf("fixture did not finish cleanup: %v\n%s", err, body)
			}
			if _, err := os.Stat(filepath.Join(root, "job")); !os.IsNotExist(err) {
				t.Fatal("fixture directory remains", err)
			}
			for _, pid := range transportFixturePIDs(t, root) {
				assertPeerDead(t, pid)
			}
		})
	}
}

func waitTransportFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("fixture did not publish", path)
}

func transportFixturePIDs(t *testing.T, root string) []int {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(root, "pids"))
	if err != nil {
		t.Fatal(err)
	}
	var pids []int
	if err := json.Unmarshal(body, &pids); err != nil || len(pids) != 2 || pids[0] <= 0 || pids[1] <= 0 {
		t.Fatalf("invalid fixture process identities: %s %v", body, err)
	}
	return pids
}
