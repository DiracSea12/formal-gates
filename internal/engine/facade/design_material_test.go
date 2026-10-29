package facade

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/coverage"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/prompts"
	"formal-gates/internal/requirement"
)

func materialContextBytes(t *testing.T, material worker.Material) []byte {
	t.Helper()
	sections, err := worker.ContextSections(material.Input)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(sections)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestIssuedMaterialKeepsSelectedMDThroughEditingAndNewDispatch(t *testing.T) {
	requireEndToEnd(t)
	f, root := workerMaterialFacade(t)
	first, err := f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	var originalRef WorkerMaterial
	for _, ref := range first.WorkerMaterials {
		originalRef = ref
	}
	original, err := readWorkerMaterial(originalRef)
	if err != nil {
		t.Fatal(err)
	}
	before := readWorkerFile(t, originalRef.Path)
	for _, name := range []string{"product-review", "start-readiness"} {
		file := filepath.Join(f.admission.Target, "prompts", "actions", name+".md")
		if err := os.WriteFile(file, []byte("# User-edited "+name+"\n\nThe current original requirement remains the acceptance input.\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	again, err := f.Drive()
	if err != nil || again.WorkerMaterials[originalRef.ActionID] != originalRef {
		t.Fatal("unclaimed repeated drive replaced an issued material", err)
	}
	request, _, _, selected, err := f.WorkerExecutionRequest(originalRef, "")
	if err != nil || selected != originalRef || request["prompt"] != original.Prompt {
		t.Fatal("claim preparation replaced the frozen duty", err)
	}
	reopened, err := Open(root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	again, err = reopened.Drive()
	if err != nil || again.WorkerMaterials[originalRef.ActionID] != originalRef || !bytes.Equal(before, readWorkerFile(t, originalRef.Path)) {
		t.Fatal("recovery rewrote the issued prompt", err)
	}
	d := &validationDriver{t: t, f: reopened, run: again, revision: original.Input.Review.RequirementRevision, provider: original.Input.Provider}
	passPreDevelopmentReviews(t, d, nil, review.ProductReview)
	var next worker.Material
	for _, ref := range d.run.WorkerMaterials {
		candidate, err := readWorkerMaterial(ref)
		if err != nil {
			t.Fatal(err)
		}
		if candidate.Input.Handler == "engine.readiness.plan.v6" {
			next = candidate
		}
	}
	if !strings.Contains(next.Prompt, "# User-edited start-readiness") || strings.Contains(original.Prompt, "# User-edited") {
		t.Fatal("new dispatch did not load current MD independently of the frozen prior action")
	}
	if len(next.Prompts.Actions) != 1 || len(next.Prompts.Gates) != 0 {
		t.Fatal("new material retained unrelated catalog payload")
	}
}

func TestDesignMaterialUsesNativeFilesAndOriginalBusinessDocument(t *testing.T) {
	requireEndToEnd(t)
	root := t.TempDir()
	runner := vcs.ExecRunner{}
	git := func(args ...string) string {
		t.Helper()
		out, err := runner.Run(root, "git", args...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	git("init", "-q")
	git("config", "user.name", "Material test")
	git("config", "user.email", "material@example.invalid")
	if err := os.WriteFile(filepath.Join(root, "requirements.md"), []byte("baseline"), 0600); err != nil {
		t.Fatal(err)
	}
	git("add", "requirements.md")
	git("commit", "-qm", "Requirement")
	base := git("rev-parse", "HEAD")
	paths := []string{"app.py", "tests/test_behavior.py"}
	if err := os.Mkdir(filepath.Join(root, "tests"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(path)), []byte("actual candidate file\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	git("add", "--", "app.py", "tests/test_behavior.py")
	git("commit", "-qm", "Behavior and tests")
	candidate := git("rev-parse", "HEAD")
	plan, err := json.Marshal(commandPlan())
	if err != nil {
		t.Fatal(err)
	}
	business := "# Full requirement\r\nOriginal acceptance and solution.\r\n```json\r\n{\"manifest\":{\"runId\":\"business-example\"}}\r\n```\r\n"
	ending := "\r\nComplete business ending.\r\n"
	document := business + "~~~formal-gates-plan\r\n" + string(plan) + "\r\n~~~\r\n" + ending
	input := protocol.WorkerInput{ImplementationBase: base, InputCodec: protocol.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: "engine.qa.design.v6", Provider: "codex", RunID: "private-run", Pending: protocol.PendingAction{ActionID: "private-action", AttemptID: "private-attempt"}, RequirementDocument: requirement.FrozenRequirementProjection{Path: "requirements.md", Content: document}, Validation: &protocol.ValidationInput{Binding: protocol.WorkBinding{Candidate: candidate}, Manifest: coverage.AcceptanceManifest{Binding: coverage.ManifestBinding{ReviewKind: coverage.ReviewWhitebox}}}}
	input, err = PopulateWorkerFiles(input, vcs.New(root, runner))
	if err != nil {
		t.Fatal(err)
	}
	if len(input.ImplementationChanges) != 2 || !reflect.DeepEqual(input.WorkspaceFiles, []string{"app.py", "requirements.md", "tests/test_behavior.py"}) {
		t.Fatal("native file inventory lost", input)
	}
	catalog, err := prompts.LoadPromptCatalog(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	material, err := worker.Render(input, catalog)
	if err != nil {
		t.Fatal(err)
	}
	action, _ := catalog.Action("qa-design-whitebox")
	for _, exact := range []string{action.Content, business + ending} {
		if strings.Count(material.Prompt, exact) != 1 {
			t.Fatal("complete original material must appear once", exact)
		}
	}
	for _, absent := range []string{"formal-gates-plan", "private-run", "private-action", "private-attempt", "[Action input]", "[Dispatch]", "\"batches\"", "\"binding\"", "[Result contract]"} {
		if strings.Contains(material.Prompt, absent) {
			t.Fatal("program detail leaked", absent)
		}
	}
	for _, path := range paths {
		if !strings.Contains(material.Prompt, "- A "+path) {
			t.Fatal("actual changed file missing", path)
		}
	}
	if !reflect.DeepEqual(material.Input, input) {
		t.Fatal("render changed authoritative input")
	}
	stored, err := json.Marshal(material)
	if err != nil {
		t.Fatal(err)
	}
	var recovered worker.Material
	if err := json.Unmarshal(stored, &recovered); err != nil {
		t.Fatal(err)
	}
	replay, err := worker.Render(recovered.Input, catalog)
	if err != nil || replay.Prompt != material.Prompt {
		t.Fatal("replay changed material", err)
	}
	wantSchema, _ := json.Marshal(material.ResultSchema)
	gotSchema, _ := json.Marshal(replay.ResultSchema)
	if string(wantSchema) != string(gotSchema) {
		t.Fatal("replay changed declared result schema")
	}
}
