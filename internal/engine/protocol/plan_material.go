package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
)

// ParseDevelopmentPlan reads the optional, non-authorizing route proposal in
// the requirement document. The document's existing revision binds its bytes.
func ParseDevelopmentPlan(content string) (*GranularityReview, error) {
	var plan *GranularityReview
	var fence byte
	var width int
	var selected bool
	var body []string
	for _, line := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if fence != 0 {
			if len(trimmed) >= width && strings.Trim(trimmed, string(fence)) == "" {
				if selected {
					if plan != nil {
						return nil, fmt.Errorf("requirement document must contain at most one formal-gates-plan block")
					}
					var value GranularityReview
					decoder := json.NewDecoder(bytes.NewBufferString(strings.Join(body, "\n")))
					decoder.DisallowUnknownFields()
					if err := decoder.Decode(&value); err != nil {
						return nil, fmt.Errorf("formal-gates-plan: %w", err)
					}
					if err := decoder.Decode(new(any)); err != io.EOF {
						return nil, fmt.Errorf("formal-gates-plan must contain one JSON development plan")
					}
					if err := ValidateGranularity(&value); err != nil {
						return nil, fmt.Errorf("formal-gates-plan: %w", err)
					}
					plan = &value
				}
				fence, width, selected, body = 0, 0, false, nil
			} else if selected {
				body = append(body, line)
			}
			continue
		}
		if len(trimmed) < 3 || trimmed[0] != '`' && trimmed[0] != '~' {
			continue
		}
		width = len(trimmed) - len(strings.TrimLeft(trimmed, string(trimmed[0])))
		if width < 3 {
			continue
		}
		fence = trimmed[0]
		selected = strings.TrimSpace(trimmed[width:]) == "formal-gates-plan"
	}
	if selected {
		return nil, fmt.Errorf("formal-gates-plan block is not closed")
	}
	return plan, nil
}

// DevelopmentPlanFlow projects a proposal without task or authorization facts.
func DevelopmentPlanFlow(plan *GranularityReview, source string) FlowProgress {
	progress := FlowProgress{}
	if plan == nil {
		return progress
	}
	progress.PlanSource = source
	progress.PlanRevision = digestOfCanonical(planStructure(plan))
	for _, batch := range plan.Batches {
		progress.DevelopmentBatches = append(progress.DevelopmentBatches, DevelopmentBatchProgress{
			ID: batch.ID, Owner: batch.Owner, Deliverable: batch.Deliverable,
			DependsOn: slices.Clone(batch.DependsOn), Required: batch.Owner == "" || batch.Owner == masterMergeOwner,
		})
	}
	return progress
}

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

func planChanges(original, current *GranularityReview) []string {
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
			if batch.Owner != "" && batch.Owner != masterMergeOwner {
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
