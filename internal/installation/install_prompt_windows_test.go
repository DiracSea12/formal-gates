package installation

import (
	"bufio"
	"formal-gates/internal/testservice"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The actual wrapper invocation must display the native prompt before reading
// the answer. Only this invocation is extracted; no download or installation runs.
func TestPowerShellInstallStreamsPromptAndPropagatesFailure(t *testing.T) {
	source, err := os.ReadFile(filepath.Join(repoRootValidateTest(t), "install.ps1"))
	if err != nil {
		t.Fatal(err)
	}
	script := strings.ReplaceAll(string(source), "\r\n", "\n")
	start := strings.Index(script, "  if ($UpgradeRuns) {\n")
	end := strings.Index(script, "  $stagedLauncher = $false")
	if start < 0 || end <= start {
		t.Fatal("native installer invocation is unavailable")
	}
	invocation := script[start:end]
	parameterEnd := strings.Index(script, "$ErrorActionPreference")
	if parameterEnd < 0 {
		t.Fatal("wrapper parameters are unavailable")
	}
	for _, answer := range []string{"accept", "decline"} {
		t.Run(answer, func(t *testing.T) {
			dir := t.TempDir()
			owner := filepath.Join(dir, "prompt.cmd")
			if err := os.WriteFile(owner, []byte("@echo off\r\necho native-upgrade-output\r\necho native-upgrade-prompt 1>&2\r\nset /p answer=\r\nif \"%answer%\"==\"accept\" exit /b 0\r\nexit /b 7\r\n"), 0600); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "wrapper.ps1")
			// Reuse the wrapper's parameters and exact native invocation in isolation.
			body := script[:parameterEnd] + "$ErrorActionPreference = 'Stop'\nif (-not $UpgradeRuns) { throw 'upgrade request was not bound' }\n$installOwner = Join-Path $PSScriptRoot 'prompt.cmd'\n$args = @()\n" + invocation
			if err := os.WriteFile(path, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			command := exec.Command("powershell", "-NoProfile", "-ExecutionPolicy", "Bypass", "-File", path, "-UpgradeRuns")
			command.Dir = dir
			service, input, output, err := testservice.StartPiped(t, command)
			if err != nil {
				t.Fatal(err)
			}
			reader := bufio.NewReader(output)
			var outputSeen, promptSeen bool
			for !outputSeen || !promptSeen {
				line, err := reader.ReadString('\n')
				if err != nil {
					t.Fatal("native output or prompt was missing before input", line, err)
				}
				switch strings.TrimSpace(line) {
				case "native-upgrade-output":
					outputSeen = true
				case "native-upgrade-prompt":
					promptSeen = true
				}
			}
			if _, err := io.WriteString(input, answer+"\r\n"); err != nil {
				t.Fatal(err)
			}
			_ = input.Close()
			remaining, readErr := io.ReadAll(reader)
			if readErr != nil {
				t.Fatal(readErr)
			}
			err = service.Join()
			if answer == "accept" {
				if err != nil {
					t.Fatal(err, string(remaining))
				}
			} else if err == nil || !strings.Contains(string(remaining), "formal-gates install failed with exit code 7") {
				t.Fatal("native failure was not propagated", err, string(remaining))
			}
		})
	}
}
