package worker

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/requirement"
)

func selectEntry[T any](index int, entries []T) (T, error) {
	if index < 1 || index > len(entries) {
		var zero T
		if len(entries) == 0 {
			return zero, fmt.Errorf("%d 没有对应的条目，当前没有可选条目", index)
		}
		return zero, fmt.Errorf("%d 超出可选范围 1–%d", index, len(entries))
	}
	return entries[index-1], nil
}

func selectIDs(field string, indices []int, ids []string) ([]string, error) {
	result := []string{}
	for _, index := range indices {
		id, err := selectEntry(index, ids)
		if err != nil {
			return nil, fmt.Errorf("%s：%w", field, err)
		}
		if slices.Contains(result, id) {
			return nil, fmt.Errorf("%s：重复选择 %d", field, index)
		}
		result = append(result, id)
	}
	return result, nil
}

// proposalReferences retains known references while reporting unresolvable positions.
func proposalReferences(positions []int, ids []string) ([]string, error) {
	result := []string{}
	var first error
	for _, position := range positions {
		selected, err := selectEntry(position, ids)
		if err != nil {
			if first == nil {
				first = err
			}
			continue
		}
		if slices.Contains(result, selected) && first == nil {
			first = fmt.Errorf("重复选择 %d", position)
		}
		result = append(result, selected)
	}
	return result, first
}

// FindingStatus derives the outcome from reviewer severities.
func FindingStatus(values []Finding) string {
	for _, item := range values {
		if item.Severity == "P0" || item.Severity == "P1" {
			return workflow.OutcomeFail
		}
	}
	return workflow.OutcomePass
}
func repairCaseIDs(input *workflow.ValidationInput) []string {
	ids := []string{}
	if input.Repair == nil || input.Contract == nil {
		return ids
	}
	for _, manifest := range input.Contract.Manifests {
		for _, item := range manifest.Cases {
			if !slices.Contains(ids, item.CaseID) {
				ids = append(ids, item.CaseID)
			}
		}
	}
	return ids
}

// factCase resolves the approved number of a case that has published facts.
func factCase(number int, manifests []qa.AcceptanceManifest, ids []string) (string, error) {
	published := []int{}
	for _, id := range ids {
		numbers := manifestCasePositions(manifests, id)
		if slices.Contains(numbers, number) {
			return id, nil
		}
		published = append(published, numbers...)
	}
	slices.Sort(published)
	return "", fmt.Errorf("facts 中没有用例 %d，可填 %s", number, numberList(published))
}

// observations assigns each record to the case that it numbers.
func observations(values []Observation, manifests []qa.AcceptanceManifest, ids []string) (map[string]Observation, error) {
	result, defects := map[string]Observation{}, []string{}
	for position, value := range values {
		id, err := factCase(value.Case, manifests, ids)
		if err != nil {
			defects = append(defects, entryPath("records", position, 0)+"："+err.Error())
		} else if _, repeated := result[id]; repeated {
			defects = append(defects, fmt.Sprintf("%s：用例 %d 只能对照一次", entryPath("records", position, 0), value.Case))
		} else {
			result[id] = value
		}
	}
	return result, rejection(defects)
}
func assembleCompletion(value *Completion, batch *plan.DevelopmentBatch) (*plan.DevelopmentCompletion, error) {
	if value == nil {
		return nil, nil
	}
	criteria := []string{}
	for _, item := range batch.DoD {
		criteria = append(criteria, item.Description)
	}
	if err := followsIssued("completion.dod", len(value.DoD), criteria); err != nil {
		return nil, err
	}
	result := &plan.DevelopmentCompletion{DoD: map[string]string{}, Handoff: value.Handoff}
	for index, item := range batch.DoD {
		result.DoD[item.ID] = value.DoD[index]
	}
	var err error
	result.RequirementResults, err = assemblePointEvidence("completion.requirements", batch.RequirementPoints, value.Requirements)
	if err != nil {
		return nil, err
	}
	return result, nil
}
func assemblePointEvidence(field string, ids []string, evidence []string) ([]requirement.PointResult, error) {
	if err := followsIssued(field, len(evidence), ids); err != nil {
		return nil, err
	}
	results := []requirement.PointResult{}
	for index, id := range ids {
		results = append(results, requirement.PointResult{PointID: id, Status: workflow.OutcomePass, Evidence: evidence[index]})
	}
	if err := requirement.ValidatePointResults(ids, results); err != nil {
		return nil, err
	}
	return results, nil
}
func assembleRequirementDecisions(points []requirement.Point, values []RequirementDecision, findingCount int) ([]workflow.RequirementDecision, error) {
	if err := followsIssued("requirements", len(values), requirement.PointIDs(points)); err != nil {
		return nil, err
	}
	result := []workflow.RequirementDecision{}
	for index, value := range values {
		item := workflow.RequirementDecision{PointID: points[index].ID, Status: value.Status, Evidence: value.Evidence}
		for _, choice := range value.Findings {
			if choice > findingCount {
				return nil, fmt.Errorf("%s.findings：本次 findings 没有第 %d 项，共 %d 项", entryPath("requirements", index, 0), choice, findingCount)
			}
			item.FindingIndexes = append(item.FindingIndexes, choice-1)
		}
		result = append(result, item)
	}
	if err := workflow.ValidateRequirementDecisions(points, result, findingCount); err != nil {
		return nil, err
	}
	return result, nil
}
func proposesVerificationGoals(input workflow.WorkerInput) bool {
	return input.Review != nil || input.Handler == definition.HandlerDevelopmentPlan
}

