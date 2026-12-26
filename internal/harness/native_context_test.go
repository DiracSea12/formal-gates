package harness

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/jsondoc"
	"formal-gates/internal/prompts"
	"formal-gates/internal/requirement"
)

func nativeContextFixture(t *testing.T, input workflow.WorkerInput) (string, string) {
	t.Helper()
	directory, workspace := nativeToolFixture(t)
	issueNativeToolMaterial(t, directory, workspace, input)
	return directory, workspace
}

// issueNativeToolMaterial replaces the fixture's issued worker material, which
// native tools reload at every workspace admission.
func issueNativeToolMaterial(t *testing.T, directory, workspace string, input workflow.WorkerInput) {
	t.Helper()
	requestValue, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	request := jsondoc.Object(requestValue)
	input.Pending.ActionID = "issued-action"
	if input.Validation != nil {
		input.Validation.Workspace = &workflow.NativeResource{Path: workspace}
	}
	path := jsondoc.Text(jsondoc.Get(jsondoc.Get(jsondoc.Get(request, "engine"), "workerMaterial"), "path"))
	if err := writeAtomicJSON(path, worker.Material{Input: input}); err != nil {
		t.Fatal(err)
	}
}

func nativeContextRPC(t *testing.T, directory string, arguments map[string]any) map[string]any {
	t.Helper()
	frame, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": nativeWorkspaceTool, "arguments": arguments}})
	if err != nil {
		t.Fatal(err)
	}
	var out, errout bytes.Buffer
	if code := NativeTools(directory, bytes.NewReader(frame), &out, &errout, ExecutionServices{AdmitWorkspace: nativeToolAdmission}); code != 0 {
		t.Fatal(errout.String())
	}
	reply, err := jsondoc.Decode(out.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	result := jsondoc.Get(reply, "result")
	if jsondoc.Get(result, "isError") != false {
		t.Fatal("issued context read failed", result)
	}
	value, err := jsondoc.Decode([]byte(jsondoc.Text(jsondoc.Get(jsondoc.List(jsondoc.Get(result, "content"))[0], "text"))))
	if err != nil {
		t.Fatal(err)
	}
	return jsondoc.Object(value)
}

// nativeContextText joins the lines of a result.
func nativeContextText(page map[string]any) string {
	if lines, ok := page["lines"].([]string); ok {
		return strings.Join(lines, "")
	}
	var text strings.Builder
	for _, line := range jsondoc.List(page["lines"]) {
		text.WriteString(jsondoc.Text(line))
	}
	return text.String()
}

// nativeContextBody returns the text under the heading of one entry.
func nativeContextBody(t *testing.T, page map[string]any, section string, entry int) string {
	t.Helper()
	_, body, found := strings.Cut(nativeContextText(page), fmt.Sprintf("## %s %d\n", section, entry))
	if !found {
		t.Fatal("entry lost its published number", section, entry, page)
	}
	return body
}

// nativeContextEntry reads one entry and decodes its value.
func nativeContextEntry(t *testing.T, directory, section string, entry int) any {
	t.Helper()
	page := nativeContextRPC(t, directory, map[string]any{"action": "context", "section": section, "entry": entry})
	value, err := jsondoc.Decode([]byte(nativeContextBody(t, page, section, entry)))
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func TestNativeContextKeepsOriginalCaseSelectionsAndPublishedBytes(t *testing.T) {
	input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: "engine.qa.execution.v4", Validation: &workflow.ValidationInput{
		Manifest: qa.AcceptanceManifest{Binding: qa.ManifestBinding{ReviewKind: qa.ReviewBlackbox},
			Cases: []qa.AcceptanceCase{
				{CaseID: "completed", Oracle: "completed-case-private"},
				{CaseID: "pending", SharedSteps: []string{"prepare"}, PublicEntry: "sample --empty", Preconditions: "built sample", Steps: "pass an empty argument", Oracle: "原始 oracle: 空参数保持为空"},
				{CaseID: "unassigned", Oracle: "unassigned-case-private"},
			}, SharedSteps: []qa.SharedStep{{ID: "unused", Procedure: "unused-preparation-private"}, {ID: "prepare", Procedure: "original shared preparation", Operations: []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{"sample", "", "two words"}, Stdin: "原始输入\r\n"}}}},
		}, RequiredCases: []string{"pending"}, PendingCases: []string{"pending"}, CommandCases: []string{"pending"}, CommandSources: []string{"case:pending"},
	}}
	directory, workspace := nativeContextFixture(t, input)
	required := nativeContextRPC(t, directory, map[string]any{"action": "context"})
	body := nativeContextText(required)
	if !strings.Contains(body, "## cases 2\n") || strings.Contains(body, "## cases 1\n") || !strings.Contains(body, "## sharedSteps 2\n") || strings.Contains(body, "## sharedSteps 1\n") {
		t.Fatal("current execution lost its original sparse selection", body)
	}
	prepared := nativeContextEntry(t, directory, "sharedSteps", 2)
	if jsondoc.Get(prepared, "procedure") != "original shared preparation" {
		t.Fatal("shared preparation original text changed", prepared)
	}
	operation := jsondoc.List(jsondoc.Get(prepared, "operations"))[0]
	stdin := jsondoc.Object(jsondoc.Get(operation, "stdin"))
	if !jsondoc.ValuesEqual(jsondoc.Get(operation, "argv"), []any{"sample", "", "two words"}) || stdin["section"] != "sharedStdin" || intOf(stdin["entry"]) != 2 || intOf(stdin["record"]) != 1 {
		t.Fatal("approved shared invocation lost literal arguments or input", operation)
	}
	for _, text := range []string{"原始 oracle: 空参数保持为空", "sample --empty", "pass an empty argument"} {
		if !strings.Contains(body, text) {
			t.Fatal("issued case business text was lost", text, body)
		}
	}
	for _, text := range []string{"completed-case-private", "unassigned-case-private", "unused-preparation-private", `"binding"`, `"runId"`} {
		if strings.Contains(body, text) {
			t.Fatal("context returned unrelated or mechanical input", text, body)
		}
	}
	if err := os.WriteFile(filepath.Join(workspace, "case.md"), []byte("unconfirmed workspace edits"), 0600); err != nil {
		t.Fatal(err)
	}
	repeated := nativeContextRPC(t, directory, map[string]any{"action": "context", "from": 2, "to": 2})
	if !jsondoc.ValuesEqual(repeated["lines"], []any{jsondoc.List(required["lines"])[1]}) {
		t.Fatal("reopened context did not return original line bytes", repeated)
	}
	if facts, err := nativeToolFacts(directory, readNativeRequest); err != nil || len(facts) != 0 {
		t.Fatal("reading the material published a location", facts, err)
	}
	tools, err := newNativeWorkspaceTools(directory, ExecutionServices{AdmitWorkspace: nativeToolAdmission})
	if err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []struct{ arguments, message string }{
		{`{"action":"context","section":"cases","entry":1}`, "entry 须是 cases 段中已有的条目，共 3 项"},
		{`{"action":"context","section":"sharedStdin","entry":1,"record":1}`, "entry 须是 sharedStdin 段中已有的条目，共 2 项"},
		{`{"action":"context","section":"input"}`, "材料中没有 input 段，可读的段："},
		{`{"action":"context","section":"cases","entry":2,"from":1,"to":999}`, "from、to 超出范围，共 "},
		{`{"action":"context","entry":2}`, "填 entry 或 record 时须同时填 section"},
		{`{"action":"replace","read":1,"from":1,"to":1,"content":"unbound edit"}`, "select an original published read fact"},
	} {
		if _, err := tools.invoke(nativeWorkspaceTool, json.RawMessage(invalid.arguments)); err == nil || !strings.HasPrefix(err.Error(), invalid.message) {
			t.Fatal("context boundary returned the wrong refusal", invalid.arguments, err)
		}
	}
	page := nativeContextRPC(t, directory, map[string]any{"action": "context", "section": stdin["section"], "entry": stdin["entry"], "record": stdin["record"]})
	if !jsondoc.ValuesEqual(page["lines"], []any{"原始输入\r\n"}) || intOf(jsondoc.Get(page["stdin"], "read")) != 1 {
		t.Fatal("approved shared invocation lost the original input bytes", page)
	}
	facts, err := nativeToolFacts(directory, readNativeRequest)
	if err != nil || len(facts) != 1 {
		t.Fatal("selectable input was not published once", facts, err)
	}
	if source := facts[0]; source.Kind != "stdin" || len(source.Paths) != 0 || string(source.Content) != "原始输入\r\n" || source.Action != "issued-action" {
		t.Fatal("input bytes or authority changed", source)
	}
}

