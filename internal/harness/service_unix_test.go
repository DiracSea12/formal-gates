//go:build !windows

package harness

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/testservice"
)

func TestCanaryP4ServiceLifetime(t *testing.T) {
	testservice.CheckLifetime(t, func(t *testing.T) *os.Process {
		root := t.TempDir()
		c := &engineCanary{t: t, home: filepath.Join(root, "home"), project: filepath.Join(root, "project"), jobs: filepath.Join(root, "jobs")}
		for _, path := range []string{c.home, c.project, c.jobs} {
			if err := os.MkdirAll(path, 0700); err != nil {
				t.Fatal(err)
			}
		}
		c.vcs = vcs.NewNative(c.project, "p4", nil)
		c.initFixtureRepository()
		body, err := os.ReadFile(filepath.Join(c.jobs, "p4d-bootstrap.json"))
		if err != nil {
			t.Fatal(err)
		}
		var bootstrap struct {
			PID int `json:"pid"`
		}
		if err := json.Unmarshal(body, &bootstrap); err != nil {
			t.Fatal(err)
		}
		process, err := os.FindProcess(bootstrap.PID)
		if err != nil {
			t.Fatal(err)
		}
		return process
	})
}
