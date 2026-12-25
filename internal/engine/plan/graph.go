package plan

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// BatchDependsOn includes a batch itself and every transitive predecessor
// declared by the validated development plan.
func BatchDependsOn(plan *GranularityReview, id, dependency string) bool {
	if id == dependency {
		return true
	}
	if plan == nil {
		return false
	}
	pending := []string{id}
	visited := map[string]bool{}
	for len(pending) > 0 {
		id := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if visited[id] {
			continue
		}
		visited[id] = true
		for _, batch := range plan.Batches {
			if batch.ID != id {
				continue
			}
			if slices.Contains(batch.DependsOn, dependency) {
				return true
			}
			pending = append(pending, batch.DependsOn...)
		}
	}
	return false
}

// ValidatePlanGraph checks every reference of a proposal in its own batch
// order: dependencies name other known batches once and form no cycle, and
// checkpoint groups cover each batch once without depending on a later group.
// Errors name batch and group positions; cycles name their dependency path.
func ValidatePlanGraph(p *GranularityReview) error {
	positions := map[string]int{}
	for i, b := range p.Batches {
		positions[b.ID] = i + 1
	}
	for i, b := range p.Batches {
		seen := map[string]bool{}
		for _, dep := range b.DependsOn {
			switch position, known := positions[dep]; {
			case !known:
				return ValidationError(fmt.Sprintf("batch %d depends on unknown batch %q", i+1, dep))
			case seen[dep]:
				return ValidationError(fmt.Sprintf("batch %d repeats its dependency on batch %d", i+1, position))
			}
			seen[dep] = true
		}
	}
	visiting, done := map[int]bool{}, map[int]bool{}
	var path []string
	var visit func(int) error
	visit = func(i int) error {
		if visiting[i] {
			cycle := append(slices.Clone(path[slices.Index(path, p.Batches[i].ID):]), p.Batches[i].ID)
			return dependencyCycleError("开发单元", cycle)
		}
		if done[i] {
			return nil
		}
		visiting[i] = true
		path = append(path, p.Batches[i].ID)
		for _, dep := range p.Batches[i].DependsOn {
			if err := visit(positions[dep] - 1); err != nil {
				return err
			}
		}
		delete(visiting, i)
		path = path[:len(path)-1]
		done[i] = true
		return nil
	}
	for i := range p.Batches {
		if err := visit(i); err != nil {
			return err
		}
	}
	if len(p.CheckpointGroups) == 0 {
		if p.VerificationTier == "CHECKPOINT" {
			return ValidationError("checkpoint groups omit every batch of the CHECKPOINT proposal")
		}
		return nil
	}
	groups := map[string]int{}
	for g, group := range p.CheckpointGroups {
		if len(group) == 0 {
			return ValidationError(fmt.Sprintf("checkpoint group %d is empty", g+1))
		}
		for _, id := range group {
			position, known := positions[id]
			if !known {
				return ValidationError(fmt.Sprintf("checkpoint group %d names unknown batch %q", g+1, id))
			}
			if previous, repeated := groups[id]; repeated {
				return ValidationError(fmt.Sprintf("batch %d appears in checkpoint groups %d and %d", position, previous+1, g+1))
			}
			groups[id] = g
		}
	}
	for i, b := range p.Batches {
		group, covered := groups[b.ID]
		if !covered {
			return ValidationError(fmt.Sprintf("checkpoint groups omit batch %d", i+1))
		}
		for _, dep := range b.DependsOn {
			if groups[dep] > group {
				return ValidationError(fmt.Sprintf("batch %d in checkpoint group %d depends on batch %d in later group %d", i+1, group+1, positions[dep], groups[dep]+1))
			}
		}
	}
	return nil
}

func dependencyCycleError(kind string, path []string) error {
	return ValidationError(fmt.Sprintf("%s依赖形成循环：%s。它们互相等待，无法安排执行；请删除或调整循环中的一条依赖，使先后顺序不再互相等待。", kind, strings.Join(path, " → ")))
}

