package workflow

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/requirement"
)

func TestRequirementRevisionRefreshesQADesignPoints(t *testing.T) {
	for _, recovered := range []bool{false, true} {
		name := "new revision"
		if recovered {
			name = "reopened draft"
		}
		t.Run(name, func(t *testing.T) {
			mode := qa.ReviewBlackbox
			state := &State{RunID: "test-run", SelectedGates: []string{"blackbox"}, Validation: &Validation{
				RequirementRevision: "before", Sets: map[qa.ReviewKind]*CaseSet{},
				Document: requirement.FrozenRequirementProjection{Requirements: []requirement.FrozenRequirement{{ID: "REQ-001", AcceptanceConditions: []requirement.FrozenAcceptanceCondition{
					{ID: "AC-001", Text: "Observe native cancellation and trace its platform"},
					{ID: "AC-002", Text: "Report invalid arguments"},
				}}}},
			}}
			points, _ := state.coveragePoints()
			boundaryCase := func(id, steps string) qa.AcceptanceCase {
				return qa.AcceptanceCase{CaseID: id, Scenario: "BOUNDARY", PublicEntry: "the public command", Preconditions: "ready", Steps: steps, Oracle: "observe the documented result"}
			}
			manifest := qa.AcceptanceManifest{
				Binding: state.manifestBinding(mode, state.coverageContract(nil).RequiredSources.Binding),
				Sources: []string{"REQ-001"}, Points: points,
				Cases: []qa.AcceptanceCase{boundaryCase("native", "Cancel the open request"), boundaryCase("trace", "Trace the platform"), boundaryCase("arguments", "Pass an invalid argument")},
				Edges: []qa.CoverageEdge{
					{ReviewKind: mode, SourceID: "REQ-001", PointID: "AC-001", CaseID: "native"},
					{ReviewKind: mode, SourceID: "REQ-001", PointID: "AC-001", CaseID: "trace"},
					{ReviewKind: mode, SourceID: "REQ-001", PointID: "AC-002", CaseID: "arguments"},
				},
			}
			review := qa.ReviewResult{Binding: manifest.Binding, CaseDecisions: []qa.ReviewDecision{
				{ID: "native", Status: qa.StatusPass}, {ID: "trace", Status: qa.StatusPass}, {ID: "arguments", Status: qa.StatusPass},
			}}
			set := &CaseSet{Manifest: manifest, Status: validationFrozen, Version: manifest.Version(), Review: &review, ReviewHistory: []qa.CaseReviewEvidence{{Manifest: manifest, Review: review}}}
			state.Validation.Sets[mode] = set
			state.Validation.RequirementRevision = "after"
			state.Validation.Document.Requirements[0].AcceptanceConditions[0].Text = "Observe native cancellation"
			engine := &Engine{cfg: Config{Definition: compiledCanonicalWorkflow(t)}}
			confirmed := ConfirmedRevision{Revision: "after", Impact: &RequirementImpact{ChangedPoints: []string{"AC-001"}}}
			state.RequirementRevisions = append(state.RequirementRevisions, confirmed)
			engine.invalidateValidationWork(state, confirmed, "")
			if recovered {
				set.Manifest.Binding = state.manifestBinding(mode, state.coverageContract(nil).RequiredSources.Binding)
				set.Version = set.Manifest.Version()
				data, err := json.Marshal(state)
				if err != nil {
					t.Fatal(err)
				}
				state = &State{}
				if err := json.Unmarshal(data, state); err != nil {
					t.Fatal(err)
				}
				set = state.Validation.Sets[mode]
			}

			if !state.carryCaseBindings() || state.carryCaseBindings() {
				t.Fatal("confirmed QA projection must change exactly once")
			}
			if set.Status != validationDraft || set.Review != nil || !slices.Equal(set.AffectedCases, []string{"native", "trace"}) {
				t.Fatalf("changed point did not reopen exactly its cases: %s %v", set.Status, set.AffectedCases)
			}
			if !reflect.DeepEqual(set.ReviewHistory[0].Manifest, manifest) || !slices.Equal(set.Manifest.Edges, manifest.Edges) {
				t.Fatal("reprojection rewrote historical review evidence or unchanged coverage relations")
			}
			if got := state.carriedCaseReview(mode).CaseDecisions; len(got) != 1 || got[0].ID != "arguments" {
				t.Fatalf("changed approval was inherited or unchanged approval was lost: %v", got)
			}

			cd := engine.cfg.Definition
			task := pipelineTask(cd, definition.HandlerQADesign, state.nextDesignScope(mode, cd))
			binding := WorkBinding{Task: task, RequirementRevision: "after"}
			state.DispatchBindings = map[string]WorkBinding{"design": binding}
			input := state.validationInputFixture(PendingAction{ActionID: "design", Task: task}, cd)
			if input.Manifest.Points[0].ObservableBehavior != "Observe native cancellation" {
				t.Fatalf("signed design received stale requirements: %v", input.Manifest.Points)
			}
			if input.ReviewedDesignDigest != "" {
				t.Fatal("a review of the previous requirement was applied to the new binding")
			}
			change := qa.QADesignChange{RemoveCases: []string{"trace"}}
			updated, err := qa.MergeQADesign(input.Manifest, qa.AcceptanceManifest{Binding: input.Manifest.Binding}, change, input.Manifest.DesignDigest())
			if err != nil {
				t.Fatal(err)
			}
			record := WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: "design", Outcome: OutcomePass, Validation: &ValidationResult{Binding: binding, Status: OutcomePass, Manifest: &updated, DesignChange: &change}}}
			if err := engine.acceptValidationResult(state, record, 1); err != nil {
				t.Fatalf("valid one-case removal was rejected: %v", err)
			}
			accepted := state.Validation.Sets[mode]
			if accepted.Status != validationReview || len(accepted.Manifest.Cases) != 2 || accepted.Manifest.Cases[0].CaseID != "native" || accepted.Manifest.Cases[1].CaseID != "arguments" {
				t.Fatalf("accepted design lost preserved cases: %+v", accepted.Manifest.Cases)
			}
		})
	}
}

