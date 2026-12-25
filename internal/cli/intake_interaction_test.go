package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"formal-gates/internal/app"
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
				preview, err := app.PrepareIntake(root, "requirements.md", "", nil, true)
				if err != nil {
					t.Fatal(err)
				}
				if err := app.IdentifyIntake(&preview.IntakeCandidate); err != nil {
					t.Fatal(err)
				}
				candidate, position, err := app.SaveOriginalPayload(workflowPayloadDirectory(root, "", "intake"), mustJSON(t, preview.IntakeCandidate))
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
					_, err = presentIntakeSelection(t, func(streams IO) (any, error) {
						return callConfirmationTool("select_intake", presentedIntakeArguments(t, raw, streams), streams, confirm, "", "")
					}, IO{Application: testDependencies(), Services: testExecutionServices(), nativeTool: "select_intake"})
				} else {
					args := []string{"--root", root, "--configuration", settings.DefaultConfigurationName}
					if entry == "exact" {
						args = append(args, "--intake-receipt", candidate)
					} else {
						args = append(args, "--intake", strconv.Itoa(position))
					}
					_, err = presentIntakeSelection(t, func(streams IO) (any, error) { return runWorkflowSelect(args, streams) }, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stdin: strings.NewReader("yes\n"), nativeForm: confirm})
				}
				if response == "accept" {
					// The project has no installation to start a run with.
					if entry == "mcp" {
						assertKeptSelection(t, err, "UNREGISTERED_INSTALL", settings.DefaultConfigurationName)
					} else if err != nil {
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
					var selected app.IntakeSelection
					if readErr != nil || json.Unmarshal(body, &selected) != nil || selected.IntakeID != preview.IntakeCandidate.IntakeID || selected.Configuration != settings.DefaultConfigurationName || !strings.EqualFold(filepath.Clean(selected.Candidate), filepath.Clean(candidate)) {
						t.Fatal("accepted interaction lost original identity", string(body), readErr)
					}
				}
				if _, err := os.Stat(filepath.Join(root, app.EngineNamespace)); !os.IsNotExist(err) {
					t.Fatal("selection created workflow run", err)
				}
			})
		}
	}
}

// assertKeptSelection checks a failed start: it names its cause and tells the
// conversation how to continue with the choice the user already made.
func assertKeptSelection(t *testing.T, err error, cause, configuration string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), cause) || !strings.Contains(err.Error(), "选择已保留") || !strings.Contains(err.Error(), "用户已选择配置「"+configuration+"」，这也是启动决定。用 select_intake 启动，intake = ") {
		t.Fatal("the failed start does not say how to continue", err)
	}
}

func TestIntakeSelectionPublicEntryReusesCurrentChoice(t *testing.T) {
	for _, entry := range []string{"mcp", "position", "exact"} {
		t.Run(entry, func(t *testing.T) {
			root, home := t.TempDir(), t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("LOCALAPPDATA", home)
			t.Setenv("XDG_CACHE_HOME", home)
			mustWriteCLI(t, filepath.Join(root, "requirements.md"), cliStructuredRequirement("Reuse the current original choice without asking again."))
			preview, err := app.PrepareIntake(root, "requirements.md", "", nil, true)
			if err != nil {
				t.Fatal(err)
			}
			if err := app.IdentifyIntake(&preview.IntakeCandidate); err != nil {
				t.Fatal(err)
			}
			candidate, position, err := app.SaveOriginalPayload(workflowPayloadDirectory(root, "", "intake"), mustJSON(t, preview.IntakeCandidate))
			if err != nil {
				t.Fatal(err)
			}
			var output bytes.Buffer
			interactions := 0
			confirm := func(value any) error {
				interactions++
				return acceptIntakeForm(value)
			}
			invoke := func(streams IO) (any, error) {
				if entry == "mcp" {
					streams.nativeTool = "select_intake"
					raw := mustJSON(t, map[string]any{"root": root, "intake": position, "configuration": settings.DefaultConfigurationName})
					return callConfirmationTool("select_intake", presentedIntakeArguments(t, raw, streams), streams, confirm, "", "")
				}
				args := []string{"--root", root, "--configuration", settings.DefaultConfigurationName}
				if entry == "exact" {
					args = append(args, "--intake-receipt", candidate)
				} else {
					args = append(args, "--intake", strconv.Itoa(position))
				}
				streams.nativeForm = confirm
				return runWorkflowSelect(args, streams)
			}
			streams := IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &output}
			if _, err := presentIntakeSelection(t, func(streams IO) (any, error) {
				streams.nativeForm = confirm
				return runWorkflowSelect([]string{"--root", root, "--intake-receipt", candidate, "--configuration", settings.DefaultConfigurationName}, streams)
			}, streams); err != nil {
				t.Fatal(err)
			}
			original, err := app.CheckIntakeSelection(root, candidate, settings.DefaultConfigurationName, home)
			if err != nil {
				t.Fatal(err)
			}
			// An exact repeated entry needs neither another presentation nor a form.
			result, err := invoke(streams)
			if entry == "mcp" {
				assertKeptSelection(t, err, "UNREGISTERED_INSTALL", settings.DefaultConfigurationName)
			} else if err != nil {
				t.Fatal(err)
			}
			if interactions != 1 {
				t.Fatal("original choice required another interaction", interactions, result, err)
			}
			if view, ok := result.(map[string]any); ok && view["boundary"] == "HOST_FEEDBACK" {
				t.Fatal("original choice requested another presentation", result)
			}
			current, err := app.CheckIntakeSelection(root, candidate, settings.DefaultConfigurationName, home)
			if err != nil || current != original {
				t.Fatal("repeated entry changed the original choice", current, err)
			}
		})
	}
}
