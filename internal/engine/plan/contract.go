package plan

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"formal-gates/internal/requirement"
)

// GranularityReview is the proposed development contract.
type GranularityReview struct {
	Reason           string             `json:"reason"`
	Batches          []DevelopmentBatch `json:"batches"`
	VerificationTier string             `json:"verificationTier"`
	CheckpointGroups [][]string         `json:"checkpointGroups,omitempty"`
	CheckpointReason string             `json:"checkpointReason,omitempty"`
	// Notes bind carried draft units to batches, explain removed or merged units,
	// and explain each previous batch an incremental redo revises.
	Notes []PlanNote `json:"notes,omitempty"`
}

// PlanNote names the original unit by its ID: Batch for the reused plan,
// Draft for the requirement document's route draft. Both name a carried draft
// association; Removed and Reason account for a deleted or merged unit.
type PlanNote struct {
	Batch   string `json:"batch,omitempty"`
	Draft   string `json:"draft,omitempty"`
	Removed bool   `json:"removed,omitempty"`
	Reason  string `json:"reason"`
}
type DevelopmentBatch struct {
	ExecutionRequirements []string               `json:"executionRequirements,omitempty"`
	RequirementPoints     []string               `json:"requirementPoints"`
	Owner                 string                 `json:"owner,omitempty"`
	Route                 *RouteDecision         `json:"route,omitempty"`
	ID                    string                 `json:"id"`
	Subtasks              []DevelopmentSubtask   `json:"subtasks"`
	DependsOn             []string               `json:"dependsOn,omitempty"`
	Deliverable           string                 `json:"deliverable"`
	PublicEntry           string                 `json:"publicEntry"`
	Artifacts             []string               `json:"artifacts"`
	Interfaces            string                 `json:"interfaces"`
	StateBoundary         string                 `json:"stateBoundary"`
	Risk                  string                 `json:"risk"`
	DoD                   []DevelopmentCriterion `json:"dod"`
	Checks                []DevelopmentCheck     `json:"checks"`
	Rollback              string                 `json:"rollback"`
	Recovery              string                 `json:"recovery"`
	Handoff               string                 `json:"handoff"`
	ContextCost           string                 `json:"contextCost"`
	Spike                 bool                   `json:"spike,omitempty"`
}
type DevelopmentSubtask struct {
	ID          string `json:"id"`
	Description string `json:"description"`
}
type DevelopmentCriterion struct {
	ID          string `json:"id"`
	Description string `json:"description"`
}

const (
	CheckEdit      = "EDIT"
	CheckFullBuild = "FULL_BUILD"
	CheckFullTests = "FULL_TESTS"
)

func DevelopmentCheckPurposes() []string {
	return []string{"", CheckEdit, CheckFullBuild, CheckFullTests}
}

type DevelopmentCheck struct {
	Purpose string `json:"purpose,omitempty"`
	ID      string `json:"id"`
	Command string `json:"command,omitempty"`
	Goal    string `json:"goal,omitempty"`
}

// DevelopmentCompletion records this batch's contribution to its assigned points.
// A shared point is fully verified independently by the ordinary gate.
type DevelopmentCompletion struct {
	RequirementResults []requirement.PointResult `json:"requirementResults"`
	DoD                map[string]string         `json:"dod"`
	Handoff            string                    `json:"handoff"`
}

// DevelopmentPlanConfirmation binds the displayed slice contract to its digest.
type DevelopmentPlanConfirmation struct {
	Digest   string             `json:"digest"`
	Proposal *GranularityReview `json:"proposal"`
}

func (p *DevelopmentPlanConfirmation) UnmarshalJSON(data []byte) error {
	type confirmation DevelopmentPlanConfirmation
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	return decoder.Decode((*confirmation)(p))
}

// TopologyDecision binds the workspace projection and the exact unit contract.
// Note is an optional user comment. ACOwners preserves distinct responsibility
// entries until the confirmed requirement universe has validated them.
type TopologyDecision struct {
	Decision   string    `json:"decision"`
	Note       string    `json:"note,omitempty"`
	SplitCount int       `json:"splitCount,omitempty"`
	Slices     []string  `json:"slices,omitempty"`
	Parallel   string    `json:"parallel,omitempty"`
	ACOwners   []ACOwner `json:"acOwners,omitempty"`
}

// ACOwner 是 split 拓扑决定里的单条验收条件主责声明（AC-ID → 分片名或
// master-merge）。owner 引用的合法性（∈ Slices ∪ {master-merge}）与 AC
// 宇宙由绑定点对确认需求校验。
type ACOwner struct {
	AC    string `json:"ac"`
	Owner string `json:"owner"`
}

// RouteDecision records the candidate gates, configuration-derived selection
// and the user's development plan confirmation.
type RouteDecision struct {
	DevelopmentPlan *DevelopmentPlanConfirmation `json:"developmentPlan,omitempty"`
	Gates           []string                     `json:"gates"`
	Selected        []string                     `json:"selected"`
}

const (
	TopologySplit    = "split"
	TopologyNoSplit  = "no-split"
	MasterMergeOwner = "master-merge"
)