// readRequiredContext follows next from the first page to the last one.
func readRequiredContext(t *testing.T, directory string) (string, []map[string]any) {
	t.Helper()
	var text strings.Builder
	var pages []map[string]any
	arguments := map[string]any{"action": "context"}
	for {
		page := nativeContextRPC(t, directory, arguments)
		pages = append(pages, page)
		text.WriteString(nativeContextText(page))
		next := jsondoc.Object(page["next"])
		if len(next) == 0 {
			return text.String(), pages
		}
		arguments = map[string]any{"action": "context"}
		for name, value := range next {
			arguments[name] = value
		}
	}
}

func TestNativeContextReadsTheWholeRequiredMaterialInOrder(t *testing.T) {
	owners := map[string]string{}
	for i := range 3000 {
		owners[fmt.Sprintf("AC-%04d", i+1)] = "拆分单元 slice-original"
	}
	input := workflow.WorkerInput{Handler: definition.HandlerGate, Scope: &workflow.WorkerScope{Owner: "slice-original", AcceptanceOwners: owners}, SourceRefs: []workflow.WorkerSourceRef{{ToolCalls: true}}}
	directory, _ := nativeContextFixture(t, input)
	text, pages := readRequiredContext(t, directory)
	sections, err := worker.ContextSections(input)
	if err != nil {
		t.Fatal(err)
	}
	want, _, err := worker.RequiredContext(sections)
	if err != nil || text != want {
		t.Fatal("following next did not deliver the required material whole", len(text), len(want), err)
	}
	total := 0
	for i, page := range pages {
		if size := len(mustJSON(t, page)); size > toolResultLimit {
			t.Fatal("a page exceeds what every host shows whole", i, size)
		}
		total += len(mustJSON(t, page["lines"]))
		if last := i == len(pages)-1; last != (page["onDemand"] != nil) || last != (page["next"] == nil) {
			t.Fatal("only the last page lists what is read on demand", i, page["next"], page["onDemand"])
		}
	}
	if fewest := (total + pageContentLimit - 1) / pageContentLimit; len(pages) < 2 || len(pages) > fewest+1 {
		t.Fatal("pages are not filled", len(pages), fewest)
	}
	if !jsondoc.ValuesEqual(pages[len(pages)-1]["onDemand"], []any{"inputs", "nativeCalls", "toolCalls"}) {
		t.Fatal("on-demand sections differ", pages[len(pages)-1]["onDemand"])
	}
}

