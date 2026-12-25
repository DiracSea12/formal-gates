package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/settings"
)

func TestConversationStartUsesRecordedConfigurationWhenOmitted(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	startAdmittedEngineRun(t, root)
	position := hostPermissionProject(t, root)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := settings.UseConfiguration(root, home, "project", settings.DefaultConfigurationName, nil); err != nil {
		t.Fatal(err)
	}
	result := confirmationCall(t, "select_intake", map[string]any{"root": root, "intake": position}, false, "cancel", nil)
	runID := startedToolRunID(t, result)
	if text := replyText(t, result); !strings.Contains(text, "配置：仅评审") || strings.Contains(text, "清理收尾") {
		t.Fatal("the start reply must name the run and its configuration without the nodes it has not reached", text)
	}
	var request app.StartRequest
	if err := readJSONFileInto(filepath.Join(root, app.EngineNamespace, runID, "request.json"), &request); err != nil || request.IntakeSelection == nil || request.IntakeSelection.Configuration != "仅评审" {
		t.Fatal("startup did not consume the intake's original configuration", request.IntakeSelection, err)
	}
}

// A project under SVN goes from the precheck to its run without naming its
// version control.
func TestSVNProjectStartsFromItsIntake(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	base := t.TempDir()
	repository, root := filepath.Join(base, "repository"), filepath.Join(base, "working")
	svn := func(command string, args ...string) {
		t.Helper()
		if output, err := exec.Command(command, args...).CombinedOutput(); err != nil {
			t.Fatalf("%s %v: %s %v", command, args, output, err)
		}
	}
	svn("svnadmin", "create", repository)
	svn("svn", "checkout", "file:///"+filepath.ToSlash(repository), root)
	target := installConfirmationHost(t, root, "devin")
	saveReviewOnlyConfiguration(t, root)
	setIntakePanelPreference(t, root, false)
	mustWriteCLI(t, filepath.Join(root, "requirements.md"), cliStructuredRequirement("Start an SVN project."))
	svn("svn", "add", filepath.Join(root, "requirements.md"))
	svn("svn", "propset", "svn:ignore", ".devin\n.formal-gates-resources\nAGENTS.md", root)
	svn("svn", "commit", "-m", "requirement", root)
	svn("svn", "update", root)
	elicitation := 0
	call := func(tool string, arguments map[string]any) string {
		t.Helper()
		result := serveConfirmationCall(t, []string{"--package-root", target}, tool, arguments, false, "accept", nil, &elicitation)
		if result["isError"] != false {
			t.Fatal(tool, result)
		}
		return replyText(t, result)
	}
	intake, position := repliedIntake(t, root, call("precheck_intake", map[string]any{"root": root, "clarificationComplete": true}))
	chooseCLIIntake(t, root, &intake.IntakeCandidate, "仅评审")
	runID := repliedRun(t, call("select_intake", map[string]any{"root": root, "intake": position}))
	var request app.StartRequest
	if err := readJSONFileInto(filepath.Join(root, app.EngineNamespace, runID, "request.json"), &request); err != nil || request.VCS != "svn" || request.BaseSnapshot == "" {
		t.Fatal("the run does not use the SVN working copy", request.VCS, request.BaseSnapshot, err)
	}
}