func planReuseSource(input workflow.WorkerInput, draft *plan.GranularityReview) *plan.GranularityReview {
	if input.ApprovedPlan != nil {
		return input.ApprovedPlan
	}
	return draft
}

// decodeGranularity assembles a proposal in its own entry order. Dependencies
// and checkpoint groups select positions in that order. Reuse selects the plan
// under review or the route draft when it is the only plan.
func decodeGranularity(input workflow.WorkerInput, value *Granularity, paths []string, facts []LocationFact, completed bool, unresolved *plan.ProposalReferences) (*plan.GranularityReview, error) {
	if value == nil {
		return nil, nil
	}
	result := &plan.GranularityReview{Reason: value.Reason, VerificationTier: value.VerificationTier, CheckpointReason: value.CheckpointReason}
	batches := value.Batches
	draft := input.RouteDraft
	base := planReuseSource(input, draft)
	if base != nil && !completed {
		result.Reason, result.VerificationTier, result.CheckpointReason = base.Reason, base.VerificationTier, base.CheckpointReason
		for _, group := range base.CheckpointGroups {
			result.CheckpointGroups = append(result.CheckpointGroups, slices.Clone(group))
		}
		change := value.changes
		if change.Reason != nil {
			result.Reason = *change.Reason
		}
		if change.VerificationTier != nil {
			result.VerificationTier = *change.VerificationTier
		}
		if change.CheckpointReason != nil {
			result.CheckpointReason = *change.CheckpointReason
		}
		if change.CheckpointGroups != nil {
			result.CheckpointGroups = nil
		}
		if change.VerificationTier != nil && result.VerificationTier != "CHECKPOINT" {
			if change.CheckpointGroups == nil {
				result.CheckpointGroups = nil
			}
			if change.CheckpointReason == nil {
				result.CheckpointReason = ""
			}
		}
		if change.Batches == nil {
			batches = nil
			for i := range base.Batches {
				batches = append(batches, Batch{Reuse: i + 1, changes: &BatchChange{}})
			}
		}
	}
	ids := []string{}
	for index, item := range batches {
		id := fmt.Sprintf("batch-%d", index+1)
		if base != nil || draft != nil {
			id = contentID("batch", item, index)
		}
		// A one-to-one draft association retains the unit's identity, so the
		// proposal reads as a change of that unit instead of its removal and
		// an unrelated addition. A split introduces new units.
		if input.ApprovedPlan == nil && draft != nil && item.Draft > 0 && item.Draft <= len(draft.Batches) {
			count := 0
			for _, other := range batches {
				if other.Draft == item.Draft || other.Reuse == item.Draft {
					count++
				}
			}
			if count == 1 {
				id = draft.Batches[item.Draft-1].ID
			}
		}
		if item.Reuse != 0 {
			var original []plan.DevelopmentBatch
			if base != nil {
				original = base.Batches
			}
			selected, err := selectEntry(item.Reuse, original)
			if err != nil {
				return nil, fmt.Errorf("%s.reuse：%w", entryPath("batches", index, 0), err)
			}
			if base == draft && item.Draft != 0 {
				return nil, fmt.Errorf("%s：只有路线草案时，reuse 和 draft 只填一个", entryPath("batches", index, item.Reuse))
			}
			id = selected.ID
		}
		ids = append(ids, id)
	}

	var referenceError error
	for index, group := range value.CheckpointGroups {
		selected, err := proposalReferences(group, ids)
		if err != nil {
			unresolved.CheckpointGroups = true
			if referenceError == nil {
				referenceError = fmt.Errorf("%s：%w", entryPath("checkpointGroups", index, 0), err)
			}
		}
		result.CheckpointGroups = append(result.CheckpointGroups, selected)
	}
	for index, item := range batches {
		batch := plan.DevelopmentBatch{ExecutionRequirements: item.ExecutionRequirements, Deliverable: item.Deliverable, PublicEntry: item.PublicEntry, Interfaces: item.Interfaces, StateBoundary: item.StateBoundary, Risk: item.Risk, Rollback: item.Rollback, Recovery: item.Recovery, Handoff: item.Handoff, ContextCost: item.ContextCost, Spike: item.Spike}
		reused := item.Reuse != 0
		if reused {
			batch = base.Batches[item.Reuse-1]
			change := *item.changes
			change.Owner, change.DependsOn, change.Subtasks, change.DoD, change.Checks, change.Artifacts, change.NewArtifacts, change.Requirements = nil, nil, nil, nil, nil, nil, nil, nil
			raw, err := json.Marshal(change)
			if err != nil {
				return nil, err
			}
			if err := json.Unmarshal(raw, &batch); err != nil {
				return nil, err
			}
		}
		batch.Route = nil
		batch.ID = ids[index]
		place := entryPath("batches", index, item.Reuse)
		var err error
		if completed {
			if reused || len(batches) != 1 || item.Artifacts != nil || item.NewArtifacts != nil {
				return nil, fmt.Errorf("batches：一次提出并修完时只能有一个新单元，不填 reuse、artifacts 和 newArtifacts，文件由程序按实际改动取得")
			}
			if paths == nil {
				return nil, fmt.Errorf("completed repair artifacts require original single-batch native paths")
			}
			batch.Artifacts = slices.Clone(paths)
		} else if !reused || item.changes.Artifacts != nil || item.changes.NewArtifacts != nil {
			batch.Artifacts = nil
			batch.Artifacts, err = LocationPaths(place+".artifacts", item.Artifacts, facts, input.RequirementDocument)
			if err != nil {
				return nil, err
			}
			for _, name := range item.NewArtifacts {
				for _, fact := range facts {
					if slices.Contains(fact.Paths, name) {
						return nil, fmt.Errorf("%s.newArtifacts：%s 已经存在，请在 artifacts 中选取", place, name)
					}
				}
				batch.Artifacts = append(batch.Artifacts, name)
			}
		}
		if reused && input.PlanRedo != nil && input.PlanRedo.UnresolvedReferences != nil && slices.Contains(input.PlanRedo.UnresolvedReferences.Batches, batch.ID) && item.changes.DependsOn == nil {
			unresolved.Batches = append(unresolved.Batches, batch.ID)
		}
		if !reused || item.changes.DependsOn != nil {
			batch.DependsOn, err = proposalReferences(item.DependsOn, ids)
			if err != nil {
				unresolved.Batches = append(unresolved.Batches, batch.ID)
				if referenceError == nil {
					referenceError = fmt.Errorf("%s.dependsOn：%w", place, err)
				}
			}
		}
		if !reused || item.changes.Requirements != nil {
			points := requirement.PointIDs(input.RequirementPoints)
			batch.RequirementPoints, err = selectIDs(place+".requirements", item.Requirements, points)
			if err != nil {
				return nil, err
			}
			batch.RequirementPoints = requirement.PointIDs(requirement.SelectPoints(input.RequirementPoints, batch.RequirementPoints))
		}
		if item.Owner != nil {
			if *item.Owner == 0 {
				batch.Owner = "master-merge"
			} else {
				batch.Owner = fmt.Sprintf("slice-%d", *item.Owner)
			}
		}
		if !reused {
			for i, sub := range item.Subtasks {
				if sub.Reuse != 0 {
					return nil, fmt.Errorf("%s：新单元的子任务不能填 reuse", entryPath(place+".subtasks", i, 0))
				}
				batch.Subtasks = append(batch.Subtasks, plan.DevelopmentSubtask{ID: fmt.Sprintf("%s-task-%d", batch.ID, i+1), Description: sub.Description})
			}
			for i, dod := range item.DoD {
				if dod.Reuse != 0 {
					return nil, fmt.Errorf("%s：新单元的完成判据不能填 reuse", entryPath(place+".dod", i, 0))
				}
				batch.DoD = append(batch.DoD, plan.DevelopmentCriterion{ID: fmt.Sprintf("%s-criterion-%d", batch.ID, i+1), Description: dod.Description})
			}
		} else {
			if item.changes.Subtasks != nil {
				batch.Subtasks, err = reviseItems(place+".subtasks", batch.Subtasks, item.Subtasks, "subtask", batch.ID)
				if err != nil {
					return nil, err
				}
			}
			if item.changes.DoD != nil {
				batch.DoD, err = reviseItems(place+".dod", batch.DoD, item.DoD, "criterion", batch.ID)
				if err != nil {
					return nil, err
				}
			}
		}
		if !reused || item.changes.Checks != nil {
			batch.Checks = nil
			if input.Handler == definition.HandlerRepair {
				batch.Checks = slices.Clone(input.RepairChecks)
			}
			for i, check := range item.Checks {
				selected, err := check.proposed(input, fmt.Sprintf("%s-check-%d", batch.ID, i+1))
				if err != nil {
					return nil, fmt.Errorf("%s：%w", entryPath(place+".checks", i, 0), err)
				}
				if !slices.ContainsFunc(batch.Checks, func(existing plan.DevelopmentCheck) bool {
					return existing.Purpose == selected.Purpose && existing.Command == selected.Command && existing.Goal == selected.Goal
				}) {
					batch.Checks = append(batch.Checks, selected)
				}
			}
		}
		result.Batches = append(result.Batches, batch)
	}

	if input.PlanRedo != nil && input.PlanRedo.UnresolvedReferences != nil && input.PlanRedo.UnresolvedReferences.CheckpointGroups && value.changes.CheckpointGroups == nil && (value.changes.VerificationTier == nil || *value.changes.VerificationTier == "CHECKPOINT") {
		unresolved.CheckpointGroups = true
	}
	var noteError error
	if !completed {
		result.Notes, noteError = planNotes(input, draft, batches, ids, value.Removed, unresolved)
	}
	if referenceError != nil {
		return result, referenceError
	}
	if noteError != nil {
		return result, noteError
	}

	return result, nil
}

