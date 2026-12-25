package app

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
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
	var originalRef workflow.WorkerMaterial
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
	operation, err := fixtureExecution(t, f, originalRef.ActionID)
	if err != nil {
		t.Fatal(err)
	}
	request := fixtureNativeRequest(t, operation)
	if operation.Parent == "" || operation.Material != originalRef || request["prompt"] != fixturePrompt(t, operation, original) ||
		!bytes.Equal(readWorkerFile(t, filepath.Join(operation.Directory, "native-request.json")), operation.Request) {
		t.Fatal("native request did not retain the frozen prompt with its execution instructions")
	}
	reopened, err := testDependencies().Open(root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	again, err = reopened.Drive()
	if err != nil || again.WorkerMaterials[originalRef.ActionID] != originalRef || !bytes.Equal(before, readWorkerFile(t, originalRef.Path)) {
		t.Fatal("recovery rewrote the issued prompt", err)
	}
	recovered, err := reopened.ExecutionOperation(operation.Ref)
	if err != nil || recovered.Material != originalRef || recovered.RequestDigest != operation.RequestDigest || !bytes.Equal(recovered.Request, operation.Request) {
		t.Fatal("recovery changed the original native request", err)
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
	input := workflow.WorkerInput{ImplementationBase: base, InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: "engine.qa.design.v6", Provider: "codex", RunID: "private-run", Pending: workflow.PendingAction{ActionID: "private-action", AttemptID: "private-attempt"}, RequirementDocument: requirement.FrozenRequirementProjection{Path: "requirements.md", Content: document}, Validation: &workflow.ValidationInput{Binding: workflow.WorkBinding{Candidate: candidate}, Manifest: qa.AcceptanceManifest{Binding: qa.ManifestBinding{ReviewKind: qa.ReviewWhitebox}}}}
	input, err = PopulateWorkerFiles(input, vcs.New(root, runner))
	if err != nil {
		t.Fatal(err)
	}
	if len(input.ImplementationChanges) != 2 {
		t.Fatal("native change list lost", input)
	}
	catalog, err := prompts.LoadPromptCatalog(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	material, err := worker.Render(input, catalog, nil)
	if err != nil {
		t.Fatal(err)
	}
	action, _ := catalog.Action("qa-design-whitebox")
	content, err := workflow.RequirementBusinessContent(material.Input.RequirementDocument.Content)
	if err != nil || content != business+ending ||
		strings.Count(material.Prompt, action.Content) != 1 ||
		strings.Contains(material.Prompt, "Original acceptance and solution.") {
		t.Fatal("issued duty or original business view changed", err)
	}
	for _, absent := range []string{"formal-gates-plan", "private-run", "private-action", "private-attempt", "[Action input]", "[Dispatch]", "\"batches\"", "\"binding\"", "[Result contract]"} {
		if strings.Contains(material.Prompt, absent) {
			t.Fatal("program detail leaked", absent)
		}
	}
	sections, err := worker.ContextSections(material.Input)
	if err != nil || len(sections["changes"]) != len(paths) {
		t.Fatal("native change listing omitted changed files", err)
	}
	for i, path := range paths {
		if !reflect.DeepEqual(sections["changes"][i], map[string]any{"path": path, "kind": "A"}) {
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
	replay, err := worker.Render(recovered.Input, catalog, nil)
	if err != nil || replay.Prompt != material.Prompt {
		t.Fatal("replay changed material", err)
	}
}
