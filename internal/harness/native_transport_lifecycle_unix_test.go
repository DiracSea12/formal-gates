//go:build !windows

package harness

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"formal-gates/internal/processowner"

	proofcodec "formal-gates/internal/harness/proof"
)

func TestSupervisedTransportCleanup(t *testing.T) {
	for _, mode := range []string{"complete", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			executable, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			request := map[string]any{
				"kind":   "native",
				"engine": map[string]any{},
				"argv":   []string{executable, "-test.run=^TestNativeTransportCleanup$"},
				"cwd":    root,
				"environment": map[string]any{
					"OWNED_HELPER_ROLE":      "transport-supervised",
					"TRANSPORT_CLEANUP_ROOT": root,
					"TRANSPORT_CLEANUP_MODE": mode,
				},
			}
			writeRequest(t, root, request)
			command := exec.Command(supervisorBinary(t), "harness", "supervise", root)
			owner, err := processowner.StartOwnedProcess(command)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_ = owner.Stop()
				body, _ := os.ReadFile(filepath.Join(root, "pids"))
				var pids []int
				_ = json.Unmarshal(body, &pids)
				for _, pid := range pids {
					if process, err := os.FindProcess(pid); err == nil {
						_ = process.Kill()
					}
				}
			})
			waitTransportFile(t, filepath.Join(root, "pids"))
			if mode == "cancel" {
				digest, err := proofcodec.CanonicalDigest(request)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := proofcodec.ObserveSupervisor(root, digest, true); err != nil {
					t.Fatal(err)
				}
			}
			select {
			case <-owner.Done():
			case <-time.After(30 * time.Second):
				t.Fatal("supervisor did not finish")
			}
			if err := owner.Join(); err != nil {
				t.Fatal(err)
			}
			receipt := readReceipt(t, root)
			want := float64(0)
			if mode == "cancel" {
				want = 130
			}
			if receipt["exit_code"] != want {
				t.Fatal("supervisor completion", receipt, string(readBytes(t, filepath.Join(root, "stderr.log"))))
			}
			for _, pid := range transportFixturePIDs(t, root) {
				assertPeerDead(t, pid)
			}
			if err := os.RemoveAll(filepath.Join(root, "job")); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(root, "job")); !os.IsNotExist(err) {
				t.Fatal("fixture directory remains", err)
			}
		})
	}
}
