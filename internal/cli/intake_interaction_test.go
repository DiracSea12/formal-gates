package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"formal-gates/internal/engine/facade"
	"formal-gates/internal/harness"
	"formal-gates/internal/settings"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestIntakeSelectionPublicEntryRequiresUserInteraction(t *testing.T) {
	for _, entry := range []string{"mcp", "position", "exact"} {
		for _, response := range []string{"unavailable", "permission-only", "decline", "cancel", "disconnected", "accept"} {
			t.Run(entry+"/"+response, func(t *testing.T) {
				root, home := t.TempDir(), t.TempDir()
				t.Setenv("HOME", home)
				t.Setenv("USERPROFILE", home)
				mustWriteCLI(t, filepath.Join(root, "requirements.md"), cliStructuredRequirement("A current user interaction selects this configuration."))
				preview, err := facade.PrepareIntake(root, "requirements.md", "", nil, true)
				if err != nil {
					t.Fatal(err)
				}
				if err := facade.IdentifyIntake(&preview.IntakeCandidate); err != nil {
					t.Fatal(err)
				}
				candidate, position, err := facade.SaveOriginalPayload(workflowPayloadDirectory(root, "", "intake"), mustJSON(t, preview.IntakeCandidate))
				if err != nil {
					t.Fatal(err)
				}
				var out bytes.Buffer
				var confirm func(any) error
				if response != "unavailable" {
					confirm = func(value any) error {
						form, ok := value.(*harness.Form)
						if !ok {
							return fmt.Errorf("selection used ordinary permission approval: %T", value)
						}
						if !strings.Contains(form.Message, settings.DefaultConfigurationName) {
							return fmt.Errorf("selection lost proposed configuration")
						}
						switch response {
						case "permission-only":
							return nil
						case "decline", "cancel":
							form.Action = response
						case "disconnected":
							return fmt.Errorf("host disconnected")
						case "accept":
							return acceptIntakeForm(form)
						}
						return nil
					}
				}
				if entry == "mcp" {
					raw, _ := json.Marshal(map[string]any{"root": root, "intake": position, "configuration": settings.DefaultConfigurationName})
					_, err = callConfirmationTool("select_intake", raw, IO{}, confirm, "", "")
				} else {
					args := []string{"--root", root, "--configuration", settings.DefaultConfigurationName}
					if entry == "exact" {
						args = append(args, "--intake-receipt", candidate)
					} else {
						args = append(args, "--intake", strconv.Itoa(position))
					}
					_, err = runWorkflowSelect(args, IO{Stdout: &out, Stdin: strings.NewReader("yes\n"), nativeForm: confirm})
				}
				if response == "accept" {
					if err != nil {
						t.Fatal(err)
					}
				} else if err == nil {
					t.Fatal("configuration name or incomplete host interaction minted selection")
				}
				path := filepath.Join(root, ".gates", "tmp", "intake-selection", preview.IntakeCandidate.IntakeID)
				body, readErr := os.ReadFile(path)
				if response != "accept" {
					if !os.IsNotExist(readErr) {
						t.Fatal("rejected interaction persisted a choice", string(body), readErr)
					}
				} else {
					var selected facade.IntakeSelection
					if readErr != nil || json.Unmarshal(body, &selected) != nil || selected.IntakeID != preview.IntakeCandidate.IntakeID || selected.Configuration != settings.DefaultConfigurationName || !strings.EqualFold(filepath.Clean(selected.Candidate), filepath.Clean(candidate)) {
						t.Fatal("accepted interaction lost original identity", string(body), readErr)
					}
				}
				if _, err := os.Stat(filepath.Join(root, facade.EngineNamespace)); !os.IsNotExist(err) {
					t.Fatal("selection created workflow run", err)
				}
			})
		}
	}
}