// ValidationError identifies an invalid plan contract.
type ValidationError string

func (e ValidationError) Error() string { return string(e) }

// GranularityVerificationTiers is the finite proposal tier domain; empty uses FINAL.
func GranularityVerificationTiers() []string { return []string{"", "FINAL", "CHECKPOINT"} }

func ValidateGranularity(p *GranularityReview) error {
	if p == nil || strings.TrimSpace(p.Reason) == "" || len(p.Batches) == 0 {
		return ValidationError("readiness requires a granularity review with batches and rationale")
	}
	if !slices.Contains(GranularityVerificationTiers(), p.VerificationTier) {
		return ValidationError("verification tier must be FINAL or CHECKPOINT")
	}
	ids := map[string]int{}
	subtasks := map[string]bool{}
	for i, b := range p.Batches {
		if b.ID == "" {
			return ValidationError("batch ID is required")
		}
		if b.Owner != "" && !ValidSliceID(b.Owner) {
			return ValidationError("batch owner must name a slice or the master merge scope")
		}
		if _, ok := ids[b.ID]; ok {
			return ValidationError("duplicate batch ID")
		}
		ids[b.ID] = i
		for _, need := range b.ExecutionRequirements {
			if need == "INSTALL_CURRENT_CANDIDATE" {
				return ValidationError(fmt.Sprintf("开发单元 %s 要求安装本单元候选，但该候选要在单元完成后才能冻结；请先完成实现单元，再由依赖它的验收单元安装实跑。验收返修后的中途安装须使用受控升级入口", b.ID))
			}
			if !slices.Contains(DevelopmentExecutionCapabilities(), need) {
				return ValidationError(fmt.Sprintf("开发单元 %s 需要执行能力 %q，但开发执行者不提供此能力；请调整职责或使用支持该能力的执行入口", b.ID, need))
			}
		}
		for _, value := range []string{b.Deliverable, b.PublicEntry, b.Interfaces, b.StateBoundary, b.Risk, b.Rollback, b.Recovery, b.Handoff, b.ContextCost} {
			if strings.TrimSpace(value) == "" {
				return ValidationError("batch boundary, risk, recovery and handoff fields are required")
			}
		}
		if len(b.Subtasks) == 0 || len(b.DoD) == 0 || len(b.Checks) == 0 || len(b.Artifacts) == 0 {
			return ValidationError("batch requires subtasks, artifacts, DoD and verification")
		}
		for _, sub := range b.Subtasks {
			if sub.ID == "" || sub.Description == "" || subtasks[sub.ID] {
				return ValidationError("subtask mapping must be complete and unique")
			}
			subtasks[sub.ID] = true
		}
		criteria := map[string]bool{}
		for _, d := range b.DoD {
			if d.ID == "" || d.Description == "" || criteria[d.ID] {
				return ValidationError("DoD IDs and descriptions must be unique and complete")
			}
			criteria[d.ID] = true
		}
		checks := map[string]bool{}
		for _, c := range b.Checks {
			if c.ID == "" || checks[c.ID] || !slices.Contains(DevelopmentCheckPurposes(), c.Purpose) {
				return ValidationError("verification IDs and purposes must be unique and complete")
			}
			if (strings.TrimSpace(c.Command) == "" && strings.TrimSpace(c.Goal) == "") || (c.Command != "" && c.Goal != "") {
				return ValidationError("verification requires a command or goal")
			}
			checks[c.ID] = true
		}
		if b.Spike && i != 0 {
			return ValidationError("a spike must be the first batch")
		}
	}
	if err := ValidatePlanGraph(p); err != nil {
		return err
	}
	if p.Batches[0].Spike {
		for _, b := range p.Batches[1:] {
			if !BatchDependsOn(p, b.ID, p.Batches[0].ID) {
				return ValidationError("development must consume the initial spike conclusion")
			}
		}
	}
	if p.VerificationTier != "CHECKPOINT" {
		if len(p.CheckpointGroups) > 0 || p.CheckpointReason != "" {
			return ValidationError("FINAL has no checkpoint grouping")
		}
		return nil
	}
	if p.CheckpointReason == "" || len(p.CheckpointGroups) < 2 {
		return ValidationError("CHECKPOINT requires structural rationale and multiple groups")
	}
	return nil
}

const CapabilityUserInteraction = "USER_INTERACTION"

// DevelopmentExecutionCapabilities describes the existing developer actor.
// Workflow calls and user interaction retain their original admission owners.
func DevelopmentExecutionCapabilities() []string {
	return []string{"WORKSPACE", "NATIVE_COMMAND", "INSTALLATION_READ", "WORKFLOW_DRIVE", CapabilityUserInteraction}
}

// ValidSliceID 报告分片名是否为可作 AC 责任 owner 引用与 child 认领键的
// 标识形状：小写字母数字连字符，同 run id 规则（application validRunID）。
func ValidSliceID(id string) bool {
	if id == "" {
		return false
	}
	for _, r := range id {
		if !(r == '-' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9') {
			return false
		}
	}
	return true
}
