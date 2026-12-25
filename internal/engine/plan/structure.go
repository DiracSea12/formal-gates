package plan

import (
	"fmt"
	"formal-gates/internal/engine/definition"
	"reflect"
	"slices"
	"strings"
)

type routeBatch struct {
	ID        string
	Owner     string
	DependsOn []string
	Subtasks  []string
	Spike     bool
}

type routeStructure struct {
	Batches          []routeBatch
	VerificationTier string
	CheckpointGroups [][]string
}

func planStructure(plan *GranularityReview) routeStructure {
	value := routeStructure{VerificationTier: plan.VerificationTier}
	if value.VerificationTier == "" {
		value.VerificationTier = "FINAL"
	}
	for _, batch := range plan.Batches {
		entry := routeBatch{ID: batch.ID, Owner: batch.Owner, Spike: batch.Spike}
		if len(batch.DependsOn) != 0 {
			entry.DependsOn = slices.Clone(batch.DependsOn)
		}
		slices.Sort(entry.DependsOn)
		for _, subtask := range batch.Subtasks {
			entry.Subtasks = append(entry.Subtasks, subtask.ID)
		}
		slices.Sort(entry.Subtasks)
		value.Batches = append(value.Batches, entry)
	}
	slices.SortFunc(value.Batches, func(a, b routeBatch) int { return strings.Compare(a.ID, b.ID) })
	for _, group := range plan.CheckpointGroups {
		group = slices.Clone(group)
		slices.Sort(group)
		value.CheckpointGroups = append(value.CheckpointGroups, group)
	}
	return value
}

// PlanChanges summarizes the structural route differences between two plans.
func PlanChanges(original, current *GranularityReview) []string {
	if original == nil || current == nil {
		return nil
	}
	before, after := planStructure(original), planStructure(current)
	if reflect.DeepEqual(before, after) {
		return nil
	}
	var changes []string
	if len(before.Batches) != len(after.Batches) {
		changes = append(changes, fmt.Sprintf("开发批次由 %d 个调整为 %d 个", len(before.Batches), len(after.Batches)))
	} else if !reflect.DeepEqual(before.Batches, after.Batches) {
		changes = append(changes, "开发批次划分、分片归属或依赖关系已调整")
	}
	owners := func(batches []routeBatch) []string {
		var values []string
		for _, batch := range batches {
			if batch.Owner != "" && batch.Owner != MasterMergeOwner {
				values = append(values, batch.Owner)
			}
		}
		slices.Sort(values)
		return slices.Compact(values)
	}
	if left, right := owners(before.Batches), owners(after.Batches); !slices.Equal(left, right) {
		if len(left) == len(right) {
			changes = append(changes, "分片划分已调整")
		} else {
			changes = append(changes, fmt.Sprintf("分片由 %d 个调整为 %d 个", len(left), len(right)))
		}
	}
	if before.VerificationTier != after.VerificationTier || !reflect.DeepEqual(before.CheckpointGroups, after.CheckpointGroups) {
		changes = append(changes, "验证层级或检查点分组已调整")
	}
	return changes
}

// StructureDigest is the identity of the route's structure without task or authorization facts.
func StructureDigest(plan *GranularityReview) string {
	return digestOfCanonical(planStructure(plan))
}

// ContractDigest binds the normalized development contract bytes.
func ContractDigest(p *GranularityReview) string {
	if p == nil {
		return ""
	}
	value := *p
	if value.VerificationTier == "" {
		value.VerificationTier = "FINAL"
	}
	return digestOfCanonical(value)
}

func digestOfCanonical(value any) string {
	data, err := definition.CanonicalJSON(value)
	if err != nil {
		return ""
	}
	return definition.Digest(data)
}
