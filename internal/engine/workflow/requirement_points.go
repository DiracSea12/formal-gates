package workflow

import (
	"reflect"
	"slices"
	"strings"

	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/requirement"
)

func (s *State) requirementPoints() ([]requirement.Point, []SourcePoint) {
	document := requirement.FrozenRequirementProjection{}
	if s.Validation != nil {
		document = s.Validation.Document
	}
	points, links := requirement.ProjectPoints(document)
	if inventory := s.confirmedCoverage(); inventory != nil {
		for _, point := range inventory.Points {
			points = append(points, requirement.Point{ID: point.PointID, Text: point.ObservableBehavior, Oracle: point.Oracle})
		}
		links = append(links, inventory.Links...)
	}
	return points, links
}

// Responsibility is projected from the confirmed topology and plan. The full
// document remains available for regression and implementation-quality review.
func (s *State) responsibilityPoints(owner string) []requirement.Point {
	points, _ := s.requirementPoints()
	if owner == "" {
		return points
	}
	_, proposal, _ := s.confirmedDevelopmentPlan()
	return developmentplan.ResponsibilityPoints(points, s.Topology.ACOwners, proposal, owner)
}

func (s *State) validatePlanRequirementCoverage(proposal *developmentplan.GranularityReview, complete bool) error {
	points, _ := s.requirementPoints()
	var required []requirement.Point
	if complete {
		required = s.responsibilityPoints(s.requirementOwner())
	}
	return RejectPlanValidation(developmentplan.ValidateRequirementCoverage(proposal, points, required))
}

func (s *State) workerRequirementPoints(input WorkerInput) []requirement.Point {
	points, _ := s.requirementPoints()
	if input.Validation != nil && input.Validation.Development != nil {
		return requirement.SelectPoints(points, input.Validation.Development.Batch.RequirementPoints)
	}
	if input.Validation != nil && input.Validation.Gate != nil {
		points, _ := s.gateRequirementContext(input.Validation.Binding)
		return points
	}
	owner := s.requirementOwner()
	return s.responsibilityPoints(owner)
}

// Intermediate gates review only the original completed contributions. Final
// gates retain the full confirmed responsibility, including unchanged points.
func (s *State) gateRequirementContext(binding WorkBinding) ([]requirement.Point, []developmentplan.DevelopmentBatch) {
	wave := s.validationWave(binding.WaveID)
	return s.gateRequirementContextAt(binding, wave, wave.target(binding.Task.String()))
}

func (s *State) gateRequirementContextAt(binding WorkBinding, wave *ValidationWave, target *ValidationTarget) ([]requirement.Point, []developmentplan.DevelopmentBatch) {
	owner, batches := s.gateResponsibility(binding, wave, target)
	if len(batches) == 0 {
		return s.responsibilityPoints(owner), nil
	}
	points, _ := s.requirementPoints()
	var ids []string
	for _, batch := range batches {
		ids = append(ids, batch.RequirementPoints...)
	}
	return requirement.SelectPoints(points, ids), batches
}

// gateResponsibility is the scope a gate judges: the contributions it reviews,
// or without any the complete responsibility of its owner.
func (s *State) gateResponsibility(binding WorkBinding, wave *ValidationWave, target *ValidationTarget) (string, []developmentplan.DevelopmentBatch) {
	var batches []developmentplan.DevelopmentBatch
	if binding.BatchID != "" {
		if wave != nil && target != nil && target.BatchID != "" {
			for _, task := range wave.SourceTasks {
				if batch, known := s.plannedBatchSource(task); known && batch.ID == binding.BatchID {
					batches = append(batches, batch)
					break
				}
			}
		}
		source := s.Results[binding.PlanRequest].Validation
		if len(batches) == 0 && source != nil && source.GranularityReview != nil {
			for _, batch := range source.GranularityReview.Batches {
				if batch.ID == binding.BatchID {
					batches = append(batches, batch)
					break
				}
			}
		}
	} else {
		batches = s.waveBatches(wave)
	}
	owner := s.requirementOwner()
	if s.SliceChild == nil && target != nil {
		owner = target.SliceID
	}
	return owner, batches
}

// waveBatches are the contributions a validation wave froze as its scope: the
// slices it integrates or the batches it checks. A wave with neither covers the
// complete delivery.
func (s *State) waveBatches(wave *ValidationWave) []developmentplan.DevelopmentBatch {
	if wave == nil {
		return nil
	}
	var batches []developmentplan.DevelopmentBatch
	if _, plan, _ := s.confirmedDevelopmentPlan(); plan != nil {
		for _, batch := range plan.Batches {
			if slices.Contains(wave.IntegratedSlices, batch.Owner) {
				batches = append(batches, batch)
			}
		}
	}
	for _, task := range wave.CheckpointTasks {
		if batch, known := s.plannedBatchSource(task); known {
			batches = append(batches, batch)
		}
	}
	return batches
}