// proposed selects an approved check, or authors the verification goal of a
// planning duty or the local command of a repair.
func (check Check) proposed(input workflow.WorkerInput, id string) (plan.DevelopmentCheck, error) {
	if check.Reuse != 0 {
		if check != (Check{Reuse: check.Reuse}) {
			return plan.DevelopmentCheck{}, fmt.Errorf("沿用已批准的检查时只填 reuse")
		}
		approved, err := selectEntry(check.Reuse, input.ApprovedChecks)
		if err != nil {
			return approved, fmt.Errorf("reuse %w", err)
		}
		return approved, nil
	}
	if check.Command != "" {
		if approved := slices.IndexFunc(input.ApprovedChecks, func(approved plan.DevelopmentCheck) bool { return approved.Command == check.Command }); approved >= 0 {
			return plan.DevelopmentCheck{}, fmt.Errorf("该命令已批准，请改填 reuse=%d", approved+1)
		}
		if len(input.ApprovedChecks) > 0 && check.Purpose != "" {
			return plan.DevelopmentCheck{}, fmt.Errorf("整体检查来自已确认的计划，新增命令只用于局部检查，不填 purpose")
		}
	}
	return plan.DevelopmentCheck{ID: id, Purpose: check.Purpose, Command: check.Command, Goal: check.Goal}, nil
}

