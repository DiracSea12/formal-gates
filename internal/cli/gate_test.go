package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/validate"
)

// TestCLIGateRunAndReportStandalone covers detached CLI commands: gate
// run assembles the standalone prompt (no requirement or dispatch block) and gate
// report resolves the original numeric source positions without changing run state.
func TestCLIGateRunAndReportStandalone(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root, pkg := cliWorkflowFixture(t)
	if err := os.Remove(filepath.Join(pkg, "prompts", "actions", "development-worker.md")); err != nil {
		t.Fatal(err)
	}
	context := filepath.Join(t.TempDir(), "review.json")
	if err := os.WriteFile(filepath.Join(root, "example.txt"), []byte("first line\nsecond line\n"), 0600); err != nil {
		t.Fatal(err)
	}
	prompt := runCLI(t, "gate", "run", "--root", root, "--package-root", pkg, "--vcs", "git", "--save-context", context, "quality")
	if !strings.Contains(prompt, "first line") || !strings.Contains(prompt, "second line") || !strings.Contains(prompt, `"read": 1`) || !strings.Contains(prompt, `"path": "example.txt"`) || strings.Contains(prompt, context) || !strings.Contains(prompt, "[Native comparison]") {
		t.Fatal("gate task lost program-provided original comparison/location facts or required a copied context path", prompt)
	}
	data, err := os.ReadFile(context)
	if err != nil {
		t.Fatal(err)
	}
	var original validate.StandaloneGateContext
	if err := json.Unmarshal(data, &original); err != nil || len(original.LocationFacts) != 1 || original.LocationFacts[0].Paths[0] != "example.txt" || !bytes.Equal(original.LocationFacts[0].Content, []byte("first line\nsecond line\n")) {
		t.Fatal("gate run did not persist its exact original source context", err)
	}
	if err := os.Remove(filepath.Join(root, "example.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "earlier.txt"), []byte("replacement source\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, block := range []string{"[Shared reviewer contract]", "[Gate: quality]", "[Current change]", "[Result contract]"} {
		if !strings.Contains(prompt, block) {
			t.Fatalf("gate run prompt missing %s: %s", block, prompt)
		}
	}
	if !strings.Contains(prompt, "[Shared reviewer contract]\nshared contract") {
		t.Fatal("gate run lost its package reviewer contract", prompt)
	}
	if strings.Contains(prompt, "[Current requirement]") || strings.Contains(prompt, "[Dispatch]") {
		t.Fatalf("gate run prompt must not carry requirement or dispatch blocks: %s", prompt)
	}

	var stdout, stderr bytes.Buffer
	if code := Run("formal-gates", []string{"gate", "run", "--root", root, "--package-root", pkg, "missing"}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &stdout, Stderr: &stderr}); code == 0 {
		t.Fatal("gate run accepted an unknown gate id")
	}

	for _, sample := range []struct{ status, body, message string }{
		{"PASS", `{"findings":[]}`, ""},
		{"FAIL", `{"findings":[{"title":"Output blocker","severity":"P1","message":"blocker","actualError":"The output is incorrect.","deferralImpact":"The documented result is unavailable.","suggestedChange":"Correct the output.","locations":[{"read":1,"line":2}]}]}`, "blocker"},
		{"RUNTIME_ERROR", `{"interruptionReason":"Native VCS unavailable"}`, "Native VCS unavailable"},
	} {
		t.Run(sample.status, func(t *testing.T) {
			stdout.Reset()
			stderr.Reset()
			if code := Run("formal-gates", []string{"gate", "report", "--context", context}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdin: strings.NewReader(sample.body), Stdout: &stdout, Stderr: &stderr}); code != 0 {
				t.Fatalf("gate report rejected a valid %s result: %s", sample.status, stderr.String())
			}
			for _, want := range []string{"脱离 run 的快速检查", "status: " + sample.status, sample.message} {
				if !strings.Contains(stdout.String(), want) {
					t.Fatalf("gate report display missing %q: %s", want, stdout.String())
				}
			}
			if sample.status == "FAIL" && !strings.Contains(stdout.String(), "example.txt:2") {
				t.Fatal("gate report rediscovered or rebound the original source", stdout.String())
			}
		})
	}
	for _, body := range []string{`{"findings":[{"title":"Source position","severity":"P3","message":"position","actualError":"The source position is invalid.","deferralImpact":"The original source cannot be verified.","suggestedChange":"Use a published source position.","locations":["example.txt:2"]}]}`, `{"findings":[{"title":"Source position","severity":"P3","message":"position","actualError":"The source position is invalid.","deferralImpact":"The original source cannot be verified.","suggestedChange":"Use a published source position.","locations":[{"read":2}]}]}`} {
		stdout.Reset()
		stderr.Reset()
		if code := Run("formal-gates", []string{"gate", "report", "--context", context}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdin: strings.NewReader(body), Stdout: &stdout, Stderr: &stderr}); code == 0 {
			t.Fatal("gate report accepted a copied or unpublished position")
		}
	}
}

func TestStandaloneGateStartupSelectsPublishedCatalogPositions(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root, pkg := cliWorkflowFixture(t)
	if err := os.WriteFile(filepath.Join(pkg, "gates", "other.md"), []byte("# Another gate\nCheck the current changes.\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "example.txt"), []byte("original\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var out, errout bytes.Buffer
	if code := Run("formal-gates", []string{"gate", "run", "--root", root, "--package-root", pkg}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &errout}); code != 0 {
		t.Fatal(errout.String())
	}
	var choices []struct {
		Gate int    `json:"gate"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(out.Bytes(), &choices); err != nil || len(choices) != 2 {
		t.Fatal("original catalog was not published", out.String(), err)
	}
	for index, choice := range choices {
		out.Reset()
		errout.Reset()
		if code := Run("formal-gates", []string{"gate", "run", "--root", root, "--package-root", pkg, "--gate", strconv.Itoa(choice.Gate)}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &errout}); code != 0 {
			t.Fatal(errout.String())
		}
		if !strings.Contains(out.String(), "[Gate: "+choice.Name+"]") || !strings.Contains(out.String(), "Original review position: "+strconv.Itoa(index+1)) || strings.Contains(out.String(), "Original report context") {
			t.Fatal("selected position rebound catalog or original review", out.String())
		}
	}
	contexts, _ := app.OriginalPayloadPaths(filepath.Join(root, ".gates", "tmp", "gate-review"))
	if len(contexts) != len(choices) {
		t.Fatal("original comparison payloads not saved")
	}
	out.Reset()
	errout.Reset()
	if code := Run("formal-gates", []string{"gate", "run", "--root", root, "--package-root", pkg, "--gate", "3"}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &errout}); code == 0 {
		t.Fatal("unpublished gate accepted")
	}
	after, _ := app.OriginalPayloadPaths(filepath.Join(root, ".gates", "tmp", "gate-review"))
	if len(after) != len(contexts) {
		t.Fatal("invalid selection created a review")
	}
	if body, _ := os.ReadFile(filepath.Join(root, "example.txt")); string(body) != "original\n" {
		t.Fatal("standalone gate changed source")
	}
}
