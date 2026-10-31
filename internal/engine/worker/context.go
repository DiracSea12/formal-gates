package worker

import (
	"fmt"
	"slices"
	"strings"

	"formal-gates/internal/engine/authoring"
	"formal-gates/internal/engine/coverage"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/review"
)

// ContextSections projects the business facts held by this invocation. Nil
// entries preserve original positions when a role may read only a subset.
func ContextSections(input protocol.WorkerInput) (map[string][]any, error) {
	sections := map[string][]any{}
	for _, point := range input.RequirementPoints {
		sections["points"] = append(sections["points"], point)
	}
	if input.Scope != nil {
		sections["scope"] = []any{input.Scope}
	}
	for index, material := range input.Materials {
		sections["materials"] = append(sections["materials"], map[string]any{"material": index + 1, "path": material.Path})
	}
	if input.Review != nil {
		for _, settled := range input.Review.SettledFindings {
			sections["settled"] = append(sections["settled"], map[string]any{"finding": findingContext(settled.Finding), "decision": settled.Decision, "effectiveSeverity": settled.EffectiveSeverity, "reason": settled.Reason})
		}
	}
	planning := input.Handler == authoring.HandlerDevelopmentPlan || input.Handler == authoring.HandlerRepair || input.Handler == authoring.HandlerReadinessPlan
	plan := (*protocol.GranularityReview)(nil)
	if planning {
		plan = input.ApprovedPlan
	}
	// A repair works on the plan its repair obligation carries.
	if v := input.Validation; input.Handler == authoring.HandlerRepair && v != nil && v.Repair != nil && v.Repair.Plan != nil {
		plan = v.Repair.Plan
	}
	if plan == nil && (input.Review != nil || input.Handler == authoring.HandlerDevelopmentPlan) {
		var err error
		plan, err = protocol.ParseDevelopmentPlan(input.RequirementDocument.Content)
		if err != nil {
			return nil, err
		}
	}
	if plan != nil {
		addPlanContext(sections, plan, input)
	}
	if planning {
		for _, check := range input.ApprovedChecks {
			sections["checks"] = append(sections["checks"], checkContext(check))
		}
		for _, route := range input.AvailableRouteCandidates {
			sections["routes"] = append(sections["routes"], map[string]any{"gate": route})
		}
	}
	v := input.Validation
	if v == nil {
		return sections, nil
	}
	if v.Interruption != nil {
		sections["recovery"] = []any{map[string]any{"class": v.Interruption.Class, "reason": v.Interruption.InterruptionReason, "detail": v.Interruption.Detail}}
	}
	if d := v.Development; d != nil && (input.Handler == authoring.HandlerDevelopmentBatch || input.Handler == authoring.HandlerRepair) {
		sections["development"] = []any{batchContext(d.Batch)}
		for _, check := range d.Checks {
			sections["checkResults"] = append(sections["checkResults"], promptCheck(check))
		}
		keys := make([]string, 0, len(d.Dependencies))
		for key := range d.Dependencies {
			keys = append(keys, key)
		}
		slices.Sort(keys)
		for _, key := range keys {
			result := d.Dependencies[key]
			addProgressContext(sections, "dependencies", &result)
		}
		addProgressContext(sections, "progress", d.Result)
		if input.Handler == authoring.HandlerDevelopmentBatch {
			pending, _, _ := pendingDevelopmentCommands(input)
			for _, check := range pending {
				sections["calls"] = append(sections["calls"], checkContext(check))
			}
		}
	}
	if input.Handler == authoring.HandlerRepair {
		if r := v.Repair; r != nil {
			sections["repair"] = []any{map[string]any{"requiredPoints": len(r.RequiredPoints), "verificationPaths": r.VerificationPaths, "verificationCases": len(r.VerificationCases), "pureP2": r.Obligation.PureP2, "approvedGates": r.Route.Gates}}
			for _, point := range r.RequiredPoints {
				sections["repairPoints"] = append(sections["repairPoints"], point)
			}
			for _, f := range r.Findings {
				sections["findings"] = append(sections["findings"], validationFindingContext(f))
			}
			for _, problem := range r.Problems {
				indices := []int{}
				for _, id := range problem.FindingIDs {
					for i, finding := range r.Findings {
						if finding.ID == id {
							indices = append(indices, i+1)
						}
					}
				}
				sections["problems"] = append(sections["problems"], map[string]any{"findings": indices})
			}
			for _, failure := range r.ExecutionFailures {
				for _, record := range promptRecords(failure.Records, true) {
					sections["executionFailures"] = append(sections["executionFailures"], record)
				}
			}
			for _, check := range r.Checks {
				sections["checkResults"] = append(sections["checkResults"], promptCheck(check))
			}
			addProgressContext(sections, "progress", r.Result)
			for i := range r.MemberResults {
				addProgressContext(sections, "members", &r.MemberResults[i])
			}
		}
	}
	if c := v.Conflict; c != nil && input.Handler == authoring.HandlerMergeResolve {
		for _, item := range c.Evidence.Conflicts {
			sections["conflict"] = append(sections["conflict"], map[string]any{"path": item.Path, "content": string(item.Content), "text": item.Text, "mode": item.Mode, "entries": item.Entries})
		}
	}
	if g := v.Gate; g != nil && input.Handler == authoring.HandlerGate {
		sections["gate"] = []any{map[string]any{"gate": g.Gate, "independentQAPaths": g.TestOwnedPaths, "sliceComparisons": len(g.Slices)}}
		for _, batch := range g.Batches {
			sections["batches"] = append(sections["batches"], batchContext(batch))
		}
	}
	if o := v.Observation; o != nil && input.Handler == authoring.HandlerValidationObservation {
		addObservationContext(sections, o)
	}
	qa := input.Handler == authoring.HandlerQADesign || input.Handler == authoring.HandlerQAReview || input.Handler == authoring.HandlerQAExecution
	if qa {
		addCaseContext(sections, input, v.Manifest)
	}
	if (input.Handler == authoring.HandlerRepairVerify || input.Handler == authoring.HandlerRepair) && v.Contract != nil {
		for _, manifest := range v.Contract.Manifests {
			addCaseContext(sections, input, manifest)
		}
	}
	if input.Handler == authoring.HandlerRepair {
		for i, id := range repairCaseIDs(v) {
			sections["caseChoices"] = append(sections["caseChoices"], map[string]any{"selection": i + 1, "cases": contractCaseSelections(input, id)})
		}
	}
	if v.RevisionInstruction != nil && (input.Handler == authoring.HandlerQADesign || input.Handler == authoring.HandlerQAReview) {
		r := v.RevisionInstruction
		value := map[string]any{"category": r.Request.Category, "kind": r.Request.Kind, "affectedCases": casePositions(v.Manifest, v.AffectedCases), "obligations": r.Request.Obligations, "remedies": r.Request.Remedies}
		if r.Decision.Validation != nil {
			value["reason"] = r.Decision.Validation.Reason
			value["remedy"] = r.Decision.Validation.Remedy
			value["acceptedObligations"] = r.Decision.Validation.Obligations
		}
		shared := []int{}
		for i, step := range v.Manifest.SharedSteps {
			for _, c := range v.Manifest.Cases {
				if slices.Contains(v.AffectedCases, c.CaseID) && slices.Contains(c.SharedSteps, step.ID) {
					shared = append(shared, i+1)
					break
				}
			}
		}
		value["sharedSteps"] = shared
		sections["revision"] = []any{value}
	}
	if qa || input.Handler == authoring.HandlerRepairVerify {
		for _, fact := range v.ExecutionFacts {
			allowed := executionCaseIDs(v)
			if input.Handler == authoring.HandlerRepairVerify && v.Repair != nil {
				allowed = v.Repair.VerificationCases
			}
			if !slices.Contains(allowed, fact.CaseID) || len(v.CommandCases) > 0 {
				continue
			}
			operations := []any{}
			for _, operation := range fact.Operations {
				p := operation.Parameters.QA
				operations = append(operations, map[string]any{"source": p.Source, "ordinal": p.Ordinal, "operation": p.Operation, "goTestRef": p.GoTestRef, "evidence": promptCheck(operation.Evidence)})
			}
			sections["facts"] = append(sections["facts"], map[string]any{"case": casePosition(v.Manifest, fact.CaseID), "caseSelections": contractCaseSelections(input, fact.CaseID), "operations": operations})
		}
		for i, id := range v.CommandCases {
			source := "case"
			if len(v.CommandSources) > i && strings.HasPrefix(v.CommandSources[i], "shared:") {
				source = "shared preparation"
			}
			sections["calls"] = append(sections["calls"], map[string]any{"case": casePosition(v.Manifest, id), "sharedStep": sharedCallPosition(v.Manifest, v.CommandSources, i), "source": source})
		}
	}
	blackbox := (input.Handler == authoring.HandlerQADesign || input.Handler == authoring.HandlerQAReview) && v.Manifest.Binding.ReviewKind != coverage.ReviewWhitebox
	if !blackbox && (input.Handler == authoring.HandlerDevelopmentBatch || input.Handler == authoring.HandlerRepair || input.Handler == authoring.HandlerMergeResolve || input.Handler == authoring.HandlerGate || input.Handler == authoring.HandlerQADesign || input.Handler == authoring.HandlerQAReview) {
		for _, change := range input.ImplementationChanges {
			sections["changes"] = append(sections["changes"], map[string]any{"path": change.Path, "kind": change.Kind})
		}
		for _, path := range input.WorkspaceFiles {
			sections["files"] = append(sections["files"], map[string]any{"path": path})
		}
	}
	return sections, nil
}

