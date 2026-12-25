package app

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/plan"
	commandfixture "formal-gates/internal/engine/testkit/command"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/prompts"
	"formal-gates/internal/requirement"
)

func TestFailedDevelopmentBuildCarriesOriginalDiagnosticsToContinuation(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	const command = "go build app.go"
	build := plan.DevelopmentCheck{ID: "build", Purpose: plan.CheckFullBuild, Command: command}
	f, state, base := developmentCheckFixture(t, build,
		plan.DevelopmentCheck{ID: "tests", Purpose: plan.CheckFullTests, Command: commandfixture.Shell("true", "exit 0")})
	retainNativeEvidence(t, f)
	intent := developmentCheckIntent(t, f, state, base, "build", command)
	evidence := observeDevelopmentCheck(t, f, state, intent, true)
	stdout, err := os.ReadFile(filepath.Join(evidence.Directory, "stdout.log"))
	if err != nil {
		t.Fatal(err)
	}
	stderr, err := os.ReadFile(filepath.Join(evidence.Directory, "stderr.log"))
	if err != nil {
		t.Fatal(err)
	}
	if evidence.ExitCode == 0 || evidence.Error != "" || len(stderr) == 0 {
		t.Fatalf("actual build did not produce compiler diagnostics: %+v", evidence)
	}
	if evidence.StdoutText != string(stdout) || evidence.StderrText != string(stderr) ||
		evidence.Stdout.SHA256 != fmt.Sprintf("%x", sha256.Sum256(stdout)) || evidence.Stdout.Size != len(stdout) ||
		evidence.Stderr.SHA256 != fmt.Sprintf("%x", sha256.Sum256(stderr)) || evidence.Stderr.Size != len(stderr) ||
		evidence.GoTestName != "" || evidence.GoResult != "" {
		t.Fatalf("development evidence differs from verified streams: %+v", evidence)
	}
	reopened := *f
	if actual := observeDevelopmentCheck(t, &reopened, state, intent, false); !reflect.DeepEqual(actual, evidence) {
		t.Fatalf("recovery changed original diagnostics: %+v", actual)
	}
	catalog, err := prompts.LoadPromptCatalog("../..")
	if err != nil {
		t.Fatal(err)
	}
	for _, handler := range []string{"engine.development.batch.v6", "engine.repair.v7"} {
		t.Run(handler, func(t *testing.T) {
			input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: handler, Provider: "host",
				Pending:             workflow.PendingAction{ActionID: evidence.SourceActionID, AttemptID: "original-attempt"},
				RequirementDocument: requirement.FrozenRequirementProjection{Content: "confirmed requirement"},
				// The writer's own check receipt reaches context as a source check result.
				CheckResults: []workflow.WorkerCheckResult{{Check: build, Evidence: evidence}},
				Validation:   &workflow.ValidationInput{Development: &workflow.DevelopmentInput{Checks: []*workflow.CheckEvidence{&evidence}}}}
			material, err := worker.Render(input, catalog, nil)
			if err != nil {
				t.Fatal(err)
			}
			sections, err := worker.ContextSections(material.Input)
			if err != nil {
				t.Fatal(err)
			}
			if len(sections["checkResults"]) != 1 {
				t.Fatal("original failed check omitted from context")
			}
			check := deliveredCheck(t, sections, 1)
			if check.StdoutText != string(stdout) || check.StderrText != string(stderr) ||
				check.ExitCode != evidence.ExitCode || check.Error != evidence.Error ||
				check.Stdout != evidence.Stdout || check.Stderr != evidence.Stderr ||
				check.Invocation != evidence.Invocation || check.Tool != evidence.Tool || check.Environment != evidence.Environment {
				t.Fatalf("continuation lost original failure evidence: %+v", check)
			}
			if !reflect.DeepEqual(material.Input.Validation.Development.Checks[0], &evidence) {
				t.Fatal("render changed original admission/recovery evidence")
			}
			if check.Directory != "" || strings.Contains(material.Prompt, evidence.Directory) {
				t.Fatal("continuation needs original diagnostics without exposing private job paths")
			}
		})
	}
	t.Logf("original build exit=%d stdout=%q stderr=%q", evidence.ExitCode, stdout, stderr)
}

// deliveredCheck reads a check result as its worker does: the entry holds the
// facts and refers to the original output.
func deliveredCheck(t *testing.T, sections map[string][]any, entry int) workflow.CheckEvidence {
	t.Helper()
	raw, err := json.Marshal(sections["checkResults"][entry-1])
	if err != nil {
		t.Fatal(err)
	}
	type position struct {
		Section       string
		Entry, Record int
	}
	var delivered struct {
		workflow.CheckEvidence
		Stdout position `json:"stdoutText"`
		Stderr position `json:"stderrText"`
	}
	if err := json.Unmarshal(raw, &delivered); err != nil {
		t.Fatal(err)
	}
	output := func(at position) string {
		streams, _ := sections[at.Section][at.Entry-1].(worker.ContextStreams)
		text, found := streams[at.Record]
		if !found {
			t.Fatalf("check result %d refers to missing output: %+v", entry, at)
		}
		return text
	}
	check := delivered.CheckEvidence
	check.StdoutText, check.StderrText = output(delivered.Stdout), output(delivered.Stderr)
	return check
}
