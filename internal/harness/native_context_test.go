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

	"formal-gates/internal/engine/coverage"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/prompts"
	"formal-gates/internal/requirement"
)

func nativeContextFixture(t *testing.T, input protocol.WorkerInput) (string, string) {
	t.Helper()
	directory, workspace := nativeToolFixture(t)
	requestValue, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	request := objectOrEmpty(requestValue)
	input.Pending.ActionID = "issued-action"
	if input.Validation != nil {
		input.Validation.Workspace = &protocol.NativeResource{Path: workspace}
	}
	path := textOf(getOf(getOf(getOf(request, "engine"), "workerMaterial"), "path"))
	if err := writeAtomicJSON(path, worker.Material{Input: input}); err != nil {
		t.Fatal(err)
	}
	return directory, workspace
}

func nativeContextRPC(t *testing.T, directory string, arguments map[string]any) map[string]any {
	t.Helper()
	frame, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": nativeWorkspaceTool, "arguments": arguments}})
	if err != nil {
		t.Fatal(err)
	}
	var out, errout bytes.Buffer
	if code := NativeTools(directory, bytes.NewReader(frame), &out, &errout, ExecutionServices{Admit: nativeToolAdmission}); code != 0 {
		t.Fatal(errout.String())
	}
	reply, err := decodeNativeJSON(out.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	result := getOf(reply, "result")
	if getOf(result, "isError") != false {
		t.Fatal("issued context read failed", result)
	}
	value, err := decodeNativeJSON([]byte(textOf(getOf(listOf(getOf(result, "content"))[0], "text"))))
	if err != nil {
		t.Fatal(err)
	}
	return objectOrEmpty(value)
}

func TestNativeContextKeepsOriginalCaseSelectionsAndPublishedBytes(t *testing.T) {
	input := protocol.WorkerInput{Handler: "engine.qa.execution.v4", Validation: &protocol.ValidationInput{
		Manifest: coverage.AcceptanceManifest{Binding: coverage.ManifestBinding{ReviewKind: coverage.ReviewBlackbox},
			Cases: []coverage.AcceptanceCase{
				{CaseID: "completed", Oracle: "completed-case-private"},
				{CaseID: "pending", Mode: coverage.CaseBlackbox, SharedSteps: []string{"prepare"}, PublicEntry: "sample --empty", Preconditions: "built sample", Steps: "pass an empty argument", Oracle: "原始 oracle: 空参数保持为空"},
				{CaseID: "unassigned", Oracle: "unassigned-case-private"},
			}, SharedSteps: []coverage.SharedStep{{ID: "unused", Procedure: "unused-preparation-private"}, {ID: "prepare", Procedure: "original shared preparation", Operations: []coverage.Operation{{Kind: coverage.OperationArgv, Argv: []string{"sample", "", "two words"}, Stdin: "原始输入\r\n"}}}},
		}, RequiredCases: []string{"pending"}, PendingCases: []string{"pending"}, CommandCases: []string{"pending"}, CommandSources: []string{"case:pending"},
	}}
	directory, workspace := nativeContextFixture(t, input)
	index := nativeContextRPC(t, directory, map[string]any{"action": "context"})
	for _, name := range []string{"cases", "sharedSteps"} {
		found := false
		for _, section := range listOf(index["sections"]) {
			if getOf(section, "section") == name {
				entries := listOf(getOf(section, "entries"))
				found = len(entries) == 1 && intOf(entries[0]) == 2 && intOf(getOf(section, "count")) == 1
			}
		}
		if !found {
			t.Fatal("current execution lost its original sparse selection", name, index)
		}
	}
	read := nativeContextRPC(t, directory, map[string]any{"action": "context", "section": "cases", "entry": 2})
	var original []string
	for _, line := range listOf(read["lines"]) {
		original = append(original, textOf(line))
	}
	body := strings.Join(original, "")
	preparation := nativeContextRPC(t, directory, map[string]any{"action": "context", "section": "sharedSteps", "entry": 2})
	var preparationLines []string
	for _, line := range listOf(preparation["lines"]) {
		preparationLines = append(preparationLines, textOf(line))
	}
	prepared, err := decodeNativeJSON([]byte(strings.Join(preparationLines, "")))
	if err != nil || getOf(prepared, "procedure") != "original shared preparation" {
		t.Fatal("shared preparation original text changed", prepared, err)
	}
	operation := listOf(getOf(prepared, "operations"))[0]
	if !valuesEqual(getOf(operation, "argv"), []any{"sample", "", "two words"}) || getOf(operation, "stdin") != "原始输入\r\n" {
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
	repeated := nativeContextRPC(t, directory, map[string]any{"action": "context", "section": "cases", "entry": 2, "from": 2, "to": 2})
	if !valuesEqual(repeated["lines"], []any{original[1]}) {
		t.Fatal("reopened context did not return original line bytes", repeated)
	}
	facts, err := nativeToolFacts(directory)
	if err != nil || len(facts) != 3 {
		t.Fatal("context reads did not use the original published-fact owner", len(facts), err)
	}
	published := []string{body, strings.Join(preparationLines, ""), body}
	for i, fact := range facts {
		if fact.Kind != "context" || len(fact.Paths) != 0 || string(fact.Content) != published[i] || fact.Action != "issued-action" {
			t.Fatal("context fact changed its bytes, source, or physical authority", fact)
		}
	}
	tools, err := newNativeWorkspaceTools(directory, ExecutionServices{Admit: nativeToolAdmission})
	if err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []struct{ arguments, message string }{
		{`{"action":"context","section":"cases","entry":1}`, "select an original available context entry"},
		{`{"action":"context","section":"input"}`, "select a context section available to this issued role"},
		{`{"action":"context","section":"cases","entry":2,"from":1,"to":999}`, "context line range is outside the original entry"},
		{`{"action":"context","entry":2}`, "select a context section before an entry or line range"},
		{fmt.Sprintf(`{"action":"replace","read":%v,"from":1,"to":1,"content":"unbound edit"}`, read["read"]), "select an original published read fact"},
	} {
		if _, err := tools.invoke(nativeWorkspaceTool, json.RawMessage(invalid.arguments)); err == nil || err.Error() != invalid.message {
			t.Fatal("context boundary returned the wrong refusal", invalid.arguments, err)
		}
	}
	if current, err := nativeToolFacts(directory); err != nil || !reflect.DeepEqual(current, facts) {
		t.Fatal("rejected context selections changed published facts", err)
	}
}

func TestNativeContextPaginatesOriginalBusinessText(t *testing.T) {
	owners := map[string]string{}
	for i := range 180 {
		owners[fmt.Sprintf("AC-%03d", i+1)] = "slice-original"
	}
	directory, _ := nativeContextFixture(t, protocol.WorkerInput{Scope: &protocol.WorkerScope{Owner: "slice-original", AcceptanceOwners: owners}})
	first := nativeContextRPC(t, directory, map[string]any{"action": "context", "section": "scope"})
	if intOf(first["from"]) != 1 || intOf(first["to"]) != 120 || len(listOf(first["lines"])) != 120 || intOf(first["totalLines"]) <= 120 {
		t.Fatal("default business read was not a bounded first page", first)
	}
	last := nativeContextRPC(t, directory, map[string]any{"action": "context", "section": "scope", "from": 121, "to": first["totalLines"]})
	var lines []string
	for _, page := range []map[string]any{first, last} {
		for _, line := range listOf(page["lines"]) {
			lines = append(lines, textOf(line))
		}
	}
	var scope protocol.WorkerScope
	if err := json.Unmarshal([]byte(strings.Join(lines, "")), &scope); err != nil || !reflect.DeepEqual(scope.AcceptanceOwners, owners) || scope.Owner != "slice-original" {
		t.Fatal("paged business text lost original values", err)
	}
}

func TestNativeContextPreservesRoleBoundariesAndRevisionReasons(t *testing.T) {
	for _, role := range []string{"engine.qa.design.v6", "engine.gate.v3"} {
		t.Run(role, func(t *testing.T) {
			input := protocol.WorkerInput{Handler: role, WorkspaceFiles: []string{"production-private.go"}, ImplementationChanges: []vcs.Change{{Path: "production-private.go"}}, Validation: &protocol.ValidationInput{
				Manifest:      coverage.AcceptanceManifest{Binding: coverage.ManifestBinding{ReviewKind: coverage.ReviewBlackbox}, Cases: []coverage.AcceptanceCase{{CaseID: "unchanged", Oracle: "existing oracle stays"}, {CaseID: "revise", Oracle: "original revision oracle"}}},
				AffectedCases: []string{"revise"}, RevisionInstruction: &protocol.QARevisionInstruction{
					Request:  protocol.ValidationRequest{Kind: "CASE_EXECUTABILITY", Category: "ORACLE", AffectedCases: []string{"revise"}, Obligations: []string{"preserve the successful case"}, Remedies: []string{"revise"}},
					Decision: protocol.RecordedDecision{Validation: &protocol.ValidationDecision{Reason: "原始修订原因: 补足空输入的判断", Remedy: "revise", Obligations: []string{"preserve the successful case"}}},
				},
			}}
			if role == "engine.gate.v3" {
				input.Validation.Gate = &protocol.GateInput{Gate: "quality", Batches: []protocol.DevelopmentBatch{{Deliverable: "review the production boundary"}}}
			}
			directory, _ := nativeContextFixture(t, input)
			tools, err := newNativeWorkspaceTools(directory, ExecutionServices{Admit: nativeToolAdmission})
			if err != nil {
				t.Fatal(err)
			}
			schema, err := json.Marshal(tools.schemas())
			if err != nil || bytes.Contains(schema, []byte("original revision oracle")) || bytes.Contains(schema, []byte("production-private.go")) || bytes.Contains(schema, []byte("原始修订原因")) {
				t.Fatal("tool schema carried business original text", err)
			}
			for _, section := range []string{"input", "binding", "execution", "workspace"} {
				arguments, _ := json.Marshal(map[string]any{"action": "context", "section": section})
				if _, err := tools.invoke(nativeWorkspaceTool, arguments); err == nil || err.Error() != "select a context section available to this issued role" {
					t.Fatal("internal context selection did not retain its refusal", section, err)
				}
			}
			if role == "engine.gate.v3" {
				for _, section := range []string{"cases", "sharedSteps", "coverage", "revision", "calls", "facts"} {
					arguments, _ := json.Marshal(map[string]any{"action": "context", "section": section})
					if _, err := tools.invoke(nativeWorkspaceTool, arguments); err == nil || err.Error() != "select a context section available to this issued role" {
						t.Fatal("gate received QA business content", section, err)
					}
				}
				return
			}
			for _, section := range []string{"changes", "files"} {
				arguments, _ := json.Marshal(map[string]any{"action": "context", "section": section})
				if _, err := tools.invoke(nativeWorkspaceTool, arguments); err == nil || err.Error() != "select a context section available to this issued role" {
					t.Fatal("blackbox received implementation context", section, err)
				}
			}
			revision := nativeContextRPC(t, directory, map[string]any{"action": "context", "section": "revision"})
			var lines []string
			for _, line := range listOf(revision["lines"]) {
				lines = append(lines, textOf(line))
			}
			value, err := decodeNativeJSON([]byte(strings.Join(lines, "")))
			if err != nil || getOf(value, "reason") != input.Validation.RevisionInstruction.Decision.Validation.Reason || getOf(value, "category") != "ORACLE" || !valuesEqual(getOf(value, "affectedCases"), []any{json.Number("2")}) {
				t.Fatal("current original revision meaning or scope changed", value, err)
			}
		})
	}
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
		if err := provider.Commit(label); err != nil {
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
	request := objectOrEmpty(value)
	ref := objectOrEmpty(getOf(getOf(request, "engine"), "workerMaterial"))
	ref["actionId"] = "issued-observation"
	material := worker.Material{Input: protocol.WorkerInput{VCS: "git", Handler: "engine.validation.observation.v2", Pending: protocol.PendingAction{ActionID: "issued-observation"}, Validation: &protocol.ValidationInput{
		Workspace: &protocol.NativeResource{Path: workspace}, Observation: &protocol.ObservationInput{GateImpacts: []protocol.ObservationGateImpact{
			{Gate: "without-range"},
			{Gate: "quality", Previous: coverage.ValidationCandidate{Identity: previous}, Range: &protocol.GateInput{Gate: "quality", BaseSnapshot: base, Candidate: coverage.ValidationCandidate{Identity: current}, TestOwnedPaths: []string{"qa-owned.md"}, Slices: []protocol.SliceComparison{{SliceID: "child", BaseSnapshot: previous, Snapshot: current}}}},
		}},
	}}}
	if err := writeAtomicJSON(textOf(ref["path"]), material); err != nil {
		t.Fatal(err)
	}
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
		t.Fatal(err)
	}
	comparison := nativeContextRPC(t, directory, map[string]any{"action": "comparison", "entry": 2})
	for _, selected := range []struct {
		changes []any
		before  string
	}{
		{listOf(comparison["changes"]), "original base"},
		{listOf(comparison["changesSincePrevious"]), "approved candidate"},
		{listOf(getOf(listOf(comparison["slices"])[0], "changes")), "approved candidate"},
	} {
		if len(selected.changes) != 3 {
			t.Fatal("original comparison omitted a path", selected.changes)
		}
		for _, change := range selected.changes {
			path := textOf(getOf(change, "path"))
			if path == "qa-owned.md" {
				if getOf(change, "testOwned") != true || getOf(change, "before") != nil || getOf(change, "after") != nil || getOf(change, "beforeRead") != nil || getOf(change, "afterRead") != nil {
					t.Fatal("comparison exposed QA-owned original content", change)
				}
				continue
			}
			if getOf(change, "before") != path+": "+selected.before+"\n" || getOf(change, "after") != path+": current candidate\n" || intOf(getOf(change, "beforeRead")) < 1 || intOf(getOf(change, "afterRead")) < 1 {
				t.Fatal("comparison lost original candidate bytes or their published reads", change)
			}
		}
	}
	facts, err := nativeToolFacts(directory)
	if err != nil || len(facts) != 12 {
		t.Fatal("native comparison did not publish its original physical read facts", len(facts), err)
	}
	for i, fact := range facts {
		if fact.Kind != "read" || len(fact.Paths) != 1 || fact.Paths[0] == "qa-owned.md" || fact.Action != "issued-observation" {
			t.Fatal("native comparison evidence changed source or admitted QA-owned content", fact)
		}
		label := "current candidate"
		if i%2 == 0 {
			label = "approved candidate"
			if i < 4 {
				label = "original base"
			}
		}
		if string(fact.Content) != fact.Paths[0]+": "+label+"\n" {
			t.Fatal("comparison published different original bytes", fact)
		}
	}
	tools, err := newNativeWorkspaceTools(directory, ExecutionServices{Admit: nativeToolAdmission})
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range []int{0, 1, 3} {
		arguments, _ := json.Marshal(map[string]any{"action": "comparison", "entry": entry})
		if _, err := tools.invoke(nativeWorkspaceTool, arguments); err == nil || err.Error() != "select an original gate impact with an issued native comparison" {
			t.Fatal("unissued comparison did not retain its exact refusal", entry, err)
		}
	}
	if _, err := tools.invoke(nativeWorkspaceTool, json.RawMessage(`{"action":"comparison","entry":2,"snapshot":"unissued"}`)); err == nil || err.Error() != `json: unknown field "snapshot"` {
		t.Fatal("comparison admitted a model-authored native version", err)
	}
	if after, err := nativeToolFacts(directory); err != nil || !reflect.DeepEqual(after, facts) {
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
		if err := provider.Commit(label); err != nil {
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
	request := objectOrEmpty(requestValue)
	ref := objectOrEmpty(getOf(getOf(request, "engine"), "workerMaterial"))
	ref["actionId"] = "issued-scope"
	input := protocol.WorkerInput{VCS: "git", Handler: "engine.validation.observation.v2", Pending: protocol.PendingAction{ActionID: "issued-scope"}, Validation: &protocol.ValidationInput{Workspace: &protocol.NativeResource{Path: workspace}, Observation: &protocol.ObservationInput{Candidate: coverage.ValidationCandidate{Identity: current}, Scopes: []protocol.ObservationScope{
		{Mode: coverage.ReviewWhitebox},
		{Mode: coverage.ReviewBlackbox, BaselineCandidate: &coverage.ValidationCandidate{Identity: previous}, Baseline: &protocol.ValidationTarget{Execution: &coverage.ExecutionReport{Records: []coverage.ExecutionRecord{{CaseID: "original", Result: coverage.ExecutedPass, Comparison: "original accepted oracle"}}}}},
	}}}}
	input.InputCodec, input.OutputCodec, input.Provider, input.Pending.AttemptID = protocol.WorkerInputCodec, worker.OutputCodec, "codex", "original-attempt"
	input.RequirementDocument = requirement.FrozenRequirementProjection{Content: "Choose affected approved cases using actual candidate changes and original PASS evidence."}
	material, err := worker.Render(input, prompts.PromptCatalog{Actions: []prompts.PromptDefinition{{ID: "validation-observation", Content: "Judge the affected scope from original facts."}}})
	if err != nil {
		t.Fatal(err)
	}
	request["read_only"], request["schema"] = material.ReadOnly, material.ResultSchema
	if err := writeAtomicJSON(textOf(ref["path"]), material); err != nil {
		t.Fatal(err)
	}
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
		t.Fatal(err)
	}
	tools, err := newNativeWorkspaceTools(directory, ExecutionServices{Admit: nativeToolAdmission})
	if err != nil {
		t.Fatal(err)
	}
	schema := tools.schemas()
	raw, _ := json.Marshal(schema)
	if !bytes.Contains(raw, []byte(`"const":"comparison"`)) || !bytes.Contains(raw, []byte(`"enum":["scopes"]`)) {
		t.Fatal("QA-only scope lacks its declared comparison", string(raw))
	}
	if bytes.Contains(raw, []byte(previous)) || bytes.Contains(raw, []byte(current)) {
		t.Fatal("schema hides candidate payload")
	}
	scope := nativeContextRPC(t, directory, map[string]any{"action": "context", "section": "scopes", "entry": 2})
	lines := []string{}
	for _, line := range listOf(scope["lines"]) {
		lines = append(lines, textOf(line))
	}
	scopeRaw, err := decodeNativeJSON([]byte(strings.Join(lines, "")))
	if err != nil {
		t.Fatal(err)
	}
	scopeValue := objectOrEmpty(scopeRaw)
	if scopeValue["hasNativeComparison"] != true || getOf(scopeValue["comparison"], "section") != "scopes" || intOf(getOf(scopeValue["comparison"], "entry")) != 2 {
		t.Fatal("scope lost original comparison selection")
	}
	comparison := nativeContextRPC(t, directory, map[string]any{"action": "comparison", "section": "scopes", "entry": 2})
	changes := listOf(comparison["changes"])
	if len(changes) != 2 || comparison["changesSincePrevious"] != nil || comparison["slices"] != nil {
		t.Fatal("scope comparison used a gate range or omitted an original path", comparison)
	}
	for _, change := range changes {
		path := textOf(getOf(change, "path"))
		if getOf(change, "before") != path+": approved QA candidate\n" || getOf(change, "after") != path+": current QA candidate\n" || intOf(getOf(change, "beforeRead")) < 1 || intOf(getOf(change, "afterRead")) < 1 {
			t.Fatal("scope lost original approved-to-current bytes or physical source", change)
		}
	}
	facts, err := nativeToolFacts(directory)
	if err != nil || len(facts) != 5 {
		t.Fatal("context and comparison did not persist original source evidence", len(facts), err)
	}
	for i, fact := range facts {
		if fact.Action != "issued-scope" || fact.Workspace != resolveNativePath(workspace) {
			t.Fatal("scope fact changed its original source owner")
		}
		if i == 0 {
			if fact.Kind != "context" || len(fact.Paths) != 0 {
				t.Fatal("scope context granted physical authority")
			}
			continue
		}
		label := "current QA candidate"
		if i%2 == 1 {
			label = "approved QA candidate"
		}
		if fact.Kind != "read" || len(fact.Paths) != 1 || string(fact.Content) != fact.Paths[0]+": "+label+"\n" {
			t.Fatal("scope comparison source fact differs from original Git bytes")
		}
	}
	reopened, err := newNativeWorkspaceTools(directory, ExecutionServices{Admit: nativeToolAdmission})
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
	if after, err := nativeToolFacts(directory); err != nil || !reflect.DeepEqual(after, facts) {
		t.Fatal("invalid comparison changed original source evidence", err)
	}
	reopened.material.Input.Validation.Observation.Candidate.Identity = ""
	if _, err := reopened.invoke(nativeWorkspaceTool, json.RawMessage(`{"action":"comparison","section":"scopes","entry":2}`)); err == nil {
		t.Fatal("scope comparison guessed a missing current candidate")
	}
	request["workspace"] = t.TempDir()
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
		t.Fatal(err)
	}
	if _, err := newNativeWorkspaceTools(directory, ExecutionServices{Admit: nativeToolAdmission}); err == nil {
		t.Fatal("persisted scope evidence was admitted under a different native workspace source")
	}
}