func TestRequirementRevisionProjectsAddedAndRemovedCoverage(t *testing.T) {
	blackbox, whitebox := qa.ReviewBlackbox, qa.ReviewWhitebox
	condition := func(id string) requirement.FrozenAcceptanceCondition {
		return requirement.FrozenAcceptanceCondition{ID: id, Text: "Observe " + id}
	}
	entry := func(id string, conditions ...string) requirement.FrozenRequirement {
		item := requirement.FrozenRequirement{ID: id}
		for _, point := range conditions {
			item.AcceptanceConditions = append(item.AcceptanceConditions, condition(point))
		}
		return item
	}
	state := &State{RunID: "test-run", SelectedGates: []string{"blackbox", "whitebox"}, Validation: &Validation{
		RequirementRevision: "before", Sets: map[qa.ReviewKind]*CaseSet{},
		Document: requirement.FrozenRequirementProjection{Requirements: []requirement.FrozenRequirement{
			entry("REQ-1", "AC-1"), entry("REQ-2", "AC-2"), entry("REQ-3", "AC-3"),
		}},
	}}
	points, _ := state.coveragePoints()
	set := func(mode qa.ReviewKind, indexes ...int) *CaseSet {
		m := qa.AcceptanceManifest{Binding: state.manifestBinding(mode, state.coverageContract(nil).RequiredSources.Binding)}
		for _, i := range indexes {
			source := state.Validation.Document.Requirements[i].ID
			point := points[i]
			m.Sources = append(m.Sources, source)
			m.Points = append(m.Points, point)
			item := qa.AcceptanceCase{CaseID: point.PointID, Scenario: "BOUNDARY", Oracle: point.Oracle}
			if mode == blackbox {
				item.PublicEntry, item.Preconditions, item.Steps = "the public command", "ready", "exercise "+point.PointID
			} else {
				item.TestRef = "source::" + point.PointID
			}
			m.Cases = append(m.Cases, item)
			m.Edges = append(m.Edges, qa.CoverageEdge{ReviewKind: mode, SourceID: source, PointID: point.PointID, CaseID: point.PointID})
		}
		return &CaseSet{Status: validationFrozen, Manifest: m, Version: m.Version()}
	}
	black, white := set(blackbox, 0, 1), set(whitebox, 2)
	state.Validation.Sets[blackbox], state.Validation.Sets[whitebox] = black, white
	state.Validation.RequirementRevision = "after"
	state.Validation.Document.Requirements = []requirement.FrozenRequirement{
		entry("REQ-1", "AC-1"), entry("REQ-3", "AC-3"), entry("REQ-4", "AC-4"),
	}
	if !state.carryCaseBindings() || state.carryCaseBindings() {
		t.Fatal("coverage revision did not settle in one projection")
	}
	for _, test := range []struct {
		set       *CaseSet
		source    string
		point     string
		affected  []string
		caseCount int
	}{
		{black, "REQ-1", "AC-1", []string{"AC-2"}, 2},
		{white, "REQ-3", "AC-3", nil, 1},
	} {
		m := test.set.Manifest
		if !slices.Equal(m.Sources, []string{test.source, "REQ-4"}) ||
			len(m.Points) != 2 || m.Points[0].PointID != test.point || m.Points[1].PointID != "AC-4" {
			t.Fatalf("manifest did not preserve its own scope and expose the newly confirmed point: %v, %v", m.Sources, m.Points)
		}
		if len(m.Edges) != 1 || m.Edges[0].PointID != test.point || len(m.Cases) != test.caseCount ||
			test.set.Status != validationDraft || !slices.Equal(test.set.AffectedCases, test.affected) {
			t.Fatalf("manifest fabricated a new relation or lost original work: %v, %v", m.Edges, test.set.AffectedCases)
		}
	}

	cd := compiledCanonicalWorkflow(t)
	task := pipelineTask(cd, definition.HandlerQADesign, state.nextDesignScope(blackbox, cd))
	binding := state.validationBinding(task, cd)
	state.DispatchBindings = map[string]WorkBinding{"design": binding}
	input := state.validationInputFixture(PendingAction{ActionID: "design", Task: task}, cd)
	if len(input.AffectedCases) != 0 || !slices.Equal(black.AffectedCases, []string{"AC-2"}) {
		t.Fatal("design must allow coverage changes while preserving review impact")
	}
	design := input.Manifest
	design.Cases = []qa.AcceptanceCase{
		design.Cases[0],
		{CaseID: "new-case", Scenario: "BOUNDARY", PublicEntry: "the public command", Preconditions: "ready", Steps: "exercise the new acceptance point", Oracle: "observe the result"},
	}
	design.Edges = append(slices.Clone(design.Edges), qa.CoverageEdge{ReviewKind: blackbox, SourceID: "REQ-4", PointID: "AC-4", CaseID: "new-case"})
	change := qa.QADesignChange{RemoveCases: []string{"AC-2"}, CoveragePoints: []string{"AC-4"}}
	record := WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: "design", Outcome: OutcomePass, Validation: &ValidationResult{Binding: binding, Status: OutcomePass, Manifest: &design, DesignChange: &change}}}
	engine := &Engine{cfg: Config{Definition: cd}}
	if err := engine.acceptValidationResult(state, record, 1); err != nil {
		t.Fatalf("revised design could not replace coverage: %v", err)
	}
	accepted := state.Validation.Sets[blackbox]
	if accepted.Status != validationReview || len(accepted.Manifest.Edges) != 2 || accepted.Manifest.Edges[1].CaseID != "new-case" {
		t.Fatalf("changed coverage did not reach review: %+v", accepted.Manifest)
	}
}