func findingContext(f review.Finding) map[string]any {
	return map[string]any{"severity": f.Severity, "severityRationale": f.SeverityRationale, "category": f.Category, "requirement": f.Requirement, "normalPath": f.NormalPath, "actualError": f.ActualError, "deferralImpact": f.DeferralImpact, "verification": f.Verification, "message": f.Message, "locations": f.Locations}
}
func validationFindingContext(f protocol.ValidationFinding) map[string]any {
	value := map[string]any{"executionFailure": f.ExecutionFailure != nil}
	if f.Raw != nil {
		value["finding"] = findingContext(*f.Raw)
	}
	history := []any{}
	for _, item := range f.History {
		history = append(history, map[string]any{"decision": item.Decision, "requirement": item.Requirement, "normalPath": item.NormalPath, "module": item.Module, "rootCause": item.RootCause, "consequence": item.Consequence, "severity": item.Severity, "severityRationale": item.SeverityRationale, "verification": item.Verification, "reason": item.Reason})
	}
	value["history"] = history
	return value
}
func checkContext(c protocol.DevelopmentCheck) map[string]any {
	return map[string]any{"purpose": c.Purpose, "goal": c.Goal, "command": c.Command}
}
func batchContext(b protocol.DevelopmentBatch) map[string]any {
	subtasks := []string{}
	for _, item := range b.Subtasks {
		subtasks = append(subtasks, item.Description)
	}
	dod := []string{}
	for _, item := range b.DoD {
		dod = append(dod, item.Description)
	}
	checks := []any{}
	for _, check := range b.Checks {
		checks = append(checks, checkContext(check))
	}
	value := map[string]any{"requirementPoints": b.RequirementPoints, "checks": checks, "deliverable": b.Deliverable, "subtasks": subtasks, "dod": dod, "publicEntry": b.PublicEntry, "artifacts": b.Artifacts, "interfaces": b.Interfaces, "stateBoundary": b.StateBoundary, "risk": b.Risk, "rollback": b.Rollback, "recovery": b.Recovery, "handoff": b.Handoff, "contextCost": b.ContextCost, "spike": b.Spike}
	if b.Route != nil {
		value["route"] = map[string]any{"gates": b.Route.Gates, "selected": b.Route.Selected}
	}
	return value
}
func addPlanContext(sections map[string][]any, p *protocol.GranularityReview, input protocol.WorkerInput) {
	batchPositions := func(ids []string) []int {
		positions := []int{}
		for _, id := range ids {
			for i, batch := range p.Batches {
				if batch.ID == id {
					positions = append(positions, i+1)
					break
				}
			}
		}
		return positions
	}
	groups := [][]int{}
	for _, group := range p.CheckpointGroups {
		groups = append(groups, batchPositions(group))
	}
	sections["plan"] = []any{map[string]any{"reason": p.Reason, "verificationTier": p.VerificationTier, "checkpointReason": p.CheckpointReason, "checkpointGroups": groups}}
	for _, batch := range p.Batches {
		value := batchContext(batch)
		value["dependsOn"], value["owner"] = batchPositions(batch.DependsOn), batch.Owner
		points := []int{}
		for _, id := range batch.RequirementPoints {
			for i, point := range input.RequirementPoints {
				if point.ID == id {
					points = append(points, i+1)
					break
				}
			}
		}
		value["requirements"] = points
		// A planned check that repeats an approved one names its position.
		checks := []any{}
		for _, check := range batch.Checks {
			item := checkContext(check)
			if i := slices.IndexFunc(input.ApprovedChecks, func(approved protocol.DevelopmentCheck) bool {
				return check.Command != "" && check.Command == approved.Command && check.Purpose == approved.Purpose && check.Goal == approved.Goal
			}); i >= 0 {
				item["reuse"] = i + 1
			}
			checks = append(checks, item)
		}
		value["checks"] = checks
		if batch.Route != nil {
			selected := []int{}
			for _, gate := range batch.Route.Selected {
				if i := slices.Index(input.AvailableRouteCandidates, gate); i >= 0 {
					selected = append(selected, i+1)
				}
			}
			value["route"] = map[string]any{"gates": batch.Route.Gates, "selected": batch.Route.Selected, "selections": selected}
		}
		sections["batches"] = append(sections["batches"], value)
	}
}
func addProgressContext(sections map[string][]any, name string, r *protocol.WorkerResult) {
	if r == nil {
		return
	}
	value := map[string]any{"outcome": r.Outcome, "failureClass": r.FailureClass, "interruptionReason": r.InterruptionReason, "invalidReason": r.InvalidReason}
	if r.Validation != nil {
		value["status"] = r.Validation.Status
		if d := r.Validation.Development; d != nil {
			value["summary"], value["remainingWork"], value["completion"], value["requirements"], value["commands"], value["paths"] = d.Summary, d.RemainingWork, d.Completion, d.RequirementResults, d.Commands, d.Paths
		}
	}
	sections[name] = append(sections[name], value)
}
func casePosition(m coverage.AcceptanceManifest, id string) int {
	for i, item := range m.Cases {
		if item.CaseID == id {
			return i + 1
		}
	}
	return 0
}
func casePositions(m coverage.AcceptanceManifest, ids []string) []int {
	values := []int{}
	for _, id := range ids {
		if position := casePosition(m, id); position != 0 {
			values = append(values, position)
		}
	}
	return values
}
func addCaseContext(sections map[string][]any, input protocol.WorkerInput, m coverage.AcceptanceManifest) {
	v := input.Validation
	caseOffset, sharedOffset, sourceOffset := len(sections["cases"]), len(sections["sharedSteps"]), len(sections["sources"])
	for _, source := range m.Sources {
		sections["sources"] = append(sections["sources"], map[string]any{"source": source, "mode": m.Binding.ReviewKind})
	}
	selected := []string(nil)
	if input.Handler == authoring.HandlerQAExecution {
		selected = executionCaseIDs(v)
		if len(v.CommandCases) > 0 {
			selected = v.CommandCases
		}
	}
	if input.Handler == authoring.HandlerRepairVerify && v.Repair != nil {
		selected = v.Repair.VerificationCases
	}
	shared := map[string]bool{}
	for i, item := range m.Cases {
		var value any
		if selected == nil || slices.Contains(selected, item.CaseID) {
			steps := []int{}
			for _, id := range item.SharedSteps {
				shared[id] = true
				for j, step := range m.SharedSteps {
					if step.ID == id {
						steps = append(steps, sharedOffset+j+1)
					}
				}
			}
			value = map[string]any{"case": caseOffset + i + 1, "mode": m.Binding.ReviewKind, "scenario": item.Scenario, "files": item.Files, "publicEntry": item.PublicEntry, "preconditions": item.Preconditions, "steps": item.Steps, "oracle": item.Oracle, "testRef": item.TestRef, "operations": item.Operations, "sharedSteps": steps, "inherited": slices.ContainsFunc(v.InheritableReviews, func(d coverage.ReviewDecision) bool { return d.ID == item.CaseID })}
		}
		sections["cases"] = append(sections["cases"], value)
	}
	for i, item := range m.SharedSteps {
		var value any
		if selected == nil || shared[item.ID] {
			value = map[string]any{"step": sharedOffset + i + 1, "mode": m.Binding.ReviewKind, "procedure": item.Procedure, "operations": item.Operations, "artifacts": item.Artifacts, "files": item.Files, "independent": item.Independent, "inherited": slices.ContainsFunc(v.InheritableSharedReviews, func(d coverage.ReviewDecision) bool { return d.ID == item.ID })}
		}
		sections["sharedSteps"] = append(sections["sharedSteps"], value)
	}
	for i, point := range m.Points {
		cases := []int{}
		for _, edge := range m.Edges {
			if edge.PointID == point.PointID {
				position := casePosition(m, edge.CaseID)
				if position > 0 && (selected == nil || slices.Contains(selected, edge.CaseID)) {
					cases = append(cases, caseOffset+position)
				}
			}
		}
		sources := []int{}
		for _, sourcePoint := range v.SourcePoints {
			if sourcePoint.PointID == point.PointID {
				for sourceIndex, source := range m.Sources {
					if source == sourcePoint.SourceID && !slices.Contains(sources, sourceOffset+sourceIndex+1) {
						sources = append(sources, sourceOffset+sourceIndex+1)
					}
				}
			}
		}
		sections["coverage"] = append(sections["coverage"], map[string]any{"sources": sources, "point": i + 1, "mode": m.Binding.ReviewKind, "observableBehavior": point.ObservableBehavior, "oracle": point.Oracle, "cases": cases})
	}
}
func addObservationContext(sections map[string][]any, o *protocol.ObservationInput) {
	for index, problem := range o.Problems {
		entries := []int{}
		for _, f := range problem.Findings {
			sections["problemFindings"] = append(sections["problemFindings"], observationFindingContext(f))
			entries = append(entries, len(sections["problemFindings"]))
		}
		sections["problems"] = append(sections["problems"], map[string]any{"findings": entries})
		sections["related"] = append(sections["related"], map[string]any{"section": "problems", "entry": index + 1})
	}
	for index, f := range o.Findings {
		sections["findings"] = append(sections["findings"], observationFindingContext(f))
		sections["related"] = append(sections["related"], map[string]any{"section": "findings", "entry": index + 1})
	}
	for index, scope := range o.Scopes {
		refs := addRelatedCases(sections, "scope", index+1, scope.Manifest)
		choices := []any{}
		must := []int{}
		for i, id := range scope.ApprovedCases {
			choices = append(choices, map[string]any{"selection": i + 1, "case": casePosition(scope.Manifest, id)})
			if slices.Contains(scope.MustExecute, id) {
				must = append(must, i+1)
			}
		}
		refs["mode"], refs["approvedCases"], refs["mustExecute"] = scope.Mode, choices, must
		refs["baseline"] = targetContext(scope.Baseline)
		refs["hasNativeComparison"] = scope.BaselineCandidate != nil && scope.BaselineCandidate.Identity != "" && o.Candidate.Identity != ""
		refs["comparison"] = map[string]any{"section": "scopes", "entry": index + 1}
		sections["scopes"] = append(sections["scopes"], refs)
	}
	for _, impact := range o.GateImpacts {
		sections["gateImpacts"] = append(sections["gateImpacts"], map[string]any{"gate": impact.Gate, "evidence": resultContext(&impact.Evidence), "hasNativeComparison": impact.Range != nil})
	}
	for index, suggestion := range o.Suggestions {
		refs := addRelatedCases(sections, "suggestion", index+1, suggestion.Manifest)
		refs["mode"], refs["severity"], refs["message"], refs["reason"] = suggestion.Mode, suggestion.Suggestion.Severity, suggestion.Suggestion.Message, suggestion.Suggestion.Reason
		refs["review"] = addReviewContext(sections, "suggestionReviews", suggestion.Review)
		sections["suggestions"] = append(sections["suggestions"], refs)
	}
}