// Workspace dependencies are derived from the confirmed unit graph. A child
// starts after each external workspace has entered the gated mainline prefix.
func WorkspaceDependencies(plan *GranularityReview) (map[string][]string, error) {
	dependencies := map[string][]string{}
	owners := map[string]string{}
	for _, batch := range plan.Batches {
		owners[batch.ID] = batch.Owner
		if batch.Owner != "" && batch.Owner != MasterMergeOwner {
			dependencies[batch.Owner] = nil
		}
	}
	for _, batch := range plan.Batches {
		if batch.Owner == "" || batch.Owner == MasterMergeOwner {
			continue
		}
		for _, id := range batch.DependsOn {
			owner := owners[id]
			if owner == batch.Owner {
				continue
			}
			if owner == "" || owner == MasterMergeOwner {
				return nil, ValidationError(fmt.Sprintf("workspace %s cannot depend on final mainline work", batch.Owner))
			}
			if !slices.Contains(dependencies[batch.Owner], owner) {
				dependencies[batch.Owner] = append(dependencies[batch.Owner], owner)
			}
		}
	}
	visiting, complete := map[string]bool{}, map[string]bool{}
	var path []string
	var visit func(string) error
	visit = func(owner string) error {
		if visiting[owner] {
			cycle := append(slices.Clone(path[slices.Index(path, owner):]), owner)
			return dependencyCycleError("工作区", cycle)
		}
		if complete[owner] {
			return nil
		}
		visiting[owner] = true
		path = append(path, owner)
		slices.Sort(dependencies[owner])
		for _, dependency := range dependencies[owner] {
			if err := visit(dependency); err != nil {
				return err
			}
		}
		delete(visiting, owner)
		path = path[:len(path)-1]
		complete[owner] = true
		return nil
	}
	for _, owner := range slices.Sorted(maps.Keys(dependencies)) {
		if err := visit(owner); err != nil {
			return nil, err
		}
	}
	return dependencies, nil
}

// WorkspaceSegments is a display grouping. Execution follows each workspace's
// own dependencies, so an unrelated long-running sibling cannot hold it back.
func WorkspaceSegments(plan *GranularityReview) map[string]int {
	segments := map[string]int{}
	if plan == nil {
		return segments
	}
	dependencies, err := WorkspaceDependencies(plan)
	if err != nil {
		return segments
	}
	var segment func(string) int
	segment = func(owner string) int {
		if value := segments[owner]; value != 0 {
			return value
		}
		value := 1
		for _, dependency := range dependencies[owner] {
			value = max(value, segment(dependency)+1)
		}
		segments[owner] = value
		return value
	}
	for owner := range dependencies {
		segment(owner)
	}
	return segments
}

// DevelopmentTopology derives workspace execution from the single unit contract.
// The first workspace assigned a shared point owns its primary contribution;
// every unit retains its declared acceptance responsibilities.
func DevelopmentTopology(plan *GranularityReview) (TopologyDecision, error) {
	if err := ValidateGranularity(plan); err != nil {
		return TopologyDecision{}, err
	}
	if _, err := WorkspaceDependencies(plan); err != nil {
		return TopologyDecision{}, err
	}
	topology := TopologyDecision{Decision: TopologyNoSplit, Parallel: plan.Reason}
	owners := map[string]string{}
	for _, batch := range plan.Batches {
		if batch.Route != nil {
			return TopologyDecision{}, ValidationError("development units cannot select gates; gates come from the bound configuration")
		}
		owner := batch.Owner
		if owner == "" {
			owner = MasterMergeOwner
		}
		if owner != MasterMergeOwner && !slices.Contains(topology.Slices, owner) {
			topology.Slices = append(topology.Slices, owner)
		}
		for _, point := range batch.RequirementPoints {
			if owners[point] == "" {
				owners[point] = owner
				topology.ACOwners = append(topology.ACOwners, ACOwner{AC: point, Owner: owner})
			}
		}
	}
	if len(topology.Slices) == 0 {
		topology.Parallel, topology.ACOwners = "", nil
		return topology, nil
	}
	topology.Decision, topology.SplitCount = TopologySplit, len(topology.Slices)
	return topology, nil
}

// SliceDevelopmentPlan projects the units owned by one slice and its local checkpoints.
func SliceDevelopmentPlan(proposal *GranularityReview, owner string) (*GranularityReview, error) {
	projected := *proposal
	projected.Batches = nil
	selected := map[string]bool{}
	for _, batch := range proposal.Batches {
		if batch.Owner == owner {
			batch.DependsOn = slices.DeleteFunc(slices.Clone(batch.DependsOn), func(id string) bool {
				return !slices.ContainsFunc(proposal.Batches, func(other DevelopmentBatch) bool { return other.ID == id && other.Owner == owner })
			})
			projected.Batches = append(projected.Batches, batch)
			selected[batch.ID] = true
		}
	}
	projected.CheckpointGroups = nil
	for _, group := range proposal.CheckpointGroups {
		var members []string
		for _, id := range group {
			if selected[id] {
				members = append(members, id)
			}
		}
		if len(members) != 0 {
			projected.CheckpointGroups = append(projected.CheckpointGroups, members)
		}
	}
	if projected.VerificationTier == "CHECKPOINT" && len(projected.CheckpointGroups) < 2 {
		projected.VerificationTier = "FINAL"
		projected.CheckpointGroups = nil
		projected.CheckpointReason = ""
	}
	if err := ValidateGranularity(&projected); err != nil {
		return nil, err
	}
	if err := ValidateProjectChecks(&projected); err != nil {
		return nil, err
	}
	return &projected, nil
}

