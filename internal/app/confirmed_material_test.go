package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/requirement"
)

func TestCarriedWorkerReadsAcceptedAttachmentDuringNextEdit(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, "reference.md")
	for path, body := range map[string]string{"requirements.md": validationDocument, "reference.md": "original attachment\n"} {
		if err := os.WriteFile(filepath.Join(root, path), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	start, err := PrepareIntake(root, "requirements.md", "", []string{"reference.md"}, true)
	if err != nil {
		t.Fatal(err)
	}
	f := &Application{root: root, stateDir: filepath.Join(root, EngineNamespace, "worker-material")}
	input := workflow.WorkerInput{
		Intake: &start.IntakeCandidate, RequirementDocument: *start.RequirementDocument, Materials: start.Materials,
	}
	original := worker.Material{Input: input}
	if err := os.WriteFile(source, []byte("accepted replacement attachment\n"), 0600); err != nil {
		t.Fatal(err)
	}
	accepted, err := intakeFiles{}.prepareConfirmed(root, &start.IntakeCandidate, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := saveIntake(f.stateDir, accepted); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(source, []byte("unconfirmed subsequent edit\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if unchanged, err := f.currentWorkerMaterial(&workflow.State{}, input, original); err != nil || !reflect.DeepEqual(unchanged.Materials, start.Materials) {
		t.Fatal("unconfirmed change replaced original material", err)
	}
	input.Intake = &accepted.IntakeCandidate
	for range 2 {
		current, err := f.currentWorkerMaterial(&workflow.State{}, input, original)
		if err != nil || !reflect.DeepEqual(current.Materials, accepted.Materials) ||
			current.RequirementDocument.Content != original.Input.RequirementDocument.Content ||
			current.Intake.Digest != accepted.IntakeCandidate.Digest {
			t.Fatal("carried worker did not read one complete accepted material version", err)
		}
	}
	if !reflect.DeepEqual(original.Input.Materials, start.Materials) {
		t.Fatal("current context changed original issued bytes")
	}
}

func TestConfirmedMaterialsReachOriginalWorkerReader(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	root := t.TempDir()
	testkit.ConfigureNativePaths(t, root, host.Claude)
	snapshotRepoCommits(t, root)
	for path, content := range map[string]string{"design.md": "# Selected solution\nUse exact alpha protocol.\n", "reference.md": "# Selected reference\nOriginal beta constraint.\n"} {
		if err := os.WriteFile(filepath.Join(root, path), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	source, err := os.ReadFile(filepath.Join(root, "requirements.md"))
	if err != nil {
		t.Fatal(err)
	}
	source = append(source, []byte("\nAdditional constraint: see `reference.md`.\n")...)
	if err := os.WriteFile(filepath.Join(root, "requirements.md"), source, 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "requirements.md", "design.md", "reference.md"}, {"commit", "-qm", "Selected material source"}} {
		if body, err := (vcs.ExecRunner{}).RunRaw(root, "git", nil, args...); err != nil {
			t.Fatal(err, string(body))
		}
	}
	head, err := (vcs.ExecRunner{}).RunRaw(root, "git", nil, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	preview, err := prepareIdentifiedIntake(t, root, "requirements.md", "design.md", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	f, _, err := startWithSelectedIntake(t, StartOptions{Root: root, ArtifactRoot: root, Capacity: 2, Request: StartRequest{RunID: "confirmed-material", Provider: host.Claude, VCS: "git", BaseSnapshot: strings.TrimSpace(string(head)), DefinitionSource: DefaultDefinitionSource, DefinitionDigest: definition.WorkflowDefinitionDigest, IntakeConfirmationReceipt: preview.IntakeCandidate}, Admission: testAdmission(t, root, "material-runtime", "sha256:package", host.Claude)})
	if err != nil {
		t.Fatal(err)
	}
	run, err := f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	if len(run.WorkerMaterials) != 1 {
		t.Fatalf("confirmed material did not activate original review: %+v", run.Next)
	}
	var ref workflow.WorkerMaterial
	for _, value := range run.WorkerMaterials {
		ref = value
	}
	material, err := readWorkerMaterial(ref)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(material.Input.Materials, preview.Materials) || !reflect.DeepEqual(material.Input.Intake, &preview.IntakeCandidate) {
		t.Fatal("worker payload changed confirmed source identity or bytes")
	}
	if strings.Contains(material.Prompt, preview.IntakeCandidate.Digest) ||
		strings.Contains(material.Prompt, "Use exact alpha protocol.") ||
		!strings.Contains(material.Prompt, "（design.md）") {
		t.Fatal("model material selection leaked machine digest or lost selected solution")
	}
	invocationRequestDirectory, err := fixtureExecution(t, f, ref.ActionID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.AdmitAndAdvance(context.Background(), Session{ObserveOnly: true}, fixtureExecutionFact(t, f, invocationRequestDirectory, workflow.ExecutionStarted, "", "material-worker-started")); err != nil {
		t.Fatal(err)
	}
	directory := invocationRequestDirectory.Directory
	reads := make([]any, len(preview.Materials))
	for i, source := range preview.Materials {
		value := callNativeWorkspace(t, f, directory, map[string]any{"action": "requirement", "material": i + 1})
		encoded, _ := json.Marshal(value["lines"])
		var lines []string
		if err = json.Unmarshal(encoded, &lines); err != nil {
			t.Fatal(err)
		}
		if value["path"] != source.Path || value["contentDigest"] != source.Revision || strings.Join(lines, "") != source.Content {
			t.Fatal("original MCP material differed", source.Path, value)
		}
		reads[i] = value["read"]
	}
	// An owned invocation keeps its already published source on process recovery.
	if err = os.WriteFile(filepath.Join(directory, "owner"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	original, err := os.ReadFile(ref.Path)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"design.md", "reference.md"} {
		if err = os.WriteFile(filepath.Join(root, path), []byte("unconfirmed new bytes\n"), 0600); err != nil {
			t.Fatal(err)
		}
		state, err := f.engine.Load()
		if err != nil {
			t.Fatal(err)
		}
		input, current := state.State.WorkerInput(ref.ActionID, f.definition)
		if !current {
			t.Fatal("original issued action disappeared")
		}
		if _, _, err = f.workerMaterial(state.State, input); err == nil {
			t.Fatal("new publication accepted unconfirmed source changes", path)
		}
		recovered, err := testDependencies().Open(root, run.RunID)
		if err != nil {
			t.Fatal(err)
		}
		if execution, err := fixtureExecution(t, recovered, ref.ActionID); err != nil || execution.Material != ref {
			t.Fatal("owned recovery changed original material source", err)
		}
		for i, source := range preview.Materials {
			value := callNativeWorkspace(t, recovered, directory, map[string]any{"action": "requirement", "material": i + 1})
			if value["contentDigest"] != source.Revision {
				t.Fatal("restart changed original material read identity")
			}
		}
		for _, source := range preview.Materials {
			if source.Path == path {
				if err = os.WriteFile(filepath.Join(root, path), []byte(source.Content), 0600); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	var context struct {
		Facts []struct {
			Kind    string   `json:"kind"`
			Paths   []string `json:"paths"`
			Content []byte   `json:"content"`
		} `json:"facts"`
	}
	if err = readNativeFactsSnapshot(directory, &context); err != nil {
		t.Fatal(err)
	}
	for i, source := range preview.Materials {
		fact := context.Facts[int(reads[i].(float64))-1]
		if string(fact.Content) != source.Content {
			t.Fatal("original read position changed its frozen bytes")
		}
		if source.Path == "requirements.md" {
			if fact.Kind != "requirement" || len(fact.Paths) != 0 {
				t.Fatal("formal requirement acquired physical file permission")
			}
		} else if fact.Kind != "material" || !reflect.DeepEqual(fact.Paths, []string{source.Path}) {
			t.Fatal("confirmed semantic source lost its original identity")
		}
	}
	after, err := os.ReadFile(ref.Path)
	if err != nil || !bytes.Equal(original, after) {
		t.Fatal("immutable worker payload changed on publication/recovery", err)
	}
}

func callNativeWorkspace(t *testing.T, f *Application, directory string, arguments map[string]any) map[string]any {
	t.Helper()
	frame := map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "workspace", "arguments": arguments}}
	raw, err := json.Marshal(frame)
	if err != nil {
		t.Fatal(err)
	}
	var out, errout bytes.Buffer
	if code := harness.NativeTools(directory, bytes.NewReader(append(raw, '\n')), &out, &errout, harness.ExecutionServices{AdmitWorkspace: f.dependencies.AdmitWorkspaceExecution}); code != 0 {
		t.Fatal("original workspace MCP failed", errout.String())
	}
	var response struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal(out.Bytes(), &response); err != nil || response.Result.IsError || len(response.Result.Content) != 1 {
		t.Fatal("original workspace MCP result", out.String(), err)
	}
	var value map[string]any
	if err := json.Unmarshal([]byte(response.Result.Content[0].Text), &value); err != nil {
		t.Fatal(err)
	}
	return value
}

// contextBody returns the text under the heading of one context entry.
func contextBody(t *testing.T, page map[string]any, section string, entry int) []byte {
	t.Helper()
	var lines []string
	if err := json.Unmarshal(mustJSONBytes(t, page["lines"]), &lines); err != nil {
		t.Fatal(err)
	}
	_, body, found := strings.Cut(strings.Join(lines, ""), fmt.Sprintf("## %s %d\n", section, entry))
	if !found {
		t.Fatal("the context lost a published entry", section, entry, page)
	}
	return []byte(body)
}

// The public material producer must carry a user's settled finding into the
// following review without editing the immutable original worker material.
func TestSettledFindingReachesReadinessMaterial(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	root := t.TempDir()
	testkit.ConfigureNativePaths(t, root, host.Claude)
	identities := snapshotRepoCommits(t, root)
	content, err := os.ReadFile(filepath.Join(root, "requirements.md"))
	if err != nil {
		t.Fatal(err)
	}
	document, err := requirement.ParseRequirementProjection("requirements.md", content)
	if err != nil {
		t.Fatal(err)
	}
	if len(document.Requirements) != 1 || len(document.Requirements[0].AcceptanceConditions) != 1 {
		t.Fatal("the standard REQ/AC producer did not freeze the expected obligation")
	}
	preview, err := prepareIdentifiedIntake(t, root, "requirements.md", "", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if preview.RequirementDocument == nil || !reflect.DeepEqual(*preview.RequirementDocument, document) {
		t.Fatal("typed intake differs from the standard document parser")
	}
	f, _, err := startWithSelectedIntake(t, StartOptions{Root: root, ArtifactRoot: root, Capacity: 2,
		Request:   StartRequest{RunID: "settled-material", Provider: host.Claude, VCS: "git", BaseSnapshot: identities[0], DefinitionSource: DefaultDefinitionSource, DefinitionDigest: definition.WorkflowDefinitionDigest, IntakeConfirmationReceipt: preview.IntakeCandidate},
		Admission: testAdmission(t, root, "material-runtime", "sha256:package", host.Claude),
	})
	if err != nil {
		t.Fatal(err)
	}
	run, err := f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	if run.Validation == nil || !reflect.DeepEqual(run.Validation.Document, document) {
		t.Fatal("first drive's original REQUIREMENT event did not carry the parsed confirmed document")
	}
	snap, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if _, registered := snap.State.Events["intake.requirement:"+preview.Revision]; !registered {
		t.Fatal("the original public producer did not persist its REQUIREMENT event")
	}
	if snap.State.IntakeReceipt == nil || !reflect.DeepEqual(snap.State.IntakeReceipt.Confirmation, preview.IntakeCandidate) {
		t.Fatal("first drive lost the original typed intake receipt")
	}
	if len(run.WorkerMaterials) != 1 {
		t.Fatalf("product material count = %d", len(run.WorkerMaterials))
	}
	var productRef workflow.WorkerMaterial
	for _, ref := range run.WorkerMaterials {
		productRef = ref
	}
	productMaterial, err := readWorkerMaterial(productRef)
	if err != nil {
		t.Fatal(err)
	}
	if productMaterial.Input.Review == nil || productMaterial.Input.Review.Action != review.ProductReview || productMaterial.Input.Review.RequirementRevision != preview.Revision || !reflect.DeepEqual(productMaterial.Input.Materials, preview.Materials) {
		t.Fatal("product material differs from original current issued identity or confirmed bytes")
	}
	productBytes, err := os.ReadFile(productRef.Path)
	if err != nil {
		t.Fatal(err)
	}
	d := &validationDriver{t: t, f: f, run: run, revision: preview.Revision, provider: host.Claude}
	// Existing exact-provider fixtures publish zero native usage and lifecycle
	// facts. No host process or real model call is performed by this test.
	d.meteredSpawn(root, productRef.ActionID)
	finding := review.Finding{Title: "输入示例约束", Severity: "P2", Message: "输入示例是否需要额外约束", Requirement: "REQ-001 / AC-001", NormalPath: "阅读已确认输入验收", ActualError: "需要核实示例是否形成额外约束", DeferralImpact: "示例若形成额外约束，会使后续技术审误解正常输入范围", SuggestedChange: "核对已确认验收条件是否已覆盖示例，无额外约束时保留原需求", Locations: []string{"requirements.md:5"}}
	event, err := workflow.NewReviewWorkerResultEvent(d.eventID(), productRef.ActionID, host.Claude, "sha256:semantic-evidence", workflow.ReviewResultEvidence{
		Action: productMaterial.Input.Review.Action, DispatchID: productRef.ActionID, RequirementRevision: productMaterial.Input.Review.RequirementRevision, Status: "PASS", Message: "完整产品审已核实",
		Findings: []review.Finding{finding},
	})
	if err != nil {
		t.Fatal(err)
	}
	d.submit(event)
	verifyReviewFixture(t, d, event)
	const reason = "AC-001已经完整约束正常输入与错误输入"
	request, err := f.PrepareControl(ControlInput{Request: workflow.ControlReviewFindingDecision, Review: 1, Candidate: 1, Finding: 1, Choice: "DISMISS", Reason: reason})
	if err != nil {
		t.Fatal(err)
	}
	_, run, err = submitControlWithHost(t, f, request)
	if err != nil {
		t.Fatal(err)
	}
	snap, err = f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	series := snap.State.ReviewSeries.ProductReview
	if len(series.RawCandidates) != 1 || len(series.Adjudications) != 1 || series.Adjudications[0].Decision != "DISMISS" {
		t.Fatalf("the original typed settlement did not persist: %+v", series)
	}
	stableID := series.RawCandidates[0].Findings[0].ID
	adjudication := series.Adjudications[0]
	decisionReceipt := snap.State.Decisions[string(request.Event.ID)]
	if stableID == "" || adjudication.FindingID != stableID || !adjudication.UserAuthorized || adjudication.Reason != reason ||
		decisionReceipt.Review == nil || decisionReceipt.Review.Correction == nil || decisionReceipt.Review.Correction.FindingID != stableID ||
		decisionReceipt.Review.Correction.Reason != reason {
		t.Fatal("original user decision lost the finding identity or exact remark")
	}
	var readinessRef workflow.WorkerMaterial
	for _, ref := range run.WorkerMaterials {
		value, err := readWorkerMaterial(ref)
		if err != nil {
			t.Fatal(err)
		}
		if value.Input.Review != nil && value.Input.Review.Action == review.StartReadiness {
			readinessRef = ref
		}
	}
	if readinessRef.Path == "" {
		t.Fatal("product PASS with original settlement did not publish readiness material")
	}
	readiness, err := readWorkerMaterial(readinessRef)
	if err != nil {
		t.Fatal(err)
	}
	readinessBytes, err := os.ReadFile(readinessRef.Path)
	if err != nil {
		t.Fatal(err)
	}
	if readiness.Input.Review.RequirementRevision != preview.Revision || !reflect.DeepEqual(readiness.Input.Materials, preview.Materials) || !reflect.DeepEqual(readiness.Input.RequirementDocument, document) {
		t.Fatal("readiness lost original frozen REQ/AC material or original revision")
	}
	settled := readiness.Input.Review.SettledFindings
	if len(settled) != 1 || settled[0].Action != review.ProductReview || settled[0].RequirementRevision != preview.Revision ||
		!reflect.DeepEqual(settled[0].Finding, series.RawCandidates[0].Findings[0]) || settled[0].Decision != adjudication.Decision {
		t.Fatal("issued readiness lost the settled evidence or its original identity")
	}
	operation, err := fixtureExecution(t, f, readinessRef.ActionID)
	if err != nil || operation.Material != readinessRef {
		t.Fatal("readiness execution lost its issued material", err)
	}
	d.receipt(readinessRef.ActionID)
	arguments := map[string]any{"action": "context", "section": "settled", "entry": 1}
	page := callNativeWorkspace(t, f, operation.Directory, arguments)
	body := contextBody(t, page, "settled", 1)
	var contextEntry struct {
		Review             review.Action  `json:"review"`
		CurrentRequirement bool           `json:"currentRequirement"`
		Finding            review.Finding `json:"finding"`
		Decision           string         `json:"decision"`
		EffectiveSeverity  string         `json:"effectiveSeverity"`
	}
	if err := json.Unmarshal(body, &contextEntry); err != nil || len(settled) != 1 ||
		contextEntry.Finding.Message != finding.Message || contextEntry.Finding.Requirement != finding.Requirement ||
		contextEntry.Finding.SuggestedChange != finding.SuggestedChange || !reflect.DeepEqual(contextEntry.Finding.Locations, finding.Locations) ||
		contextEntry.Review != review.ProductReview || !contextEntry.CurrentRequirement ||
		contextEntry.Decision != adjudication.Decision || contextEntry.EffectiveSeverity != finding.Severity {
		t.Fatalf("readiness tool lost the original finding and its settlement: %+v %v", page, err)
	}
	if strings.Contains(readiness.Prompt, reason) || bytes.Contains(body, []byte(reason)) || contextEntry.Finding.ID != "" {
		t.Fatal("readiness mixed the user's note into its task or settled finding, or exposed the private finding binding")
	}
	if notes := callNativeWorkspace(t, f, operation.Directory, map[string]any{"action": "context", "section": "notes"}); !strings.Contains(string(mustJSONBytes(t, notes["lines"])), reason) || !strings.Contains(string(mustJSONBytes(t, notes["lines"])), "仅供参考") {
		t.Fatal("readiness cannot read the user's note as a reference", notes)
	}
	reopened, err := testDependencies().Open(root, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	again, err := reopened.Drive()
	if err != nil {
		t.Fatal(err)
	}
	if again.WorkerMaterials[readinessRef.ActionID] != readinessRef {
		t.Fatal("normal reopen changed the readiness material identity")
	}
	if recovered := callNativeWorkspace(t, reopened, operation.Directory, arguments); !reflect.DeepEqual(recovered["lines"], page["lines"]) ||
		recovered["section"] != page["section"] || recovered["entry"] != page["entry"] {
		t.Fatal("normal reopen changed the original settled context entry")
	}
	recovered, err := reopened.engine.Load()
	if err != nil || !reflect.DeepEqual(recovered.State.Decisions[string(request.Event.ID)], decisionReceipt) {
		t.Fatal("normal reopen changed the original user decision receipt", err)
	}
	actual, err := os.ReadFile(readinessRef.Path)
	if err != nil || !bytes.Equal(actual, readinessBytes) {
		t.Fatal("normal reopen changed published readiness bytes", err)
	}
	actual, err = os.ReadFile(productRef.Path)
	if err != nil || !bytes.Equal(actual, productBytes) {
		t.Fatal("settlement rewrote original product material", err)
	}
}