func (s *State) gateTargetBinding(wave *ValidationWave, target *ValidationTarget) WorkBinding {
	if binding, known := s.DispatchBindings[target.ResultAction]; known && binding.Task == target.Task {
		return binding
	}
	if binding, member := s.repairGateBinding(target.Task, s.repairWork()); member {
		return binding
	}
	if target.BatchID != "" {
		if binding, known := s.developmentGateBinding(wave, target); known {
			return binding
		}
	}
	return WorkBinding{WaveID: wave.ID, Task: target.Task}
}

// Gate reuse retains the original completed responsibility, including the
// contribution contracts. Equal point IDs do not equate a contribution to final review.
func (s *State) sameGateResponsibility(prior *ValidationWave, previous *ValidationTarget, current *ValidationWave, target *ValidationTarget) bool {
	if target.Kind != "GATE" {
		return true
	}
	sourceWave, source := s.targetResponsibility(prior, previous)
	if !sameTarget(source, target) {
		return false
	}
	sourceBinding, targetBinding := s.gateTargetBinding(sourceWave, source), s.gateTargetBinding(current, target)
	if (len(sourceWave.CheckpointTasks) > 0) != (len(current.CheckpointTasks) > 0) || (sourceBinding.BatchID != "") != (targetBinding.BatchID != "") {
		return false
	}
	if !slices.Equal(sourceWave.IntegratedSlices, current.IntegratedSlices) {
		return false
	}
	_, sourceBatches := s.gateRequirementContextAt(sourceBinding, sourceWave, source)
	currentPoints, currentBatches := s.gateRequirementContextAt(targetBinding, current, target)
	if !reflect.DeepEqual(sourceBatches, currentBatches) {
		return false
	}
	if result := s.Results[source.ResultAction].Validation; result != nil {
		expected := requirement.PointIDs(currentPoints)
		original := make([]string, len(result.RequirementResults))
		for i, decision := range result.RequirementResults {
			original[i] = decision.PointID
		}
		slices.Sort(expected)
		slices.Sort(original)
		if !slices.Equal(expected, original) {
			return false
		}
	}
	return true
}

// Required repair points are projected from the original adjudicated findings
// and their exact gate or QA evidence, without assigning meaning to prose.
func (s *State) repairRequirementPoints(input *RepairInput) []requirement.Point {
	points, _ := s.requirementPoints()
	var ids []string
	for _, finding := range input.Findings {
		resolution, known := findingResolutionAt(&finding.ValidationFinding, 0)
		if !known || resolution.noRepairDuty() || !slices.Contains(input.Obligation.Problems, resolution.ProblemID) {
			continue
		}
		if finding.ExecutionFailure != nil {
			for _, failure := range input.ExecutionFailures {
				if failure.FindingID == finding.ID {
					for _, record := range failure.Records {
						ids = append(ids, record.PointID)
					}
				}
			}
			continue
		}
		wave := s.validationWave(finding.WaveID)
		if wave == nil {
			continue
		}
		target := wave.target(finding.Target)
		if target == nil {
			continue
		}
		source := s.Results[target.ResultAction].Validation
		if source == nil {
			continue
		}
		for index, raw := range source.Findings {
			if validationFindingID(finding.WaveID, finding.Target, index, raw) != finding.ID {
				continue
			}
			for _, decision := range source.RequirementResults {
				if slices.Contains(decision.FindingIndexes, index) {
					ids = append(ids, decision.PointID)
				}
			}
		}
	}
	return requirement.SelectPoints(points, ids)
}

func validationFindingID(wave, target string, index int, raw review.Finding) string {
	return digestOfCanonical(struct {
		Wave, Target string
		Index        int
		Raw          review.Finding
	}{wave, target, index, raw})
}

// RequirementDecision links a gate's independent point judgment to its own
// findings. Finding severity and adjudication retain their existing authority.
type RequirementDecision struct {
	PointID        string `json:"pointId"`
	Status         string `json:"status"`
	Evidence       string `json:"evidence"`
	FindingIndexes []int  `json:"findingIndexes,omitempty"`
}

func ValidateRequirementDecisions(points []requirement.Point, decisions []RequirementDecision, findingCount int) error {
	results := make([]requirement.PointResult, len(decisions))
	for i, decision := range decisions {
		if strings.TrimSpace(decision.Evidence) == "" {
			return validationError("requirement point judgment needs its independent evidence")
		}
		results[i] = requirement.PointResult{PointID: decision.PointID, Status: decision.Status, Evidence: decision.Evidence}
		seen := []int{}
		for _, index := range decision.FindingIndexes {
			if index < 0 || index >= findingCount || slices.Contains(seen, index) {
				return validationError("requirement decision references an unknown or duplicate gate finding")
			}
			seen = append(seen, index)
		}
		if decision.Status == "FAIL" && len(seen) == 0 {
			return validationError("failed requirement point needs its gate finding")
		}
	}
	if err := requirement.ValidatePointResults(requirement.PointIDs(points), results); err != nil {
		return validationReject(err)
	}
	return nil
}

func (s *State) requirementOwner() string {
	if s.SliceChild != nil {
		return s.SliceChild.SliceID
	}
	return ""
}
