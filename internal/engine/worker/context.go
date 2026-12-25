package worker

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/workflow"
)

const (
	qaRevisionContext  = "revision"
	caseInputSection   = "approvedStdin"
	sharedInputSection = "sharedStdin"
)

// QACommandInput limits reusable streams to issued operation inputs. The
// workspace reader separately selects a visible entry and operation record.
func QACommandInput(input workflow.WorkerInput, section string) bool {
	return (section == caseInputSection || section == sharedInputSection) && authorsQAOperations(input)
}

// onDemandContext lists the original records that a duty reads only to check a
// specific fact. Every other section is read in full.
var onDemandContext = []string{"inputs", "toolCalls", "nativeCalls"}

func readOnDemand(name string, entries []any) bool {
	return slices.Contains(onDemandContext, name) || slices.ContainsFunc(entries, func(entry any) bool {
		_, streams := entry.(ContextStreams)
		return streams
	})
}

// RequiredContext renders the sections that a duty reads in full, in a fixed
// order, and lists the ones that it reads on demand. Streams are not listed,
// because each entry that has one refers to it.
func RequiredContext(sections map[string][]any) (string, []string, error) {
	var text strings.Builder
	onDemand := []string{}
	for _, name := range sortedKeys(sections) {
		entries := sections[name]
		if len(entries) == 0 {
			continue
		}
		if readOnDemand(name, entries) {
			if slices.Contains(onDemandContext, name) {
				onDemand = append(onDemand, name)
			}
			continue
		}
		body, err := RenderContext(name, entries)
		if err != nil {
			return "", nil, err
		}
		text.WriteString(body)
	}
	return text.String(), onDemand, nil
}

// RenderContext writes the entries of one section under their published numbers.
func RenderContext(name string, entries []any) (string, error) {
	var text strings.Builder
	shown := slices.DeleteFunc(slices.Clone(entries), func(entry any) bool { return entry == nil })
	fmt.Fprintf(&text, "# %s，共 %d 项\n", name, len(shown))
	encoder := json.NewEncoder(&text)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", " ")
	for index, entry := range entries {
		if entry == nil {
			continue
		}
		fmt.Fprintf(&text, "## %s %d\n", name, index+1)
		if err := encoder.Encode(entry); err != nil {
			return "", err
		}
	}
	return text.String(), nil
}