func TestNativeContextPreservesRoleBoundariesAndStructuredRevision(t *testing.T) {
	for _, role := range []string{"engine.qa.design.v6", "engine.gate.v3"} {
		t.Run(role, func(t *testing.T) {
			input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: role, ImplementationChanges: []vcs.Change{{Path: "production-private.go"}}, Validation: &workflow.ValidationInput{
				Manifest:      qa.AcceptanceManifest{Binding: qa.ManifestBinding{ReviewKind: qa.ReviewBlackbox}, Cases: []qa.AcceptanceCase{{CaseID: "unchanged", Oracle: "existing oracle stays"}, {CaseID: "revise", Oracle: "original revision oracle"}}},
				AffectedCases: []string{"revise"}, RevisionInstruction: &workflow.QARevisionInstruction{
					Request:  &workflow.ValidationRequest{Kind: "CASE_EXECUTABILITY", Category: "ORACLE", AffectedCases: []string{"revise"}, Obligations: []string{"preserve the successful case"}, Remedies: []string{"revise"}},
					Decision: &workflow.RecordedDecision{Choice: "approve", Validation: &workflow.ValidationDecision{Reason: "原始修订原因: 补足空输入的判断", Remedy: "revise", Obligations: []string{"preserve the successful case"}}},
				},
			}}
			if role == "engine.gate.v3" {
				input.Validation.Gate = &workflow.GateInput{Gate: "quality", Batches: []plan.DevelopmentBatch{{Deliverable: "review the production boundary"}}}
			}
			directory, _ := nativeContextFixture(t, input)
			tools, err := newNativeWorkspaceTools(directory, ExecutionServices{AdmitWorkspace: nativeToolAdmission})
			if err != nil {
				t.Fatal(err)
			}
			declared, err := tools.projectedSchemas(nil)
			schema, _ := json.Marshal(declared)
			if err != nil || bytes.Contains(schema, []byte("original revision oracle")) || bytes.Contains(schema, []byte("production-private.go")) || bytes.Contains(schema, []byte("原始修订原因")) {
				t.Fatal("tool schema carried business original text", err)
			}
			for _, section := range []string{"input", "binding", "execution", "workspace"} {
				arguments, _ := json.Marshal(map[string]any{"action": "context", "section": section})
				if _, err := tools.invoke(nativeWorkspaceTool, arguments); err == nil || !strings.HasPrefix(err.Error(), "材料中没有 "+section+" 段，可读的段：") {
					t.Fatal("internal context selection did not retain its refusal", section, err)
				}
			}
			if role == "engine.gate.v3" {
				for _, section := range []string{"cases", "sharedSteps", "coverage", "revision", "calls", "facts"} {
					arguments, _ := json.Marshal(map[string]any{"action": "context", "section": section})
					if _, err := tools.invoke(nativeWorkspaceTool, arguments); err == nil || !strings.HasPrefix(err.Error(), "材料中没有 "+section+" 段，可读的段：") {
						t.Fatal("gate received QA business content", section, err)
					}
				}
				return
			}
			for _, section := range []string{"changes", "files"} {
				arguments, _ := json.Marshal(map[string]any{"action": "context", "section": section})
				if _, err := tools.invoke(nativeWorkspaceTool, arguments); err == nil || !strings.HasPrefix(err.Error(), "材料中没有 "+section+" 段，可读的段：") {
					t.Fatal("blackbox received implementation context", section, err)
				}
			}
			value := nativeContextEntry(t, directory, "revision", 1)
			if jsondoc.Get(value, "reason") != nil || jsondoc.Get(value, "choice") != "approve" || jsondoc.Get(value, "remedy") != "revise" || jsondoc.Get(value, "category") != "ORACLE" || !jsondoc.ValuesEqual(jsondoc.Get(value, "affectedCases"), []any{json.Number("2")}) {
				t.Fatal("current original revision meaning or scope changed", value)
			}
		})
	}
}