func addRelatedCases(sections map[string][]any, prefix string, owner int, m coverage.AcceptanceManifest) map[string]any {
	temporary := map[string][]any{}
	addCaseContext(temporary, protocol.WorkerInput{Handler: authoring.HandlerQADesign, Validation: &protocol.ValidationInput{Manifest: m}}, m)
	refs := map[string]any{}
	for _, pair := range []struct{ local, name string }{{"cases", prefix + "Cases"}, {"sharedSteps", prefix + "SharedSteps"}, {"coverage", prefix + "Coverage"}} {
		indices := []int{}
		for _, entry := range temporary[pair.local] {
			if value, ok := entry.(map[string]any); ok {
				value[prefix] = owner
			}
			sections[pair.name] = append(sections[pair.name], entry)
			indices = append(indices, len(sections[pair.name]))
		}
		refs[pair.local] = indices
	}
	return refs
}
func addReviewContext(sections map[string][]any, name string, r coverage.ReviewResult) []int {
	indices := []int{}
	for _, family := range []struct {
		name   string
		values []coverage.ReviewDecision
	}{{"source", r.SourceDecisions}, {"point", r.PointDecisions}, {"case", r.CaseDecisions}, {"sharedStep", r.SharedStepDecisions}} {
		for i, value := range family.values {
			sections[name] = append(sections[name], map[string]any{"kind": family.name, "entry": i + 1, "status": value.Status, "reason": value.Reason, "inherited": value.Inherited})
			indices = append(indices, len(sections[name]))
		}
	}
	return indices
}
func sharedCallPosition(m coverage.AcceptanceManifest, sources []string, index int) int {
	if index >= len(sources) || !strings.HasPrefix(sources[index], "shared:") {
		return 0
	}
	id := strings.TrimPrefix(sources[index], "shared:")
	for i, item := range m.SharedSteps {
		if item.ID == id {
			return i + 1
		}
	}
	return 0
}
func contractCaseSelections(input protocol.WorkerInput, id string) []int {
	indices := []int{}
	if input.Validation == nil || input.Validation.Contract == nil {
		return indices
	}
	offset := 0
	for _, m := range input.Validation.Contract.Manifests {
		if local := casePosition(m, id); local > 0 {
			indices = append(indices, offset+local)
		}
		offset += len(m.Cases)
	}
	return indices
}
func observationFindingContext(f protocol.ObservationFinding) map[string]any {
	return map[string]any{"finding": validationFindingContext(f.Finding), "target": targetContext(&f.Target), "evidence": resultContext(&f.Evidence), "failedCases": promptRecords(f.FailedCases, true)}
}
func targetContext(t *protocol.ValidationTarget) any {
	if t == nil {
		return nil
	}
	value := map[string]any{"kind": t.Kind, "gate": t.Gate, "tool": t.Tool, "environment": t.Environment, "dispositionReason": t.DispositionReason}
	if t.Execution != nil {
		value["records"] = promptRecords(t.Execution.Records, false)
	}
	return value
}
func resultContext(r *protocol.WorkerResult) any {
	if r == nil || r.Validation == nil {
		return nil
	}
	v := r.Validation
	findings := []any{}
	for _, f := range v.Findings {
		findings = append(findings, findingContext(f))
	}
	value := map[string]any{"status": v.Status, "findings": findings, "tool": v.Tool, "environment": v.Environment}
	if v.Execution != nil {
		value["records"] = promptRecords(v.Execution.Records, true)
	}
	if v.Review != nil {
		reviewSections := map[string][]any{}
		addReviewContext(reviewSections, "items", *v.Review)
		value["review"] = reviewSections["items"]
	}
	if v.Development != nil {
		value["development"] = map[string]any{"summary": v.Development.Summary, "remainingWork": v.Development.RemainingWork, "completion": v.Development.Completion}
	}
	return value
}

func contextEntryRanges(entries []any) string {
	parts := []string{}
	for i := 0; i < len(entries); i++ {
		if entries[i] == nil {
			continue
		}
		first := i + 1
		for i+1 < len(entries) && entries[i+1] != nil {
			i++
		}
		if first == i+1 {
			parts = append(parts, fmt.Sprint(first))
		} else {
			parts = append(parts, fmt.Sprintf("%d–%d", first, i+1))
		}
	}
	return strings.Join(parts, ", ")
}
