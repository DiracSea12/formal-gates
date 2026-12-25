package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

// selectedProject is an installed project whose user has selected 仅评审 for
// its intake and has another saved configuration to change to.
type selectedProject struct {
	root, target string
	position     int
	run          app.Run
	streams      IO
}

const otherConfiguration = "另一套"

func newSelectedProject(t *testing.T) selectedProject {
	t.Helper()
	root := t.TempDir()
	project := selectedProject{root: root, target: installConfirmationHost(t, root, host.Codex)}
	configureStartHomes(t, root, t.TempDir(), "")
	project.position = hostPermissionProject(t, root)
	project.save(t, otherConfiguration, false)
	project.streams = testIO()
	project.streams.nativeCall, project.run = projectConfirmationFixture(t, root)
	project.streams.nativeTool = "select_intake"
	return project
}

// save stores a review-only configuration that differs from 仅评审.
func (project selectedProject) save(t *testing.T, name string, replace bool) {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	effective, err := app.StartConfiguration(project.root, "仅评审")
	if err != nil {
		t.Fatal(err)
	}
	configuration := effective.Configuration
	configuration.RoundLimits = map[string]int{"product-review": 7}
	if _, err := settings.WriteConfiguration(project.root, home, "project", name, configuration, replace, nil); err != nil {
		t.Fatal(err)
	}
}

// call shows the selection body the way a conversation does and answers the
// form with action. The body is "" when the user was not asked.
func (project selectedProject) call(t *testing.T, configuration, action string) (reply, body string, err error) {
	t.Helper()
	arguments := map[string]any{"root": project.root, "intake": project.position}
	if configuration != "" {
		arguments["configuration"] = configuration
	}
	invoke := func(confirm func(any) error) (string, error) {
		value, err := callConfirmationTool("select_intake", mustJSON(t, arguments), project.streams, confirm, project.root, project.target)
		if err != nil {
			return "", err
		}
		return value.(harness.MCPToolResult).Text, nil
	}
	reply, err = invoke(noStartConfirmation(t))
	if err != nil || quotedText(reply) == "" {
		return reply, "", err
	}
	body = quotedText(reply)
	recordConfirmationProof(t, project.run, *project.streams.nativeCall, "select_intake", reply)
	reply, err = invoke(func(value any) error {
		form := value.(*harness.Form)
		form.Action, form.Content = action, json.RawMessage(`{}`)
		return nil
	})
	return reply, body, err
}

func (project selectedProject) assertNoRun(t *testing.T) {
	t.Helper()
	if runs, _, err := app.RunIDs(project.root, false); err != nil || len(runs) != 0 {
		t.Fatal("a run was created", runs, err)
	}
}

func (project selectedProject) assertStarted(t *testing.T, reply, configuration string) {
	t.Helper()
	var request app.StartRequest
	if err := readJSONFileInto(filepath.Join(project.root, app.EngineNamespace, repliedRun(t, reply), "request.json"), &request); err != nil || request.IntakeSelection == nil || request.IntakeSelection.Configuration != configuration {
		t.Fatal("the run did not start with the selected configuration", request.IntakeSelection, err)
	}
}

func TestAnotherProposalAsksBeforeReplacingTheChoice(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, action := range []string{"cancel", "accept"} {
		t.Run(action, func(t *testing.T) {
			project := newSelectedProject(t)
			reply, body, err := project.call(t, otherConfiguration, action)
			if !strings.Contains(body, "仅评审") || !strings.Contains(body, otherConfiguration) {
				t.Fatal("the question does not name both configurations", body)
			}
			if action == "accept" {
				if err != nil {
					t.Fatal(err)
				}
				project.assertStarted(t, reply, otherConfiguration)
				return
			}
			if err == nil || !strings.Contains(err.Error(), "用户已选择配置「仅评审」") {
				t.Fatal("a cancelled change does not say that the choice stands", err)
			}
			project.assertNoRun(t)
			reply, body, err = project.call(t, "", "decline")
			if err != nil || body != "" {
				t.Fatal("the standing choice was asked for again", body, err)
			}
			project.assertStarted(t, reply, "仅评审")
		})
	}
}

func TestChangedConfigurationIsSelectedAgainBeforeTheStart(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	project := newSelectedProject(t)
	project.save(t, "仅评审", true)
	reply, body, err := project.call(t, "", "accept")
	if err != nil || body == "" {
		t.Fatal("a changed configuration started without its user", body, err)
	}
	project.assertStarted(t, reply, "仅评审")
}

func TestChangedMaterialsRequireAnotherPrecheck(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	project := newSelectedProject(t)
	mustWriteCLI(t, filepath.Join(project.root, "requirements.md"), cliStructuredRequirement("Another requirement."))
	_, body, err := project.call(t, "", "accept")
	if err == nil || body != "" || !strings.Contains(err.Error(), "重新预检") || strings.Contains(err.Error(), "选择已保留") {
		t.Fatal("changed materials do not ask for another precheck", body, err)
	}
	project.assertNoRun(t)
}