// planNotes generates explicit and inherited proposal annotations from authored
// batch reuse, draft associations and removals. Draft accounting prefers current
// declarations, inherited notes, then stable identity.
func planNotes(input workflow.WorkerInput, draft *plan.GranularityReview, batches []Batch, ids []string, removed []Removal, unresolved *plan.ProposalReferences) ([]plan.PlanNote, error) {
	if !proposesVerificationGoals(input) {
		return nil, nil
	}
	base := input.ApprovedPlan
	incremental := input.PlanRedo != nil
	reused, carried := map[int]bool{}, map[int]bool{}
	var notes []plan.PlanNote
	for index, item := range batches {
		if item.Reuse != 0 {
			if reused[item.Reuse] {
				return nil, fmt.Errorf("%s：原单元 %d 已被前面的单元沿用", entryPath("batches", index, item.Reuse), item.Reuse)
			}
			reused[item.Reuse] = true
			if base == nil {
				carried[item.Reuse] = true
			}
			if item.Reason != "" {
				notes = append(notes, plan.PlanNote{Batch: ids[index], Reason: item.Reason})
			}
		} else if item.Reason != "" {
			return nil, fmt.Errorf("%s：新单元不填 reason", entryPath("batches", index, 0))
		}
		if item.Draft != 0 {
			if draft == nil || item.Draft > len(draft.Batches) {
				return nil, fmt.Errorf("%s.draft：路线草案没有第 %d 个单元", entryPath("batches", index, item.Reuse), item.Draft)
			}
			carried[item.Draft] = true
			if draft.Batches[item.Draft-1].ID != ids[index] {
				notes = append(notes, plan.PlanNote{Draft: draft.Batches[item.Draft-1].ID, Batch: ids[index]})
			}
		}
	}
	for index, removal := range removed {
		switch {
		case removal.Reuse != 0 && removal.Draft == 0:
			if base == nil || removal.Reuse > len(base.Batches) || reused[removal.Reuse] {
				return nil, fmt.Errorf("%s：须选择 batches 没有沿用的原单元", entryPath("removed", index, removal.Reuse))
			}
			reused[removal.Reuse] = true
			notes = append(notes, plan.PlanNote{Batch: base.Batches[removal.Reuse-1].ID, Removed: true, Reason: removal.Reason})
		case removal.Draft != 0 && removal.Reuse == 0:
			if draft == nil || removal.Draft > len(draft.Batches) || carried[removal.Draft] {
				return nil, fmt.Errorf("%s：须选择没有单元承接的草案单元，填了 %d", entryPath("removed", index, 0), removal.Draft)
			}
			carried[removal.Draft] = true
			notes = append(notes, plan.PlanNote{Draft: draft.Batches[removal.Draft-1].ID, Removed: true, Reason: removal.Reason})
		default:
			return nil, fmt.Errorf("%s：reuse 和 draft 只填一个", entryPath("removed", index, 0))
		}
	}
	if base != nil {
		for _, note := range base.Notes {
			if note.Draft != "" {
				if !incremental || draft == nil {
					continue
				}
				position := slices.IndexFunc(draft.Batches, func(unit plan.DevelopmentBatch) bool { return unit.ID == note.Draft })
				if position < 0 || slices.ContainsFunc(removed, func(removal Removal) bool { return removal.Draft == position+1 }) || note.Removed && carried[position+1] {
					continue
				}
				if !note.Removed {
					index := slices.Index(ids, note.Batch)
					if index < 0 || batches[index].Reuse == 0 || batches[index].Draft != 0 {
						continue
					}
				}
				carried[position+1] = true
				notes = append(notes, note)
			} else if note.Removed && note.Batch != "" && !slices.Contains(ids, note.Batch) && !slices.ContainsFunc(base.Batches, func(batch plan.DevelopmentBatch) bool { return batch.ID == note.Batch }) {
				notes = append(notes, note)
			}
		}
	}
	if draft != nil {
		for position, unit := range draft.Batches {
			if incremental && base != nil && !carried[position+1] && !slices.ContainsFunc(base.Notes, func(note plan.PlanNote) bool { return note.Draft == unit.ID }) {
				for index, item := range batches {
					if item.Reuse != 0 && item.Draft == 0 && ids[index] == unit.ID {
						carried[position+1] = true
						break
					}
				}
			}
			if !carried[position+1] {
				unresolved.Drafts = append(unresolved.Drafts, unit.ID)
			}
		}
	}
	return notes, nil
}