// ContextSections projects the business facts held by this invocation. Nil
// entries preserve original positions when a role may read only a subset.
func ContextSections(input workflow.WorkerInput) (map[string][]any, error) {
	sections := map[string][]any{}
	sections["inputs"] = []any{}
	if NativeCommands(input.Handler) || input.Handler == definition.HandlerGate {
		sections["toolCalls"] = []any{}
		sections["nativeCalls"] = []any{}
		sections["checkResults"] = []any{}
	}
	for i, source := range input.SourceRefs {
		sections["inputs"] = append(sections["inputs"], map[string]any{"source": i + 1})
		if _, allowed := sections["toolCalls"]; allowed {
			var entry any
			if source.ToolCalls {
				entry = map[string]any{"source": i + 1, "stream": "managed"}
			}
			sections["toolCalls"] = append(sections["toolCalls"], entry)
			var native any
			if source.ToolCalls {
				native = map[string]any{"source": i + 1}
			}
			sections["nativeCalls"] = append(sections["nativeCalls"], native)
			if source.ToolCalls {
				entry = map[string]any{"source": i + 1, "stream": "public"}
			}
			sections["toolCalls"] = append(sections["toolCalls"], entry)
		}
	}
	for _, result := range input.CheckResults {
		if _, allowed := sections["checkResults"]; !allowed {
			break
		}
		value := comparisonCheck(sections, "check", len(sections["checkResults"])+1, 1, result.Evidence)
		value["check"] = checkContext(result.Check)
		if result.Deferred != "" {
			value["ruling"] = "改动前就有的失败，已裁为本次不处理。理由：" + result.Deferred
		}
		if v := input.Validation; input.Handler == definition.HandlerGate && v != nil && v.Gate != nil {
			candidate := v.Gate.Candidate
			value["matchesGateSnapshot"] = candidate.Identity != "" && candidate.Digest != "" &&
				result.Evidence.SourceIdentity == candidate.Identity && result.Evidence.SourceDigest == candidate.Digest
		}
		sections["checkResults"] = append(sections["checkResults"], value)
	}
	for _, point := range input.RequirementPoints {
		sections["points"] = append(sections["points"], point)
	}
	if input.Scope != nil {
		sections["scope"] = []any{input.Scope}
	}
	for _, work := range input.SentBack {
		sections["ruling"] = append(sections["ruling"], work)
	}
	for index, material := range input.Materials {
		sections["materials"] = append(sections["materials"], map[string]any{"material": index + 1, "path": material.Path})
	}
	if input.Review != nil {
		for _, settled := range input.Review.SettledFindings {
			sections["settled"] = append(sections["settled"], map[string]any{
				"review": settled.Action, "currentRequirement": settled.RequirementRevision == input.Review.RequirementRevision,
				"finding": findingContext(settled.Finding), "decision": settled.Decision, "effectiveSeverity": settled.EffectiveSeverity,
			})
		}
	}
	if input.DecisionNotes != nil {
		sections["notes"] = []any{input.DecisionNotes}
	}
	planning := input.Handler == definition.HandlerDevelopmentPlan || input.Handler == definition.HandlerRepair || input.Handler == definition.HandlerReadinessPlan
	plan := (*developmentplan.GranularityReview)(nil)
	if planning {
		plan = input.ApprovedPlan
	} else if input.ApprovedPlan != nil {
		// QA through the public entry learns how to call the product, not how it is developed.
		for _, batch := range input.ApprovedPlan.Batches {
			sections["publicInterfaces"] = append(sections["publicInterfaces"], map[string]any{"publicEntry": batch.PublicEntry, "interfaces": batch.Interfaces})
		}
	}
	// A repair works on the plan its repair obligation carries.
	if v := input.Validation; input.Handler == definition.HandlerRepair && v != nil && v.Repair != nil && v.Repair.Plan != nil {
		plan = v.Repair.Plan
	}
	if plan != nil {
		addPlanContext(sections, "plan", "batches", plan, input)
	}
	// A route draft still in use is visible beside the plan a proposal reuses,
	// together with their structural difference.
	if draft := input.RouteDraft; draft != nil {
		addPlanContext(sections, "draftPlan", "draft", draft, input)
		for i, unit := range draft.Batches {
			sections["draft"][i].(map[string]any)["unit"] = unit.ID
		}
		for _, change := range developmentplan.PlanChanges(plan, draft) {
			sections["draftChanges"] = append(sections["draftChanges"], change)
		}
	}
	if input.PlanRedo != nil {
		redo := input.PlanRedo
		sections["redo"] = []any{map[string]any{"previousRevision": redo.Revision, "changes": redo.Changes, "reason": redo.Reason}}
		for _, change := range redo.Material {
			for _, hunk := range change.Hunks {
				sections["materialChanges"] = append(sections["materialChanges"], map[string]any{"path": change.Path, "baseStart": hunk.BaseStart, "currentStart": hunk.CandidateStart, "removed": hunk.Removed, "added": hunk.Added})
			}
		}
	}
	for _, check := range input.ApprovedChecks {
		sections["checks"] = append(sections["checks"], checkContext(check))
	}
	if planning {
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
	if d := v.Development; d != nil && (input.Handler == definition.HandlerDevelopmentBatch || input.Handler == definition.HandlerRepair) {
		sections["development"] = []any{batchContext(d.Batch)}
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
		if kept := d.Superseded; kept != nil {
			changes := []any{}
			for _, change := range kept.Changes {
				changes = append(changes, map[string]any{"path": change.Path, "kind": change.Kind})
			}
			where := "Git ref，用 git diff <base> <location> 查看"
			if kept.Identity == "" {
				where = "目录，files/ 下是改动后的文件，changes.json 是改动列表（A 新增、M 修改、D 删除）"
			}
			sections["superseded"] = []any{map[string]any{"location": kept.Location, "base": kept.Base, "identity": kept.Identity, "changes": changes, "note": "上一次被重做的未完成改动，仅供参考：工作区已恢复到本单元起点，按当前需求判断取舍，可移植其中可用部分。保存位置是" + where + "。"}}
		}
		if len(d.Retained) != 0 {
			sections["retained"] = []any{map[string]any{"paths": d.Retained, "note": "工作区里仍有本批被重做前的实现，后续已交付的内容建立在它上面。按当前需求改写或删除其中不再成立的部分，不当作其他批次的内容保留。"}}
		}
		if input.Handler == definition.HandlerDevelopmentBatch {
			pending, _, _ := pendingDevelopmentCommands(input)
			for _, check := range pending {
				sections["calls"] = append(sections["calls"], checkContext(check))
			}
		}
	}
	if input.Handler == definition.HandlerRepair {
		if r := v.Repair; r != nil {
			sections["repair"] = []any{map[string]any{"requiredPoints": len(r.RequiredPoints), "verificationPaths": r.VerificationPaths, "verificationCases": len(r.VerificationCases), "pureP2": r.Obligation.PureP2, "approvedGates": r.Route.Gates}}
			for _, point := range r.RequiredPoints {
				sections["repairPoints"] = append(sections["repairPoints"], point)
			}
			for _, f := range r.Findings {
				value := validationFindingContext(f.ValidationFinding)
				value["disposition"] = f.Disposition
				sections["findings"] = append(sections["findings"], value)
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
					separateRecordOutput(sections, len(sections["executionFailures"])+1, record)
					sections["executionFailures"] = append(sections["executionFailures"], record)
				}
			}
			addProgressContext(sections, "progress", r.Result)
			for i := range r.MemberResults {
				addProgressContext(sections, "members", &r.MemberResults[i])
			}
		}
	}
	if c := v.Conflict; c != nil && input.Handler == definition.HandlerMergeResolve {
		for _, item := range c.Evidence.Conflicts {
			sections["conflict"] = append(sections["conflict"], map[string]any{"path": item.Path, "content": string(item.Content), "text": item.Text, "mode": item.Mode, "entries": item.Entries})
		}
	}
	if g := v.Gate; g != nil && input.Handler == definition.HandlerGate {
		sections["gate"] = []any{map[string]any{"gate": g.Gate, "independentQAPaths": g.TestOwnedPaths, "sliceComparisons": len(g.Slices)}}
		for _, batch := range g.Batches {
			sections["batches"] = append(sections["batches"], batchContext(batch))
		}
	}
	if o := v.Observation; o != nil && input.Handler == definition.HandlerValidationObservation {
		addObservationContext(sections, o)
	}
	switch input.Handler {
	case definition.HandlerQADesign:
		if v.Binding.QACommandIssue != "" {
			addQAExecutionContext(sections, input)
			break
		}
		addCaseContext(sections, input, v.Manifest)
	case definition.HandlerQAReview:
		addCaseContext(sections, input, v.Manifest)
	case definition.HandlerQAExecution:
		if len(input.CandidateFiles) > 0 {
			sections["candidateFiles"] = []any{input.CandidateFiles}
		}
		addQAExecutionContext(sections, input)
	case definition.HandlerRepairVerify, definition.HandlerRepair:
		if v.Contract != nil {
			for _, manifest := range v.Contract.Manifests {
				addCaseContext(sections, input, manifest)
			}
			if input.Handler == definition.HandlerRepairVerify && v.Repair != nil {
				addComparisonContext(sections, v.ExecutionFacts, v.Repair.VerificationCases, v.Contract.Manifests, false)
			}
			if input.Handler == definition.HandlerRepair {
				for i, id := range repairCaseIDs(v) {
					sections["caseChoices"] = append(sections["caseChoices"], map[string]any{"selection": i + 1, "cases": manifestCasePositions(v.Contract.Manifests, id)})
				}
			}
		}
	}
	if v.RevisionInstruction != nil && (input.Handler == definition.HandlerQADesign || input.Handler == definition.HandlerQAReview) {
		r := v.RevisionInstruction
		affected, shared := editableTargets(input)
		value := map[string]any{"affectedCases": casePositions(v.Manifest, affected)}
		if r.Request != nil {
			value["category"], value["kind"] = r.Request.Category, r.Request.Kind
			value["obligations"], value["remedies"] = r.Request.Obligations, r.Request.Remedies
		}
		if r.Decision != nil && r.Decision.Validation != nil {
			value["choice"] = r.Decision.Choice
			value["remedy"] = r.Decision.Validation.Remedy
			value["acceptedObligations"] = r.Decision.Validation.Obligations
		}
		if source := r.Execution; source != nil {
			calls := callNumbers(v.Manifest, source.CommandSources)
			if len(calls) != 0 {
				failure := map[string]any{"missingCalls": calls}
				if source.InterruptionReason != "" {
					failure["reported"] = map[string]any{"blockingFact": source.BlockingFact, "interruptionReason": source.InterruptionReason}
				}
				if source.NoValidSubmission {
					failure["noValidSubmission"] = true
				}
				value["executionInterruption"] = failure
			}
		}
		if r.ReviewFeedback != nil && input.Handler == definition.HandlerQADesign {
			feedback := []any{}
			for _, finding := range r.ReviewFeedback.Findings() {
				feedback = append(feedback, reviewDecisionContext(v.Manifest, finding.Group, finding.ReviewDecision))
			}
			value["feedback"] = feedback
		}
		var failedRuns []any
		for _, failure := range r.FailedRuns {
			failedRuns = append(failedRuns, map[string]any{"cases": casePositions(v.Manifest, failure.Cases), "comparisons": failure.Comparisons, "run": failure.Run})
		}
		if len(failedRuns) != 0 {
			value["failedRuns"] = failedRuns
		}
		value["sharedSteps"] = shared
		sections[qaRevisionContext] = []any{value}
	}
	blackbox := (input.Handler == definition.HandlerQADesign || input.Handler == definition.HandlerQAReview) && v.Manifest.Binding.ReviewKind != qa.ReviewWhitebox
	if !blackbox && (input.Handler == definition.HandlerDevelopmentBatch || input.Handler == definition.HandlerRepair || input.Handler == definition.HandlerMergeResolve || input.Handler == definition.HandlerGate || input.Handler == definition.HandlerQADesign || input.Handler == definition.HandlerQAReview) {
		for _, change := range input.ImplementationChanges {
			sections["changes"] = append(sections["changes"], map[string]any{"path": change.Path, "kind": change.Kind})
		}
	}
	return sections, nil
}

