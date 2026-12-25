package worker

import (
	"encoding/json"
	"fmt"
	"formal-gates/internal/engine/plan"
)

type BatchChange struct {
	ExecutionRequirements *[]string    `json:"executionRequirements,omitempty"`
	Deliverable           *string      `json:"deliverable,omitempty"`
	PublicEntry           *string      `json:"publicEntry,omitempty"`
	Interfaces            *string      `json:"interfaces,omitempty"`
	StateBoundary         *string      `json:"stateBoundary,omitempty"`
	Risk                  *string      `json:"risk,omitempty"`
	Rollback              *string      `json:"rollback,omitempty"`
	Recovery              *string      `json:"recovery,omitempty"`
	Handoff               *string      `json:"handoff,omitempty"`
	ContextCost           *string      `json:"contextCost,omitempty"`
	Spike                 *bool        `json:"spike,omitempty"`
	Owner                 *int         `json:"owner,omitempty"`
	DependsOn             *[]int       `json:"dependsOn,omitempty"`
	Subtasks              *[]Subtask   `json:"subtasks,omitempty"`
	DoD                   *[]Criterion `json:"dod,omitempty"`
	Requirements          *[]int       `json:"requirements,omitempty"`
	Checks                *[]Check     `json:"checks,omitempty"`
	Artifacts             *[]Location  `json:"artifacts,omitempty"`
	NewArtifacts          *[]string    `json:"newArtifacts,omitempty"`
}

func (item *Batch) UnmarshalJSON(raw []byte) error {
	type body Batch
	if err := decodeObject(raw, (*body)(item)); err != nil {
		return err
	}
	var change BatchChange
	if err := json.Unmarshal(raw, &change); err != nil {
		return err
	}
	item.changes = &change
	return nil
}

// An explicit list supplies the unit's complete final items in order; omitted
// original positions are removed. A carried item keeps its ID under new text,
// so a new item takes the first content ID that no carried item holds.
func reviseItems[T plan.DevelopmentSubtask | plan.DevelopmentCriterion, C Subtask | Criterion](field string, original []T, changes []C, kind, batch string) ([]T, error) {
	result := make([]T, len(changes))
	carried := map[string]bool{}
	for position, value := range changes {
		change := Subtask(value)
		if change.Reuse == 0 {
			continue
		}
		selected, err := selectEntry(change.Reuse, original)
		if err != nil {
			return nil, fmt.Errorf("%s.reuse：%w", entryPath(field, position, 0), err)
		}
		item := plan.DevelopmentSubtask(selected)
		if change.Description != "" {
			item.Description = change.Description
		}
		carried[item.ID] = true
		result[position] = T(item)
	}
	for position, value := range changes {
		change := Subtask(value)
		if change.Reuse != 0 {
			continue
		}
		content := struct{ Batch, Description string }{batch, change.Description}
		index := position
		for carried[contentID(kind, content, index)] {
			index++
		}
		result[position] = T(plan.DevelopmentSubtask{ID: contentID(kind, content, index), Description: change.Description})
	}
	return result, nil
}

// Plan changes retain the original approved contract when a field is omitted.
type GranularityChange struct {
	Reason           *string  `json:"reason,omitempty"`
	Batches          *[]Batch `json:"batches,omitempty"`
	VerificationTier *string  `json:"verificationTier,omitempty"`
	CheckpointGroups *[][]int `json:"checkpointGroups,omitempty"`
	CheckpointReason *string  `json:"checkpointReason,omitempty"`
}

func (item *Granularity) UnmarshalJSON(raw []byte) error {
	type body Granularity
	if err := decodeObject(raw, (*body)(item)); err != nil {
		return err
	}
	var change GranularityChange
	if err := json.Unmarshal(raw, &change); err != nil {
		return err
	}
	item.changes = &change
	return nil
}