// assembleDesign resolves a first design or a revision. Entries keep their
// published content for the fields that the submission omits.
func assembleDesign(input workflow.WorkerInput, value *Design, facts []LocationFact) (*designDelta, error) {
	issued := input.Validation.Manifest
	revising := len(input.Validation.AffectedCases) > 0
	points, caseIDs, stepIDs := issued.ReviewIDs(qa.ReviewPoint), issued.ReviewIDs(qa.ReviewCase), issued.ReviewIDs(qa.ReviewSharedStep)
	var defects []string
	if revising {
		defects = revisionDefects(input, value)
	} else if value.Coverage != nil {
		if err := followsIssued("coverage", len(value.Coverage), points); err != nil {
			defects = append(defects, err.Error()+"。尚未设计的填 []，沿用原关系填 null。")
		}
	}
	answers, unanswered := assembleAnswers(input, value.Answers, value.Checkpoint)
	defects = append(defects, unanswered...)
	result := &designDelta{QADesignChange: qa.QADesignChange{Replace: value.Replace}, Coverage: map[string][]string{}, Answers: answers}
	var err error
	if result.RemoveCases, err = selectIDs("removeCases", value.RemoveCases, caseIDs); err != nil {
		defects = append(defects, err.Error())
	}
	if result.RemoveSharedSteps, err = selectIDs("removeSharedSteps", value.RemoveSharedSteps, stepIDs); err != nil {
		defects = append(defects, err.Error())
	}
	for index, item := range value.SharedSteps {
		step, err := item.assemble(input, index, facts)
		if err != nil {
			defects = append(defects, entryPath("sharedSteps", index, item.Step)+"："+err.Error())
			continue
		}
		result.SharedSteps = append(result.SharedSteps, step)
		if !slices.Contains(stepIDs, step.ID) {
			stepIDs = append(stepIDs, step.ID)
		}
	}
	selectedCaseIDs := slices.Clone(caseIDs)
	if value.Replace {
		selectedCaseIDs = nil
	}
	for index, item := range value.Cases {
		entry, err := item.assemble(input, index, stepIDs, facts)
		if err != nil {
			defects = append(defects, entryPath("cases", index, item.Case)+"："+err.Error())
			continue
		}
		result.Cases = append(result.Cases, entry)
		if !slices.Contains(selectedCaseIDs, entry.CaseID) {
			selectedCaseIDs = append(selectedCaseIDs, entry.CaseID)
		}
	}
	if err := rejection(defects); err != nil {
		return nil, err
	}
	for index, choices := range value.Coverage {
		if choices == nil {
			continue
		}
		ids, err := selectIDs(entryPath("coverage", index, 0), choices, selectedCaseIDs)
		if err != nil {
			defects = append(defects, err.Error())
		}
		result.Coverage[points[index]] = ids
	}
	return result, rejection(defects)
}