// comparedText joins the lines that a comparison shows for one version.
func comparedText(change any, version string) string {
	return nativeContextText(map[string]any{"lines": jsondoc.Get(jsondoc.Get(change, version), "lines")})
}

func TestNativeObservationComparisonUsesOriginalGateRanges(t *testing.T) {
	workspace, newJob := nativePathsFixture(t)
	provider := vcs.New(workspace, nil)
	paths := []string{"app.go", "developer_test.txt", "qa-owned.md"}
	commit := func(label string) string {
		t.Helper()
		for _, path := range paths {
			if err := os.WriteFile(filepath.Join(workspace, path), []byte(path+": "+label+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		if err := provider.Track(paths); err != nil {
			t.Fatal(err)
		}
		if err := provider.Commit(label, "HEAD"); err != nil {
			t.Fatal(err)
		}
		snapshot, err := provider.Resolve()
		if err != nil {
			t.Fatal(err)
		}
		return snapshot
	}
	base, previous, current := commit("original base"), commit("approved candidate"), commit("current candidate")
	directory := newJob("observation", "app.go")
	value, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	request := jsondoc.Object(value)
	ref := jsondoc.Object(jsondoc.Get(jsondoc.Get(request, "engine"), "workerMaterial"))
	ref["actionId"] = "issued-observation"
	material := worker.Material{Input: workflow.WorkerInput{VCS: "git", Handler: "engine.validation.observation.v3", Pending: workflow.PendingAction{ActionID: "issued-observation"}, Validation: &workflow.ValidationInput{
		Workspace: &workflow.NativeResource{Path: workspace}, Observation: &workflow.ObservationInput{GateImpacts: []workflow.ObservationGateImpact{
			{Gate: "without-range"},
			{Gate: "quality", Previous: qa.ValidationCandidate{Identity: previous}, Range: &workflow.GateInput{Gate: "quality", BaseSnapshot: base, Candidate: qa.ValidationCandidate{Identity: current}, TestOwnedPaths: []string{"qa-owned.md"}, Slices: []workflow.SliceComparison{{SliceID: "child", BaseSnapshot: previous, Snapshot: current}}}},
		}},
	}}}
	if err := writeAtomicJSON(jsondoc.Text(ref["path"]), material); err != nil {
		t.Fatal(err)
	}
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
		t.Fatal(err)
	}
	comparison := nativeContextRPC(t, directory, map[string]any{"action": "comparison", "section": "gateImpacts", "entry": 2})
	for _, selected := range []struct {
		changes []any
		before  string
	}{
		{jsondoc.List(comparison["changes"]), "original base"},
		{jsondoc.List(comparison["changesSincePrevious"]), "approved candidate"},
		{jsondoc.List(jsondoc.Get(jsondoc.List(comparison["slices"])[0], "changes")), "approved candidate"},
	} {
		if len(selected.changes) != 3 {
			t.Fatal("original comparison omitted a path", selected.changes)
		}
		for _, change := range selected.changes {
			path := jsondoc.Text(jsondoc.Get(change, "path"))
			if path == "qa-owned.md" {
				if jsondoc.Get(change, "testOwned") != true || jsondoc.Get(change, "before") != nil || jsondoc.Get(change, "after") != nil {
					t.Fatal("comparison exposed QA-owned original content", change)
				}
				continue
			}
			if comparedText(change, "before") != path+": "+selected.before+"\n" || comparedText(change, "after") != path+": current candidate\n" || intOf(jsondoc.Get(jsondoc.Get(change, "before"), "read")) < 1 || intOf(jsondoc.Get(jsondoc.Get(change, "after"), "read")) < 1 {
				t.Fatal("comparison lost original candidate bytes or their published reads", change)
			}
		}
	}
	facts, err := nativeToolFacts(directory, readNativeRequest)
	if err != nil || len(facts) != 6 {
		t.Fatal("native comparison did not publish each original version once", len(facts), err)
	}
	for _, fact := range facts {
		if fact.Kind != "read" || len(fact.Paths) != 1 || fact.Paths[0] == "qa-owned.md" || fact.Action != "issued-observation" {
			t.Fatal("native comparison evidence changed source or admitted QA-owned content", fact)
		}
	}
	tools, err := newNativeWorkspaceTools(directory, ExecutionServices{AdmitWorkspace: nativeToolAdmission})
	if err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []struct{ arguments, message string }{
		{`{"action":"comparison"}`, "section：缺少。"},
		{`{"action":"comparison","section":"gateImpacts","entry":0}`, "entry：不能填 0。"},
		{`{"action":"comparison","section":"gateImpacts","entry":1}`, "selected gate impact has no original approved candidate"},
		{`{"action":"comparison","section":"gateImpacts","entry":3}`, "gateImpacts 共 2 项"},
		{`{"action":"comparison","section":"gateImpacts","entry":2,"snapshot":"unissued"}`, "snapshot：这里没有这个字段，请删除。"},
	} {
		if _, err := tools.invoke(nativeWorkspaceTool, json.RawMessage(invalid.arguments)); err == nil || !strings.Contains(err.Error(), invalid.message) {
			t.Fatal("unissued comparison was not refused", invalid.arguments, err)
		}
	}
	if after, err := nativeToolFacts(directory, readNativeRequest); err != nil || !reflect.DeepEqual(after, facts) {
		t.Fatal("invalid comparison changed the original source facts", err)
	}
}

func TestNativeObservationScopeComparisonUsesApprovedCandidate(t *testing.T) {
	workspace, newJob := nativePathsFixture(t)
	provider := vcs.New(workspace, nil)
	commit := func(label string) string {
		t.Helper()
		for _, path := range []string{"app.go", "developer_test.txt"} {
			if err := os.WriteFile(filepath.Join(workspace, path), []byte(path+": "+label+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		if err := provider.Track([]string{"app.go", "developer_test.txt"}); err != nil {
			t.Fatal(err)
		}
		if err := provider.Commit(label, "HEAD"); err != nil {
			t.Fatal(err)
		}
		candidate, err := provider.Resolve()
		if err != nil {
			t.Fatal(err)
		}
		return candidate
	}
	_ = commit("original project")
	previous, current := commit("approved QA candidate"), commit("current QA candidate")
	directory := newJob("observation-scope", "app.go")
	requestValue, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	request := jsondoc.Object(requestValue)
	ref := jsondoc.Object(jsondoc.Get(jsondoc.Get(request, "engine"), "workerMaterial"))
	ref["actionId"] = "issued-scope"
	input := workflow.WorkerInput{VCS: "git", Handler: "engine.validation.observation.v3", Pending: workflow.PendingAction{ActionID: "issued-scope"}, Validation: &workflow.ValidationInput{Workspace: &workflow.NativeResource{Path: workspace}, Observation: &workflow.ObservationInput{Candidate: qa.ValidationCandidate{Identity: current}, Scopes: []workflow.ObservationScope{
		{Mode: qa.ReviewWhitebox},
		{Mode: qa.ReviewBlackbox, BaselineCandidate: &qa.ValidationCandidate{Identity: previous}, Baseline: &workflow.ValidationTarget{Execution: &qa.ExecutionReport{Records: []qa.ExecutionRecord{{CaseID: "original", Result: qa.ExecutedPass, Comparison: "original accepted oracle"}}}}},
	}}}}
	input.InputCodec, input.OutputCodec, input.Provider, input.Pending.AttemptID = workflow.WorkerInputCodec, worker.OutputCodec, "codex", "original-attempt"
	input.RequirementDocument = requirement.FrozenRequirementProjection{Content: "Choose affected approved cases using actual candidate changes and original PASS evidence."}
	material, err := worker.Render(input, prompts.PromptCatalog{Actions: []prompts.PromptDefinition{{ID: "validation-observation", Content: "Judge the affected scope from original facts."}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	request["read_only"] = material.ReadOnly
	if err := writeAtomicJSON(jsondoc.Text(ref["path"]), material); err != nil {
		t.Fatal(err)
	}
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
		t.Fatal(err)
	}
	tools, err := newNativeWorkspaceTools(directory, ExecutionServices{AdmitWorkspace: nativeToolAdmission})
	if err != nil {
		t.Fatal(err)
	}
	schema, err := tools.projectedSchemas(nil)
	raw, _ := json.Marshal(schema)
	if err != nil || !bytes.Contains(raw, []byte(`"comparison"`)) {
		t.Fatal("QA-only scope lacks its declared comparison", string(raw))
	}
	if bytes.Contains(raw, []byte(previous)) || bytes.Contains(raw, []byte(current)) {
		t.Fatal("schema hides candidate payload")
	}
	scopeValue := jsondoc.Object(nativeContextEntry(t, directory, "scopes", 2))
	if scopeValue["hasNativeComparison"] != true || jsondoc.Get(scopeValue["comparison"], "section") != "scopes" || intOf(jsondoc.Get(scopeValue["comparison"], "entry")) != 2 {
		t.Fatal("scope lost original comparison selection")
	}
	comparison := nativeContextRPC(t, directory, map[string]any{"action": "comparison", "section": "scopes", "entry": 2})
	changes := jsondoc.List(comparison["changes"])
	if len(changes) != 2 || comparison["changesSincePrevious"] != nil || comparison["slices"] != nil {
		t.Fatal("scope comparison used a gate range or omitted an original path", comparison)
	}
	for _, change := range changes {
		path := jsondoc.Text(jsondoc.Get(change, "path"))
		if comparedText(change, "before") != path+": approved QA candidate\n" || comparedText(change, "after") != path+": current QA candidate\n" || intOf(jsondoc.Get(jsondoc.Get(change, "before"), "read")) < 1 || intOf(jsondoc.Get(jsondoc.Get(change, "after"), "read")) < 1 {
			t.Fatal("scope lost original approved-to-current bytes or physical source", change)
		}
	}
	facts, err := nativeToolFacts(directory, readNativeRequest)
	if err != nil || len(facts) != 4 {
		t.Fatal("comparison did not persist original source evidence", len(facts), err)
	}
	for i, fact := range facts {
		if fact.Action != "issued-scope" || fact.Workspace != resolveNativePath(workspace) {
			t.Fatal("scope fact changed its original source owner")
		}
		label := "current QA candidate"
		if i%2 == 0 {
			label = "approved QA candidate"
		}
		if fact.Kind != "read" || len(fact.Paths) != 1 || string(fact.Content) != fact.Paths[0]+": "+label+"\n" {
			t.Fatal("scope comparison source fact differs from original Git bytes")
		}
	}
	reopened, err := newNativeWorkspaceTools(directory, ExecutionServices{AdmitWorkspace: nativeToolAdmission})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(reopened.facts, facts) {
		t.Fatal("reopening lost original comparison evidence")
	}
	for _, arguments := range []string{
		`{"action":"comparison","section":"scopes","entry":1}`,
		`{"action":"comparison","section":"scopes","entry":3}`,
		`{"action":"comparison","section":"gateImpacts","entry":2}`,
		`{"action":"comparison","section":"unissued","entry":2}`,
		`{"action":"comparison","section":"scopes","entry":2,"snapshot":"unissued"}`,
		`{"action":"comparison","section":"scopes","entry":2,"base":"unissued"}`,
	} {
		if _, err := reopened.invoke(nativeWorkspaceTool, json.RawMessage(arguments)); err == nil {
			t.Fatal("unissued scope/candidate was admitted", arguments)
		}
	}
	projected := material.Input
	validation := *projected.Validation
	observation := *validation.Observation
	observation.Candidate.Identity = ""
	validation.Observation, projected.Validation = &observation, &validation
	reopened.services.AdmitWorkspace = func(directory string, request map[string]any) (worker.WorkspaceAccess, error) {
		access, err := nativeToolAdmission(directory, request)
		if err != nil {
			return access, err
		}
		issuedContext := access.Context
		access.Context = func() (worker.Material, *workflow.WorkerInput, error) {
			issued, _, err := issuedContext()
			return issued, &projected, err
		}
		return access, nil
	}
	if _, err := reopened.invoke(nativeWorkspaceTool, json.RawMessage(`{"action":"comparison","section":"scopes","entry":2}`)); err == nil || err.Error() != "action has no issued native comparison" {
		t.Fatal("scope comparison did not reject a missing current candidate", err)
	}
	if after, err := nativeToolFacts(directory, readNativeRequest); err != nil || !reflect.DeepEqual(after, facts) {
		t.Fatal("invalid comparison changed original source evidence", err)
	}
	request["workspace"] = t.TempDir()
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
		t.Fatal(err)
	}
	if _, err := newNativeWorkspaceTools(directory, ExecutionServices{AdmitWorkspace: nativeToolAdmission}); err == nil {
		t.Fatal("persisted scope evidence was admitted under a different native workspace source")
	}
}