func findingContext(f review.Finding) map[string]any {
	return map[string]any{"title": f.Title, "severity": f.Severity, "severityRationale": f.SeverityRationale, "category": f.Category, "requirement": f.Requirement, "normalPath": f.NormalPath, "actualError": f.ActualError, "deferralImpact": f.DeferralImpact, "suggestedChange": f.SuggestedChange, "verification": f.Verification, "message": f.Message, "locations": f.Locations}
}
func validationFindingContext(f workflow.ValidationFinding) map[string]any {
	value := map[string]any{"executionFailure": f.ExecutionFailure != nil}
	if f.Raw != nil {
		value["finding"] = findingContext(*f.Raw)
	}
	history := []any{}
	for _, item := range f.History {
		history = append(history, map[string]any{"decision": item.Decision, "rootCause": item.RootCause, "severity": item.Severity, "reason": item.Reason, "inherited": item.Inherited})
	}
	value["history"] = history
	return value
}
func checkContext(c developmentplan.DevelopmentCheck) map[string]any {
	return map[string]any{"purpose": c.Purpose, "goal": c.Goal, "command": c.Command}
}
func batchContext(b developmentplan.DevelopmentBatch) map[string]any {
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
	value := map[string]any{"executionRequirements": b.ExecutionRequirements, "requirementPoints": b.RequirementPoints, "checks": checks, "deliverable": b.Deliverable, "subtasks": subtasks, "dod": dod, "publicEntry": b.PublicEntry, "artifacts": b.Artifacts, "interfaces": b.Interfaces, "stateBoundary": b.StateBoundary, "risk": b.Risk, "rollback": b.Rollback, "recovery": b.Recovery, "handoff": b.Handoff, "contextCost": b.ContextCost, "spike": b.Spike}
	return value
}
func addPlanContext(sections map[string][]any, planSection, batchSection string, p *developmentplan.GranularityReview, input workflow.WorkerInput) {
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
	sections[planSection] = []any{map[string]any{"reason": p.Reason, "verificationTier": p.VerificationTier, "checkpointReason": p.CheckpointReason, "checkpointGroups": groups}}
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
			if i := slices.IndexFunc(input.ApprovedChecks, func(approved developmentplan.DevelopmentCheck) bool {
				return check.Command != "" && check.Command == approved.Command && check.Purpose == approved.Purpose && check.Goal == approved.Goal
			}); i >= 0 {
				item["reuse"] = i + 1
			}
			checks = append(checks, item)
		}
		value["checks"] = checks
		sections[batchSection] = append(sections[batchSection], value)
	}
}
func addProgressContext(sections map[string][]any, name string, r *workflow.WorkerResult) {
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
func casePosition(m qa.AcceptanceManifest, id string) int {
	for i, item := range m.Cases {
		if item.CaseID == id {
			return i + 1
		}
	}
	return 0
}
func casePositions(m qa.AcceptanceManifest, ids []string) []int {
	values := []int{}
	for _, id := range ids {
		if position := casePosition(m, id); position != 0 {
			values = append(values, position)
		}
	}
	return values
}

func addQAExecutionContext(sections map[string][]any, input workflow.WorkerInput) {
	v := input.Validation
	manifest := executionManifest(v)
	addCaseContext(sections, input, manifest)
	if len(v.CommandCases) == 0 {
		addComparisonContext(sections, v.ExecutionFacts, v.ExecutionCaseIDs(), []qa.AcceptanceManifest{manifest}, true)
		return
	}
	sections["calls"] = []any{callNumbers(manifest, callSources(v))}
	if recipe := commandRepairRecipe(input); len(recipe) != 0 {
		execution := v.ExecutionFacts[0]
		if position := casePosition(manifest, execution.CaseID); position > 0 {
			// The single receipt owns one stream record. Recipe positions
			// identify editable operations only when the input binds one.
			fact := map[string]any{
				"case":          position,
				"operations":    commandContexts(sections, "stdin", position, recipe),
				"reportedIssue": v.CommandIssue,
				"evidence":      comparisonCheck(sections, "", position, 1, execution.Operations[0].Evidence),
			}
			if v.CommandIssueEntry > 0 && v.CommandIssueEntry <= len(recipe) {
				fact["reportedOperation"] = v.CommandIssueEntry
			}
			sections["facts"] = append(make([]any, position-1), fact)
		}
	}
}

// executionManifest holds the approved cases that an execution numbers.
func executionManifest(v *workflow.ValidationInput) qa.AcceptanceManifest {
	if len(v.CommandCases) == 0 && v.Contract != nil && len(v.Contract.Manifests) == 1 {
		return v.Contract.Manifests[0]
	}
	return v.Manifest
}

// callSources identifies each issued call by its case or shared step. A
// correction issues only its case.
func callSources(v *workflow.ValidationInput) []string {
	if len(v.CommandSources) > 0 {
		return v.CommandSources
	}
	sources := []string{}
	for _, id := range v.CommandCases {
		sources = append(sources, qa.ReviewPlace(qa.ReviewCase, id))
	}
	return sources
}

// callNumbers lists the approved numbers of the cases and shared steps to prepare.
func callNumbers(m qa.AcceptanceManifest, sources []string) map[string][]int {
	calls := map[string][]int{}
	for i, item := range m.Cases {
		if slices.Contains(sources, qa.ReviewPlace(qa.ReviewCase, item.CaseID)) {
			calls["cases"] = append(calls["cases"], i+1)
		}
	}
	for i, step := range m.SharedSteps {
		if slices.Contains(sources, qa.ReviewPlace(qa.ReviewSharedStep, step.ID)) {
			calls["sharedSteps"] = append(calls["sharedSteps"], i+1)
		}
	}
	return calls
}

// addComparisonContext publishes the facts of each case under its approved number.
func addComparisonContext(sections map[string][]any, facts []workflow.ExecutionFact, ids []string, manifests []qa.AcceptanceManifest, commandRepair bool) {
	cases := sections["cases"]
	delete(sections, "cases")
	if len(ids) == 0 {
		return
	}
	byCase := make(map[string]workflow.ExecutionFact, len(facts))
	for _, fact := range facts {
		if _, exists := byCase[fact.CaseID]; !exists {
			byCase[fact.CaseID] = fact
		}
	}
	entries := make([]any, len(cases))
	for _, id := range ids {
		fact, found := byCase[id]
		positions := manifestCasePositions(manifests, id)
		if !found || len(positions) == 0 {
			continue
		}
		approved := []any{}
		for _, position := range positions {
			approved = append(approved, cases[position-1])
		}
		operations := []any{}
		for ordinal, operation := range fact.Operations {
			p := operation.Parameters.QA
			value := map[string]any{"source": p.Source, "ordinal": p.Ordinal, "operation": commandContext(sections, "stdin", positions[0], ordinal+1, p.Operation), "goTestRef": p.GoTestRef, "evidence": comparisonCheck(sections, "", positions[0], ordinal+1, operation.Evidence)}
			if commandRepair {
				value["entry"] = ordinal + 1
				value["canRepairInvocation"] = operation.IsCaseRecipe()
			}
			operations = append(operations, value)
		}
		value := map[string]any{"approvedCases": approved, "operations": operations}
		if commandRepair {
			value["canCompare"] = fact.Comparable()
		}
		entries[positions[0]-1] = value
	}
	sections["facts"] = entries
}

func addCaseContext(sections map[string][]any, input workflow.WorkerInput, m qa.AcceptanceManifest) {
	addManifestContext(sections, sections, input, m)
}

// markCarriedReview tells a reviewer which entries keep their earlier decision.
func markCarriedReview(input workflow.WorkerInput, entry map[string]any, group qa.ReviewGroup, id string) {
	var rounds []map[string]any
	for _, round := range input.Validation.Exchanges[string(group)+":"+id] {
		item := map[string]any{"status": round.Finding.Status, "reason": round.Finding.Reason, "evidence": round.Finding.Basis, "suggestedChange": round.Finding.SuggestedChange, "trial": round.Finding.Trial}
		if round.Answer != nil {
			item["answer"] = map[string]any{"accept": round.Answer.Accept, "reason": round.Answer.Reason}
		}
		if round.Ruling != nil {
			item["ruling"] = map[string]any{"decision": round.Ruling.Decision, "reason": round.Ruling.Reason}
		}
		rounds = append(rounds, item)
	}
	if len(rounds) != 0 {
		entry["exchange"] = rounds
	}
	if slices.ContainsFunc(carriedDecisions(input.Validation, group), func(d qa.ReviewDecision) bool { return d.ID == id }) {
		entry["review"] = "沿用上次结论，本次不判断"
	}
}

// Confirmed links span modes. Keep their order and use this manifest's source positions.
func pointSourceIndices(sources []string, links []workflow.SourcePoint, point string) []int {
	indices := []int{}
	for _, link := range links {
		if link.PointID != point {
			continue
		}
		if index := slices.Index(sources, link.SourceID); index >= 0 && !slices.Contains(indices, index) {
			indices = append(indices, index)
		}
	}
	return indices
}

// addOptionalList omits an empty list, which would read as a field left unfilled.
func addOptionalList[T any](entry map[string]any, name string, values []T) {
	if len(values) > 0 {
		entry[name] = values
	}
}

// commandsOrNote says how a method approved without commands is executed.
func commandsOrNote(commands []any) any {
	if len(commands) > 0 {
		return commands
	}
	return "没有现成命令。不需要自定义脚本时，执行者按步骤写出命令，由程序运行。"
}

func addManifestContext(sections, streams map[string][]any, input workflow.WorkerInput, m qa.AcceptanceManifest) {
	v := input.Validation
	caseOffset, sharedOffset, sourceOffset := len(sections["cases"]), len(sections["sharedSteps"]), len(sections["sources"])
	// Related manifests use local case numbers but share the reader's stream sections.
	caseInputs := max(caseOffset, len(streams[caseInputSection]))
	sharedInputs := max(sharedOffset, len(streams[sharedInputSection]))
	for _, source := range m.Sources {
		entry := map[string]any{"source": source, "mode": m.Binding.ReviewKind}
		markCarriedReview(input, entry, qa.ReviewSource, source)
		var reassigned []string
		for _, ruling := range v.Reassigned[source] {
			reassigned = append(reassigned, ruling.Reason)
		}
		addOptionalList(entry, "reassigned", reassigned)
		sections["sources"] = append(sections["sources"], entry)
	}
	selected := []string(nil)
	if input.Handler == definition.HandlerQAExecution {
		selected = v.ExecutionCaseIDs()
	}
	if len(v.CommandCases) > 0 {
		selected = v.CommandCases
	}
	if input.Handler == definition.HandlerRepairVerify && v.Repair != nil {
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
			entry := map[string]any{"case": caseOffset + i + 1, "scenario": item.Scenario, "oracle": item.Oracle}
			addOptionalList(entry, "files", item.Files)
			addOptionalList(entry, "sharedSteps", steps)
			commands := commandContexts(streams, caseInputSection, caseInputs+i+1, item.Operations)
			if m.Binding.ReviewKind != qa.ReviewWhitebox {
				entry["publicEntry"], entry["preconditions"], entry["steps"] = item.PublicEntry, item.Preconditions, item.Steps
				entry["operations"] = commandsOrNote(commands)
			} else {
				if item.TestRef != "" {
					entry["test"] = item.TestRef
				}
				if len(commands) > 0 {
					entry["operations"] = commands
				} else if item.TestRef == "" {
					entry["operations"] = "缺少命令或精确测试引用，须补上其中一种。"
				}
			}
			markCarriedReview(input, entry, qa.ReviewCase, item.CaseID)
			value = entry
		}
		sections["cases"] = append(sections["cases"], value)
	}
	for i, item := range m.SharedSteps {
		var value any
		if selected == nil || shared[item.ID] {
			entry := map[string]any{
				"step": sharedOffset + i + 1, "procedure": item.Procedure, "independent": item.Independent,
				"operations": commandsOrNote(commandContexts(streams, sharedInputSection, sharedInputs+i+1, item.Operations)),
			}
			addOptionalList(entry, "artifacts", item.Artifacts)
			addOptionalList(entry, "files", item.Files)
			markCarriedReview(input, entry, qa.ReviewSharedStep, item.ID)
			value = entry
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
		sources := pointSourceIndices(m.Sources, v.SourcePoints, point.PointID)
		for j := range sources {
			sources[j] += sourceOffset + 1
		}
		entry := map[string]any{"sources": sources, "point": i + 1, "mode": m.Binding.ReviewKind, "observableBehavior": point.ObservableBehavior, "oracle": point.Oracle, "cases": cases}
		markCarriedReview(input, entry, qa.ReviewPoint, point.PointID)
		sections["coverage"] = append(sections["coverage"], entry)
	}
}
func addObservationContext(sections map[string][]any, o *workflow.ObservationInput) {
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
}

func addRelatedCases(sections map[string][]any, prefix string, owner int, m qa.AcceptanceManifest) map[string]any {
	temporary := map[string][]any{}
	addManifestContext(temporary, sections, workflow.WorkerInput{Handler: definition.HandlerQADesign, Validation: &workflow.ValidationInput{Manifest: m}}, m)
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

func reviewDecisionContext(m qa.AcceptanceManifest, group qa.ReviewGroup, d qa.ReviewDecision) map[string]any {
	item := map[string]any{"kind": group, "entry": slices.Index(m.ReviewIDs(group), d.ID) + 1, "status": d.Status, "reason": d.Reason, "inherited": d.Inherited}
	if d.Status == qa.StatusFail {
		item["basis"], item["deferralImpact"] = d.Basis, d.Impact
	}
	if d.SuggestedChange != "" {
		item["suggestedChange"] = d.SuggestedChange
	}
	return item
}

func manifestCasePositions(manifests []qa.AcceptanceManifest, id string) []int {
	indices := []int{}
	offset := 0
	for _, m := range manifests {
		if local := casePosition(m, id); local > 0 {
			indices = append(indices, offset+local)
		}
		offset += len(m.Cases)
	}
	return indices
}
func targetContext(t *workflow.ValidationTarget) any {
	if t == nil {
		return nil
	}
	value := map[string]any{"kind": t.Kind, "status": t.Status, "gate": t.Gate, "tool": t.Tool, "environment": t.Environment}
	if t.Execution != nil {
		value["records"] = promptRecords(t.Execution.Records, false)
	}
	return value
}
func resultContext(r *workflow.WorkerResult) any {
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
	if v.Development != nil {
		value["development"] = map[string]any{"summary": v.Development.Summary, "remainingWork": v.Development.RemainingWork, "completion": v.Development.Completion}
	}
	return value
}