func TestDesignScopeUsesOnlyItsOwnConfirmedRelations(t *testing.T) {
	t.Parallel()
	state, _, _ := qaOperationState(t)
	mode := qa.ReviewBlackbox
	state.SelectedGates = []string{"blackbox", "whitebox"}
	set := state.Validation.Sets[mode]
	m := &set.Manifest
	m.Binding = state.manifestBinding(mode, state.coverageBinding())
	m.Sources = append(m.Sources, "second")
	m.Edges = append(m.Edges, qa.CoverageEdge{ReviewKind: mode, SourceID: "second", PointID: "point", CaseID: "case"})
	set.Version, set.Status = m.Version(), validationThawed
	inventory := &CoverageInventory{
		Sources: []qa.RequiredSource{
			{SourceID: "source", Category: qa.SolutionConstraint, Applicability: qa.QAApplicability},
			{SourceID: "second", Category: qa.SolutionConstraint, Applicability: qa.QAApplicability},
			{SourceID: "external", Category: qa.SolutionConstraint, Applicability: qa.QAApplicability},
		},
		Points: m.Points,
		Links:  []SourcePoint{{SourceID: "source", PointID: "point"}, {SourceID: "source", PointID: "other"}, {SourceID: "second", PointID: "point"}, {SourceID: "external", PointID: "other"}},
	}
	state.RequirementRevisions[0].Coverage = inventory
	for _, sources := range [][]string{nil, {"source", "second", "unknown"}, {"source", "second", "source"}, {"source"}} {
		proposal := *m
		proposal.Sources = sources
		if err := state.validateManifest(mode, proposal); err == nil {
			t.Fatalf("accepted invalid manifest sources %v", sources)
		}
	}
	all := []string{"case", "complement"}
	set.AffectedCases = all
	check := func(want []string) {
		t.Helper()
		approved, affected := state.qaDesignScope(mode, set, nil)
		if (approved == nil) != (want == nil) || !slices.Equal(affected, want) {
			t.Fatalf("design scope = %v, want %v", affected, want)
		}
	}
	check(all)
	inventory.Links = append(inventory.Links, SourcePoint{SourceID: "second", PointID: "other"})
	set.AffectedCases = []string{"case"}
	check(set.AffectedCases)
	set.AffectedCases = all
	check(nil)
	white := qa.ReviewWhitebox
	state.Validation.Sets[white] = &CaseSet{Manifest: qa.AcceptanceManifest{
		Binding: state.manifestBinding(white, state.coverageBinding()), Sources: []string{"second", "external"}, Points: m.Points[1:],
		Cases: []qa.AcceptanceCase{{CaseID: "white", Scenario: "FAILURE", TestRef: "other_test.go::TestOther", Oracle: "exit 7"}},
		Edges: []qa.CoverageEdge{{ReviewKind: white, SourceID: "second", PointID: "other", CaseID: "white"}, {ReviewKind: white, SourceID: "external", PointID: "other", CaseID: "white"}},
	}}
	if err := state.validateCoverageRelations(); err != nil {
		t.Fatal(err)
	}
	check(nil)
	wave := state.currentValidationWave()
	wave.Status, wave.RouteDigest = validationInvalidated, m.Binding.RouteScope
	wave.Coverage = state.coverageContract(&wave.Candidate)
	wave.Versions = map[qa.ReviewKind]string{mode: set.Version}
	approveBlackboxReopening(t, state, wave, wave, all[0])
	request := state.PendingAsks[wave.AuthorizationRequest].Validation
	request.Kind, request.AffectedCases = validationRequestQAArtifactRepair, all
	request.Binding = WorkBinding{WaveID: wave.ID, CaseVersion: set.Version}
	check(all)
}