// assembleAnswers matches the answers with the findings of the review, one each.
func assembleAnswers(input workflow.WorkerInput, submitted []Answer, checkpoint bool) (answers []qa.CaseAnswer, defects []string) {
	if checkpoint {
		return nil, nil
	}
	var owed []Answer
	for _, finding := range input.Validation.RevisionInstruction.Review().Findings() {
		owed = append(owed, Answer{Kind: finding.Group, Entry: slices.Index(input.Validation.Manifest.ReviewIDs(finding.Group), finding.ID) + 1})
	}
	for position, answer := range submitted {
		index := slices.Index(owed, Answer{Kind: answer.Kind, Entry: answer.Entry})
		if index < 0 {
			defects = append(defects, fmt.Sprintf("%s：revision.feedback 里没有 %s %d 的意见，或已经答过。", entryPath("answers", position, 0), answer.Kind, answer.Entry))
			continue
		}
		owed = slices.Delete(owed, index, index+1)
		answers = append(answers, qa.CaseAnswer{Group: answer.Kind, ID: input.Validation.Manifest.ReviewIDs(answer.Kind)[answer.Entry-1], Accept: answer.Accept, Reason: answer.Reason})
	}
	for _, missing := range owed {
		defects = append(defects, fmt.Sprintf("answers：还缺 %s %d 的答复。", missing.Kind, missing.Entry))
	}
	return answers, defects
}