// ValidateSplitAssignments validates the plan against the confirmed workspace and primary point owners.
func ValidateSplitAssignments(proposal *GranularityReview, sliceIDs []string, primaryOwners map[string]string) error {
	if proposal == nil {
		return ValidationError("split topology requires the readiness development plan")
	}
	if err := ValidateGranularity(proposal); err != nil {
		return err
	}
	if _, err := WorkspaceDependencies(proposal); err != nil {
		return err
	}
	for _, batch := range proposal.Batches {
		if batch.Owner != MasterMergeOwner && !slices.Contains(sliceIDs, batch.Owner) {
			return ValidationError("split batch requires an explicit confirmed owner: " + batch.ID)
		}
	}
	for id, owner := range primaryOwners {
		if !slices.ContainsFunc(proposal.Batches, func(batch DevelopmentBatch) bool {
			return batch.Owner == owner && slices.Contains(batch.RequirementPoints, id)
		}) {
			return ValidationError("primary owner plan omits requirement point: " + id)
		}
	}
	return nil
}

func MasterDevelopmentPlan(proposal *GranularityReview) *GranularityReview {
	if proposal == nil || !slices.ContainsFunc(proposal.Batches, func(batch DevelopmentBatch) bool { return batch.Owner != "" }) {
		return proposal
	}
	projected := *proposal
	projected.Batches = nil
	for _, batch := range proposal.Batches {
		if batch.Owner == MasterMergeOwner {
			projected.Batches = append(projected.Batches, batch)
		}
	}
	return &projected
}

// ValidateTopologyDecision checks the workspace binding carried by a plan confirmation.
func ValidateTopologyDecision(topology *TopologyDecision) error {
	switch topology.Decision {
	case TopologyNoSplit:
		if topology.SplitCount != 0 || len(topology.Slices) != 0 || strings.TrimSpace(topology.Parallel) != "" || len(topology.ACOwners) != 0 {
			return errors.New("a no-split topology cannot carry split parameters")
		}
	case TopologySplit:
		if topology.SplitCount < 1 {
			return errors.New("a split topology requires at least one child workspace")
		}
		if len(topology.Slices) != topology.SplitCount {
			return fmt.Errorf("a split topology's slice list (%d) must match the declared count (%d)", len(topology.Slices), topology.SplitCount)
		}
		for _, slice := range topology.Slices {
			if !ValidSliceID(slice) {
				return fmt.Errorf("split slice name %q must be a lowercase run-id shaped identifier (letters, digits, hyphens)", slice)
			}
		}
		for _, entry := range topology.ACOwners {
			if strings.TrimSpace(entry.AC) == "" || strings.TrimSpace(entry.Owner) == "" {
				return errors.New("split AC responsibility entries need both the acceptance condition id and the owner")
			}
		}
		if strings.TrimSpace(topology.Parallel) == "" {
			return errors.New("a split topology requires an explicit parallelism")
		}
	default:
		return fmt.Errorf("topology decision %q invalid (closed set: split, no-split)", topology.Decision)
	}
	return nil
}

// SerialRepairPlan reports when a repair shares the run workspace. Its dependency or checkpoint contract must order every pair. An unordered pair retains independent workspaces.
func SerialRepairPlan(plan *GranularityReview) bool {
	if plan == nil {
		return true
	}
	groups := map[string]int{}
	if plan.VerificationTier == "CHECKPOINT" {
		for i, group := range plan.CheckpointGroups {
			for _, id := range group {
				groups[id] = i + 1
			}
		}
	}
	for i, batch := range plan.Batches {
		for _, other := range plan.Batches[:i] {
			if !BatchDependsOn(plan, batch.ID, other.ID) && !BatchDependsOn(plan, other.ID, batch.ID) && (groups[batch.ID] == 0 || groups[other.ID] == 0 || groups[batch.ID] == groups[other.ID]) {
				return false
			}
		}
	}
	return true
}
