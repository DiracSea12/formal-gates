package workflow

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"

	developmentplan "formal-gates/internal/engine/plan"
)

// ParseDevelopmentPlan reads the optional, non-authorizing route proposal in
// the requirement document. The document's existing revision binds its bytes.
func ParseDevelopmentPlan(content string) (*developmentplan.GranularityReview, error) {
	plan, _, _, err := parseDevelopmentPlan(content)
	return plan, err
}

// RequirementBusinessContent retains the original document bytes outside its
// validated formal-gates-plan block, including business examples and fences.
func RequirementBusinessContent(content string) (string, error) {
	business, _, err := RequirementBusinessProjection(content)
	return business, err
}

// RequirementBusinessProjection maps each retained business line to its original
// frozen source line while preserving the retained bytes exactly.
func RequirementBusinessProjection(content string) (string, []int, error) {
	_, business, sourceLines, err := parseDevelopmentPlan(content)
	return business, sourceLines, err
}

func parseDevelopmentPlan(content string) (*developmentplan.GranularityReview, string, []int, error) {
	var business strings.Builder
	sourceLines := []int{}
	retain := func(original string, line int) {
		business.WriteString(original)
		if original != "" {
			sourceLines = append(sourceLines, line)
		}
	}
	var draft *developmentplan.GranularityReview
	var fence byte
	var width int
	var selected bool
	var body []string
	for index, original := range strings.SplitAfter(content, "\n") {
		line := strings.TrimSuffix(original, "\n")
		trimmed := strings.TrimSpace(line)
		if fence != 0 {
			if !selected {
				retain(original, index+1)
			}
			if len(trimmed) >= width && strings.Trim(trimmed, string(fence)) == "" {
				if selected {
					if draft != nil {
						return nil, "", nil, fmt.Errorf("requirement document must contain at most one formal-gates-plan block")
					}
					var value developmentplan.GranularityReview
					decoder := json.NewDecoder(bytes.NewBufferString(strings.Join(body, "\n")))
					decoder.DisallowUnknownFields()
					if err := decoder.Decode(&value); err != nil {
						return nil, "", nil, fmt.Errorf("formal-gates-plan: %w", err)
					}
					if err := decoder.Decode(new(any)); err != io.EOF {
						return nil, "", nil, fmt.Errorf("formal-gates-plan must contain one JSON development plan")
					}
					if err := developmentplan.ValidateGranularity(&value); err != nil {
						return nil, "", nil, fmt.Errorf("formal-gates-plan: %w", RejectPlanValidation(err))
					}
					draft = &value
				}
				fence, width, selected, body = 0, 0, false, nil
			} else if selected {
				body = append(body, line)
			}
			continue
		}
		if len(trimmed) < 3 || trimmed[0] != '`' && trimmed[0] != '~' {
			retain(original, index+1)
			continue
		}
		width = len(trimmed) - len(strings.TrimLeft(trimmed, string(trimmed[0])))
		if width < 3 {
			retain(original, index+1)
			continue
		}
		fence = trimmed[0]
		selected = strings.TrimSpace(trimmed[width:]) == "formal-gates-plan"
		if !selected {
			retain(original, index+1)
		}
	}
	if selected {
		return nil, "", nil, fmt.Errorf("formal-gates-plan block is not closed")
	}
	return draft, business.String(), sourceLines, nil
}

// DevelopmentPlanFlow projects a proposal without task or authorization facts.
func DevelopmentPlanFlow(plan *developmentplan.GranularityReview, source string) FlowProgress {
	progress := FlowProgress{}
	if plan == nil {
		return progress
	}
	progress.PlanSource = source
	progress.PlanRevision = developmentplan.StructureDigest(plan)
	segments := developmentplan.WorkspaceSegments(plan)
	for _, batch := range plan.Batches {
		entry := DevelopmentBatchProgress{DevelopmentBatch: batch, Segment: segments[batch.Owner], OwnerDisplayName: batch.Owner, Required: batch.Owner == "" || batch.Owner == developmentplan.MasterMergeOwner}
		if entry.Required {
			entry.OwnerDisplayName = "主工作区"
		}
		for _, other := range plan.Batches {
			if other.ID != batch.ID && !developmentplan.BatchDependsOn(plan, batch.ID, other.ID) && !developmentplan.BatchDependsOn(plan, other.ID, batch.ID) {
				entry.ParallelWith = append(entry.ParallelWith, other.ID)
			}
		}
		for i, group := range plan.CheckpointGroups {
			if slices.Contains(group, batch.ID) {
				entry.Checkpoint = i + 1
				break
			}
		}
		progress.DevelopmentBatches = append(progress.DevelopmentBatches, entry)
	}
	return progress
}