func (item DesignedSharedStep) assemble(input workflow.WorkerInput, index int, facts []LocationFact) (step qa.SharedStep, err error) {
	issued := input.Validation.Manifest
	if item.Step != 0 {
		if step, err = selectEntry(item.Step, issued.SharedSteps); err != nil {
			return step, fmt.Errorf("step %w，新增时省略 step", err)
		}
	}
	if err := applySharedStepChange(&step, *item.changes, facts); err != nil {
		return step, err
	}
	if item.Step == 0 {
		item.Operations, item.Artifacts = step.Operations, step.Artifacts
		item.Procedure, item.Independent, item.Files = step.Procedure, step.Independent, item.changes.Files
		step.ID = contentID("shared", struct {
			Binding any
			Item    any
		}{issued.Binding, item}, index)
		// Re-submitting identical content retains relations added under its published ID.
		if i := slices.IndexFunc(issued.SharedSteps, func(original qa.SharedStep) bool { return original.ID == step.ID }); i >= 0 && item.Files == nil {
			step.Files = issued.SharedSteps[i].Files
		}
	}
	return step, nil
}

func (item DesignedCase) assemble(input workflow.WorkerInput, index int, stepIDs []string, facts []LocationFact) (entry qa.AcceptanceCase, err error) {
	issued := input.Validation.Manifest
	if item.Case != 0 {
		if entry, err = selectEntry(item.Case, issued.Cases); err != nil {
			return entry, fmt.Errorf("case %w，新增时省略 case", err)
		}
	}
	if err := applyCaseChange(&entry, *item.changes, stepIDs, facts); err != nil {
		return entry, err
	}
	if item.Case == 0 {
		item.Operations, item.Scenario, item.Oracle = entry.Operations, entry.Scenario, entry.Oracle
		item.PublicEntry, item.Preconditions, item.Steps = entry.PublicEntry, entry.Preconditions, entry.Steps
		item.Files, item.Test = item.changes.Files, item.changes.Test
		// Content identity uses published positions, not the resolved step IDs.
		applyField(&item.SharedSteps, item.changes.SharedSteps)
		entry.CaseID = contentID("case", struct {
			Binding any
			Item    any
		}{issued.Binding, item}, index)
		if i := casePosition(issued, entry.CaseID); i > 0 {
			entry.TestRef = issued.Cases[i-1].TestRef
			if item.Files == nil {
				entry.Files = issued.Cases[i-1].Files
			}
		}
	}
	return entry, item.changes.selectInvocation(&entry, facts)
}

func contentID(kind string, value any, index int) string {
	body, _ := json.Marshal(struct {
		Value any
		Index int
	}{value, index})
	sum := sha256.Sum256(body)
	return fmt.Sprintf("%s-%x", kind, sum[:12])
}

// Columns are paired 1-based Unicode positions on the first and last selected
// lines, inclusive of CR/LF characters. Omitted columns retain complete lines.
func sourceReadText(facts []LocationFact, read, from, to int, fromColumn, toColumn *int, stdin bool) (string, error) {
	var source LocationFact
	if read > 0 && read <= len(facts) {
		source = facts[read-1]
	}
	switch source.Kind {
	case "read", "requirement", "material":
	case "stdin":
		if !stdin {
			return "", fmt.Errorf("原操作的输入只能用于命令的 stdin")
		}
	default:
		return "", fmt.Errorf("read %d 不是可引用原文的读取编号", read)
	}
	lines := strings.SplitAfter(string(source.Content), "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if from < 1 || to < from || to > len(lines) {
		return "", fmt.Errorf("from %d 到 to %d 超出该次读取的 %d 行", from, to, len(lines))
	}
	selected := lines[from-1 : to]
	if fromColumn == nil && toColumn == nil {
		return strings.Join(selected, ""), nil
	}
	if fromColumn == nil || toColumn == nil {
		return "", fmt.Errorf("fromColumn 和 toColumn 须同时填写")
	}
	columnByte := func(line string, column int) (int, error) {
		for index := range line {
			column--
			if column == 0 {
				return index, nil
			}
		}
		return 0, fmt.Errorf("列号超出原行的长度")
	}
	start, err := columnByte(selected[0], *fromColumn)
	if err != nil {
		return "", err
	}
	last := len(selected) - 1
	end, err := columnByte(selected[last], *toColumn)
	if err != nil {
		return "", err
	}
	_, width := utf8.DecodeRuneInString(selected[last][end:])
	end += width
	if last == 0 {
		if end <= start {
			return "", fmt.Errorf("toColumn 不能在 fromColumn 之前")
		}
		return selected[0][start:end], nil
	}
	selected[0], selected[last] = selected[0][start:], selected[last][:end]
	return strings.Join(selected, ""), nil
}
